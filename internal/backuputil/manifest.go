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
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// ManifestVersion is bumped when the on-disk backup layout changes.
const ManifestVersion = 1

// ManifestFile is the archive's manifest, relative to the backup prefix.
const ManifestFile = "manifest.json"

// Manifest describes an archive. It is uploaded last, so its presence marks a
// complete backup.
type Manifest struct {
	Version     int        `json:"version"`
	Kind        TargetKind `json:"kind"`
	OwnerName   string     `json:"ownerName"`
	Shards      int        `json:"shards"`
	CreatedAt   string     `json:"createdAt"`
	PerShard    []Layout   `json:"perShard"`
	RedisServer string     `json:"redisServer,omitempty"`

	// Files maps each archive file (slash-separated, relative to the prefix)
	// to its size, so a restore can reject a missing or truncated file before
	// touching the target.
	Files map[string]int64 `json:"files,omitempty"`
}

// Keyspace is a server's key population summed over every database.
type Keyspace struct {
	Keys    int64
	Expires int64
}

// ParseKeyspace sums the "dbN:keys=K,expires=E,..." lines of INFO keyspace.
func ParseKeyspace(info map[string]string) (Keyspace, error) {
	var ks Keyspace
	for k, v := range info {
		if !strings.HasPrefix(k, "db") {
			continue
		}
		for field := range strings.SplitSeq(v, ",") {
			name, val, _ := strings.Cut(field, "=")
			var dst *int64
			switch strings.TrimSpace(name) {
			case "keys":
				dst = &ks.Keys
			case "expires":
				dst = &ks.Expires
			default:
				continue
			}
			n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64)
			if err != nil {
				return ks, fmt.Errorf("bad keyspace field %s=%q: %w", k, field, err)
			}
			*dst += n
		}
	}
	return ks, nil
}

// Keyspace reads the server's key population across all databases.
func (x *Executor) Keyspace(ctx context.Context, t Target) (Keyspace, error) {
	info, err := x.InfoSection(ctx, t, "keyspace")
	if err != nil {
		return Keyspace{}, fmt.Errorf("failed to read INFO keyspace on %s: %w", t.Pod, err)
	}
	ks, err := ParseKeyspace(info)
	if err != nil {
		return Keyspace{}, fmt.Errorf("%s: %w", t.Pod, err)
	}
	return ks, nil
}

// CaptureShardInfo records the shard's key count and, for a cluster node, its
// ID and slot ranges. Run it after Snapshot and the copy.
//
// The count is exact only when nothing changed since the snapshot's fork
// (rdb_changes_since_last_save == 0 counts every write, delete, expiry and
// eviction) and no key has a TTL that could lapse before a restore.
func (x *Executor) CaptureShardInfo(ctx context.Context, t Target, l *Layout) error {
	l.SourcePod = t.Pod
	ks, err := x.Keyspace(ctx, t)
	if err != nil {
		return err
	}
	persistence, err := x.InfoSection(ctx, t, "persistence")
	if err != nil {
		return fmt.Errorf("failed to read INFO persistence on %s: %w", t.Pod, err)
	}
	l.DBSize = ks.Keys
	l.DBSizeExact = persistence["rdb_changes_since_last_save"] == "0" && ks.Expires == 0

	if !l.ClusterEnabled {
		return nil
	}
	if l.NodeID, err = x.NodeID(ctx, t); err != nil {
		return err
	}
	nodes, err := x.RedisCLI(ctx, t, "CLUSTER", "NODES")
	if err != nil {
		return fmt.Errorf("failed to read CLUSTER NODES on %s: %w", t.Pod, err)
	}
	l.Slots = parseOwnedSlots(nodes)
	return nil
}

// parseOwnedSlots returns the slot tokens on the "myself" line of CLUSTER
// NODES, skipping bracketed slots in transit.
func parseOwnedSlots(clusterNodes string) []string {
	for line := range strings.SplitSeq(strings.ReplaceAll(clusterNodes, "\r\n", "\n"), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 8 || !strings.Contains(fields[2], "myself") {
			continue
		}
		var slots []string
		for _, f := range fields[8:] {
			if !strings.HasPrefix(f, "[") {
				slots = append(slots, f)
			}
		}
		return slots
	}
	return nil
}

// listFiles maps every regular file under dir (slash-separated relative
// path) to its size.
func listFiles(dir string) (map[string]int64, error) {
	files := map[string]int64{}
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || !info.Mode().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = info.Size()
		return nil
	})
	return files, err
}

// InventoryFiles is listFiles without the manifest itself.
func InventoryFiles(dir string) (map[string]int64, error) {
	files, err := listFiles(dir)
	delete(files, ManifestFile)
	return files, err
}

// VerifyFiles checks a downloaded archive against the manifest's inventory.
func (m Manifest) VerifyFiles(dir string) error {
	if m.Files == nil {
		return nil
	}
	got, err := InventoryFiles(dir)
	if err != nil {
		return fmt.Errorf("failed to inventory the downloaded backup: %w", err)
	}
	var problems []string
	for name, size := range m.Files {
		have, ok := got[name]
		switch {
		case !ok:
			problems = append(problems, name+" is missing")
		case have != size:
			problems = append(problems, fmt.Sprintf("%s is %d bytes, manifest recorded %d", name, have, size))
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return fmt.Errorf("backup is incomplete or corrupt: %s", strings.Join(problems, "; "))
	}
	return nil
}
