/*
Copyright 2020 Opstree Solutions.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package backuputil

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const persistencePoll = 500 * time.Millisecond

// bgJob is a background persistence command and how to tell it finished.
type bgJob struct {
	name    string
	cmd     []string
	counter string // monotonic INFO counter (Redis 7+)
	status  string // INFO field that is "ok" after success
	// prepare runs once the server is idle, just before the command.
	prepare func(ctx context.Context) error
	// fallback decides completion on servers without the counter; nil means
	// done as soon as the server is idle.
	fallback func(ctx context.Context) (bool, error)
}

// Snapshot makes Redis flush a consistent copy of its dataset to disk. With
// appendonly yes Redis loads only the AOF on start, so the AOF is rewritten
// too, not just the RDB.
func (x *Executor) Snapshot(ctx context.Context, t Target, l Layout, timeout time.Duration) error {
	if l.AppendOnly {
		job := bgJob{name: "BGREWRITEAOF", cmd: []string{"BGREWRITEAOF"}, counter: "aof_rewrites", status: "aof_last_bgrewrite_status"}
		if err := x.runBackground(ctx, t, job, timeout); err != nil {
			return err
		}
	}
	return x.saveRDB(ctx, t, timeout)
}

// saveRDB falls back to LASTSAVE on servers without rdb_saves. LASTSAVE has
// second resolution, so the save is started only once the server clock has
// passed the baseline second: a save finishing in that same second would
// leave LASTSAVE unchanged and look like it never ran.
func (x *Executor) saveRDB(ctx context.Context, t Target, timeout time.Duration) error {
	var baseline int64
	return x.runBackground(ctx, t, bgJob{
		name: "BGSAVE", cmd: []string{"BGSAVE", "SCHEDULE"}, counter: "rdb_saves", status: "rdb_last_bgsave_status",
		prepare: func(ctx context.Context) error {
			var err error
			if baseline, err = x.lastSave(ctx, t); err != nil {
				return fmt.Errorf("failed to read LASTSAVE baseline: %w", err)
			}
			return x.waitServerSecondAfter(ctx, t, baseline)
		},
		fallback: func(ctx context.Context) (bool, error) {
			now, err := x.lastSave(ctx, t)
			return err == nil && now > baseline, nil
		},
	}, timeout)
}

// waitServerSecondAfter waits until the server's own clock (TIME) is past
// the given Unix second.
func (x *Executor) waitServerSecondAfter(ctx context.Context, t Target, second int64) error {
	err := Poll(ctx, 200*time.Millisecond, 5*time.Second, func() (bool, error) {
		out, err := x.RedisCLI(ctx, t, "TIME")
		if err != nil {
			return false, fmt.Errorf("failed to read TIME on %s: %w", t.Pod, err)
		}
		now, err := strconv.ParseInt(strings.TrimSpace(strings.SplitN(out, "\n", 2)[0]), 10, 64)
		if err != nil {
			return false, fmt.Errorf("unexpected TIME reply %q on %s", out, t.Pod)
		}
		return now > second, nil
	})
	if errors.Is(err, ErrPollTimeout) {
		return fmt.Errorf("server clock on %s did not pass LASTSAVE %d; refusing to start a save that could not be detected", t.Pod, second)
	}
	return err
}

// runBackground waits for the server to be idle (Redis runs one persistence
// child at a time and refuses a second), issues the job, and waits for its
// counter to advance.
func (x *Executor) runBackground(ctx context.Context, t Target, job bgJob, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	before, err := x.waitPersistenceIdle(ctx, t, deadline)
	if err != nil {
		return err
	}
	baseline, haveCounter := counter(before, job.counter)
	if job.prepare != nil {
		if err := job.prepare(ctx); err != nil {
			return err
		}
	}
	if _, err := x.RedisCLI(ctx, t, job.cmd...); err != nil {
		return fmt.Errorf("failed to trigger %s: %w", job.name, err)
	}

	var last map[string]string
	err = Poll(ctx, persistencePoll, time.Until(deadline), func() (bool, error) {
		info, err := x.InfoSection(ctx, t, "persistence")
		if err != nil {
			return false, fmt.Errorf("failed to poll persistence info: %w", err)
		}
		last = info
		return job.done(ctx, info, baseline, haveCounter)
	})
	if errors.Is(err, ErrPollTimeout) {
		return fmt.Errorf("timed out after %s waiting for %s to complete on %s", timeout, job.name, t.Pod)
	}
	if err != nil {
		return err
	}
	if status := last[job.status]; status != "" && status != "ok" {
		return fmt.Errorf("%s reported failure on %s: %s=%s", job.name, t.Pod, job.status, status)
	}
	return nil
}

func (job bgJob) done(ctx context.Context, info map[string]string, baseline int64, haveCounter bool) (bool, error) {
	switch {
	case !persistenceIdle(info):
		return false, nil
	case haveCounter:
		n, ok := counter(info, job.counter)
		return ok && n > baseline, nil
	case job.fallback != nil:
		return job.fallback(ctx)
	}
	return true, nil
}

func persistenceIdle(info map[string]string) bool {
	return info["rdb_bgsave_in_progress"] == "0" && info["aof_rewrite_in_progress"] == "0" && info["aof_rewrite_scheduled"] == "0"
}

// waitPersistenceIdle blocks until no save or AOF rewrite is running or
// scheduled, and returns the INFO it saw then.
func (x *Executor) waitPersistenceIdle(ctx context.Context, t Target, deadline time.Time) (map[string]string, error) {
	var info map[string]string
	err := Poll(ctx, persistencePoll, time.Until(deadline), func() (bool, error) {
		var err error
		if info, err = x.InfoSection(ctx, t, "persistence"); err != nil {
			return false, fmt.Errorf("failed to poll persistence info: %w", err)
		}
		return persistenceIdle(info), nil
	})
	if errors.Is(err, ErrPollTimeout) {
		return nil, fmt.Errorf("timed out waiting for an in-flight save or AOF rewrite on %s to finish "+
			"(rdb_bgsave_in_progress=%s aof_rewrite_in_progress=%s aof_rewrite_scheduled=%s)",
			t.Pod, info["rdb_bgsave_in_progress"], info["aof_rewrite_in_progress"], info["aof_rewrite_scheduled"])
	}
	return info, err
}

// PinAOF stops automatic AOF rewrites until release is called. A Redis 7
// multi-part AOF only rotates on a rewrite, which replaces its manifest and
// deletes the files the old one listed; pinned, the directory a copy has
// started walking stays loadable.
func (x *Executor) PinAOF(ctx context.Context, t Target) (release func(context.Context) error, err error) {
	pct, err := x.ConfigGet(ctx, t, "auto-aof-rewrite-percentage")
	if err != nil {
		return nil, fmt.Errorf("failed to read auto-aof-rewrite-percentage on %s: %w", t.Pod, err)
	}
	if _, err := x.RedisCLI(ctx, t, "CONFIG", "SET", "auto-aof-rewrite-percentage", "0"); err != nil {
		return nil, fmt.Errorf("failed to pause AOF rewrites on %s: %w", t.Pod, err)
	}
	return func(ctx context.Context) error {
		if _, err := x.RedisCLI(ctx, t, "CONFIG", "SET", "auto-aof-rewrite-percentage", pct); err != nil {
			return fmt.Errorf("failed to restore auto-aof-rewrite-percentage %s on %s: %w", pct, t.Pod, err)
		}
		return nil
	}, nil
}

// AOFGeneration identifies the AOF a server is writing: it changes whenever a
// rewrite starts or finishes. ok is false on servers without the aof_rewrites
// counter (Redis 6), whose single AOF file is replaced atomically anyway.
func (x *Executor) AOFGeneration(ctx context.Context, t Target) (gen string, ok bool, err error) {
	info, err := x.InfoSection(ctx, t, "persistence")
	if err != nil {
		return "", false, fmt.Errorf("failed to read INFO persistence on %s: %w", t.Pod, err)
	}
	n, ok := counter(info, "aof_rewrites")
	return fmt.Sprintf("%d/%s", n, info["aof_rewrite_in_progress"]), ok, nil
}

func counter(info map[string]string, key string) (int64, bool) {
	v, ok := info[key]
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	return n, err == nil
}

func (x *Executor) lastSave(ctx context.Context, t Target) (int64, error) {
	out, err := x.RedisCLI(ctx, t, "LASTSAVE")
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(out), 10, 64)
}
