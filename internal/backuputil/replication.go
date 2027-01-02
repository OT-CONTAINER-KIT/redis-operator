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

// InfoSection parses one INFO section into key/value pairs.
func (x *Executor) InfoSection(ctx context.Context, t Target, section string) (map[string]string, error) {
	out, err := x.RedisCLI(ctx, t, "INFO", section)
	if err != nil {
		return nil, err
	}
	fields := make(map[string]string)
	for line := range strings.SplitSeq(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, ":"); ok {
			fields[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return fields, nil
}

// IsMaster reports whether this pod currently serves as a replication master.
func (x *Executor) IsMaster(ctx context.Context, t Target) (bool, error) {
	role, _, err := x.ReplicationRole(ctx, t)
	return role == "master", err
}

// ReplicationRole reports the pod's role and, for a master, how many replicas
// are attached.
func (x *Executor) ReplicationRole(ctx context.Context, t Target) (role string, connectedSlaves int, err error) {
	info, err := x.InfoSection(ctx, t, "replication")
	if err != nil {
		return "", 0, err
	}
	n, _ := strconv.Atoi(info["connected_slaves"])
	return info["role"], n, nil
}

// persistenceQuiesceTimeout bounds the wait for a save already running when
// persistence is disabled.
const persistenceQuiesceTimeout = 10 * time.Minute

// DisablePersistence stops Redis writing to disk, so neither a running save
// nor terminating the pod can put the old dataset back over files a restore
// is about to place. CONFIG SET only stops future saves: a BGSAVE already
// running would later rename its snapshot over the restored dump.rdb, so this
// also waits for it to finish.
func (x *Executor) DisablePersistence(ctx context.Context, t Target) error {
	if _, err := x.RedisCLI(ctx, t, "CONFIG", "SET", "appendonly", "no"); err != nil {
		return fmt.Errorf("failed to disable AOF on %s: %w", t.Pod, err)
	}
	if _, err := x.RedisCLI(ctx, t, "CONFIG", "SET", "save", ""); err != nil {
		return fmt.Errorf("failed to disable RDB snapshots on %s: %w", t.Pod, err)
	}
	if _, err := x.waitPersistenceIdle(ctx, t, time.Now().Add(persistenceQuiesceTimeout)); err != nil {
		return fmt.Errorf("persistence on %s did not go idle after being disabled: %w", t.Pod, err)
	}
	return nil
}

// EnablePersistence reverses DisablePersistence from the captured layout.
func (x *Executor) EnablePersistence(ctx context.Context, t Target, l Layout) error {
	if l.AppendOnly {
		if _, err := x.RedisCLI(ctx, t, "CONFIG", "SET", "appendonly", "yes"); err != nil {
			return fmt.Errorf("failed to re-enable AOF on %s: %w", t.Pod, err)
		}
	}
	if _, err := x.RedisCLI(ctx, t, "CONFIG", "SET", "save", l.SavePolicy); err != nil {
		return fmt.Errorf("failed to restore save policy on %s: %w", t.Pod, err)
	}
	return nil
}

// ClearData empties a replica on disk and in memory so it restarts with
// nothing and cannot be elected holding pre-restore data.
func (x *Executor) ClearData(ctx context.Context, t Target, l Layout) error {
	if err := x.DisablePersistence(ctx, t); err != nil {
		return err
	}
	// A replica is read-only and refuses FLUSHALL.
	if err := x.PromoteMaster(ctx, t); err != nil {
		return err
	}
	if _, err := x.Exec(ctx, t, append([]string{"rm", "-rf"}, l.DataPaths()...)...); err != nil {
		return fmt.Errorf("failed to clear data on %s: %w", t.Pod, err)
	}
	if _, err := x.RedisCLI(ctx, t, "FLUSHALL"); err != nil {
		return fmt.Errorf("failed to flush %s: %w", t.Pod, err)
	}
	return nil
}

// PromoteMaster detaches a pod from any master it is following.
func (x *Executor) PromoteMaster(ctx context.Context, t Target) error {
	if _, err := x.RedisCLI(ctx, t, "REPLICAOF", "NO", "ONE"); err != nil {
		return fmt.Errorf("failed to promote %s to master: %w", t.Pod, err)
	}
	return nil
}

// FollowMaster points a pod at the master and waits for the initial sync.
func (x *Executor) FollowMaster(ctx context.Context, t Target, masterHost string, masterPort int, timeout time.Duration) error {
	port := strconv.Itoa(masterPort)
	if _, err := x.RedisCLI(ctx, t, "REPLICAOF", masterHost, port); err != nil {
		return fmt.Errorf("failed to point %s at %s:%s: %w", t.Pod, masterHost, port, err)
	}
	return x.WaitReplicaSynced(ctx, t, masterHost, masterPort, timeout)
}

// WaitReplicaSynced waits until the pod has an up link to this master with no
// bulk transfer still in flight. It sends no command, so it also serves
// cluster replicas attached with CLUSTER REPLICATE.
func (x *Executor) WaitReplicaSynced(ctx context.Context, t Target, masterHost string, masterPort int, timeout time.Duration) error {
	port := strconv.Itoa(masterPort)
	status := "unknown"
	err := Poll(ctx, 2*time.Second, timeout, func() (bool, error) {
		info, err := x.InfoSection(ctx, t, "replication")
		if err != nil {
			return false, nil
		}
		status = info["master_link_status"]
		return status == "up" && info["master_host"] == masterHost &&
			info["master_port"] == port && info["master_sync_in_progress"] == "0", nil
	})
	if errors.Is(err, ErrPollTimeout) {
		return fmt.Errorf("timed out after %s waiting for %s to sync from %s (master_link_status=%s)",
			timeout, t.Pod, masterHost, status)
	}
	return err
}

// RedisPort reports the client port. Under TLS the operator sets port 0 and
// listens on tls-port, which is what peers must be given.
func (x *Executor) RedisPort(ctx context.Context, t Target) (int, error) {
	for _, key := range []string{"port", "tls-port"} {
		out, err := x.ConfigGet(ctx, t, key)
		if err != nil {
			return 0, err
		}
		if n, convErr := strconv.Atoi(strings.TrimSpace(out)); convErr == nil && n > 0 {
			return n, nil
		}
	}
	return 0, fmt.Errorf("%s reports neither a plaintext port nor a tls-port", t.Pod)
}
