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

// saveRDB falls back to LASTSAVE on servers without rdb_saves; it has second
// resolution, which is why the counter is preferred.
func (x *Executor) saveRDB(ctx context.Context, t Target, timeout time.Duration) error {
	baseline, err := x.lastSave(ctx, t)
	if err != nil {
		return fmt.Errorf("failed to read LASTSAVE baseline: %w", err)
	}
	return x.runBackground(ctx, t, bgJob{
		name: "BGSAVE", cmd: []string{"BGSAVE", "SCHEDULE"}, counter: "rdb_saves", status: "rdb_last_bgsave_status",
		fallback: func(ctx context.Context) (bool, error) {
			now, err := x.lastSave(ctx, t)
			return err == nil && now > baseline, nil
		},
	}, timeout)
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
