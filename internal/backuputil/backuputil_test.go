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
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestParseSlotRangesAndRanges(t *testing.T) {
	set, err := ParseSlotRanges([]string{"0-5460", "10923", "10924-16383"})
	require.NoError(t, err)
	assert.Equal(t, 5461+1+5460, set.Count())
	assert.Equal(t, [][2]int{{0, 5460}, {10923, 16383}}, set.Ranges())

	for _, bad := range [][]string{
		{"[5461->-abc]"}, // mid-migration
		{"x-10"},
		{"10-y"},
		{"16384"},
		{"20-10"},
		{"-1"},
	} {
		_, err := ParseSlotRanges(bad)
		assert.Error(t, err, "tokens %v must be rejected", bad)
	}
}

func TestSlotSetMinusAndSubset(t *testing.T) {
	all, _ := ParseSlotRanges([]string{"0-99"})
	some, _ := ParseSlotRanges([]string{"10-19", "50"})
	other, _ := ParseSlotRanges([]string{"100"})

	assert.True(t, some.SubsetOf(all))
	assert.False(t, other.SubsetOf(all))
	assert.Equal(t, 89, all.Minus(some).Count())
	assert.Equal(t, [][2]int{{0, 9}, {20, 49}, {51, 99}}, all.Minus(some).Ranges())
}

func TestParseOwnedSlots(t *testing.T) {
	nodes := "a1 10.0.0.1:6379@16379 master - 0 0 1 connected 0-100\r\n" +
		"b2 10.0.0.2:6379@16379 myself,master - 0 0 2 connected 101-200 300 [201->-a1] [202-<-a1]\r\n" +
		"c3 10.0.0.3:6379@16379 slave b2 0 0 2 connected\r\n"
	assert.Equal(t, []string{"101-200", "300"}, parseOwnedSlots(nodes))
	assert.Empty(t, parseOwnedSlots("c3 10.0.0.3:6379@16379 myself,slave b2 0 0 2 connected"))
}

func TestParseKeyspace(t *testing.T) {
	ks, err := ParseKeyspace(map[string]string{
		"db0":   "keys=1000,expires=0,avg_ttl=0",
		"db3":   "keys=5,expires=2,avg_ttl=9000",
		"other": "ignored",
	})
	require.NoError(t, err)
	assert.Equal(t, Keyspace{Keys: 1005, Expires: 2}, ks)

	ks, err = ParseKeyspace(map[string]string{})
	require.NoError(t, err)
	assert.Equal(t, Keyspace{}, ks, "an empty server reports no db lines")

	_, err = ParseKeyspace(map[string]string{"db0": "keys=lots"})
	assert.Error(t, err)
}

func TestResolveReplicationPrimary(t *testing.T) {
	targets := []Target{{Pod: "r-0", Primary: true}, {Pod: "r-1"}, {Pod: "r-2"}}
	type reply struct {
		role   string
		slaves int
		err    error
	}
	probeOf := func(m map[string]reply) func(Target) (string, int, error) {
		return func(t Target) (string, int, error) { r := m[t.Pod]; return r.role, r.slaves, r.err }
	}
	primaryOf := func(ts []Target) string {
		for _, t := range ts {
			if t.Primary {
				return t.Pod
			}
		}
		return ""
	}

	t.Run("picks the real master after a failover", func(t *testing.T) {
		out, err := ResolveReplicationPrimary(targets, probeOf(map[string]reply{
			"r-0": {role: "slave"}, "r-1": {role: "master", slaves: 2}, "r-2": {role: "slave"},
		}))
		require.NoError(t, err)
		assert.Equal(t, "r-1", primaryOf(out))
		assert.True(t, targets[0].Primary, "input slice must not be mutated")
	})

	t.Run("split brain resolves to the side with replicas", func(t *testing.T) {
		out, err := ResolveReplicationPrimary(targets, probeOf(map[string]reply{
			"r-0": {role: "master"}, "r-1": {role: "slave"}, "r-2": {role: "master", slaves: 1},
		}))
		require.NoError(t, err)
		assert.Equal(t, "r-2", primaryOf(out))
	})

	t.Run("split brain with no replicas is refused", func(t *testing.T) {
		_, err := ResolveReplicationPrimary(targets, probeOf(map[string]reply{
			"r-0": {role: "master"}, "r-1": {role: "master"}, "r-2": {role: "slave"},
		}))
		assert.ErrorContains(t, err, "split-brained")
	})

	t.Run("no master is refused, surfacing the probe error", func(t *testing.T) {
		_, err := ResolveReplicationPrimary(targets, probeOf(map[string]reply{
			"r-0": {err: errors.New("exec failed")}, "r-1": {role: "slave"}, "r-2": {role: "slave"},
		}))
		assert.ErrorContains(t, err, "exec failed")
	})
}

func TestResolve(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	sts := func(name string, n int32) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
			Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To(n)},
		}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		sts("std", 1), sts("repl", 3), sts("rc-leader", 3), sts("rc-follower", 3),
	).Build()
	ctx := context.Background()

	got, err := Resolve(ctx, c, "ns", "std", KindRedis)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, Target{
		Kind: KindRedis, Namespace: "ns", OwnerName: "std", StatefulSet: "std",
		Pod: "std-0", Container: "std", Primary: true,
	}, got[0])

	got, err = Resolve(ctx, c, "ns", "repl", KindRedisReplication)
	require.NoError(t, err)
	require.Len(t, got, 3, "every replication pod is returned so the restore can empty replicas")
	assert.Len(t, Primaries(got), 1)
	assert.Equal(t, "repl-0", Primaries(got)[0].Pod)
	assert.Equal(t, []string{"repl"}, StatefulSetNames(got))

	got, err = Resolve(ctx, c, "ns", "rc", KindRedisCluster)
	require.NoError(t, err)
	require.Len(t, got, 6)
	leaders, followers := Primaries(got), Secondaries(got)
	require.Len(t, leaders, 3)
	require.Len(t, followers, 3)
	for i, l := range leaders {
		assert.Equal(t, i, l.Shard)
		assert.Equal(t, "rc-leader", l.Container)
	}
	assert.Equal(t, "rc-follower-2", followers[2].Pod)
	assert.ElementsMatch(t, []string{"rc-leader", "rc-follower"}, StatefulSetNames(got))

	_, err = Resolve(ctx, c, "ns", "missing", KindRedis)
	assert.ErrorContains(t, err, "not found")
	_, err = Resolve(ctx, c, "ns", "std", KindRedisSentinel)
	assert.ErrorContains(t, err, "unsupported target kind")
}

func TestManifestVerifyFiles(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "shard-0", "data", "appendonlydir"), 0o750))
	write := func(rel, body string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, rel), []byte(body), 0o600))
	}
	write("shard-0/data/dump.rdb", "REDIS0011")
	write("shard-0/data/appendonlydir/appendonly.aof.1.base.rdb", "base")
	write(ManifestFile, "{}")

	files, err := InventoryFiles(dir)
	require.NoError(t, err)
	assert.Equal(t, map[string]int64{
		"shard-0/data/dump.rdb":                                9,
		"shard-0/data/appendonlydir/appendonly.aof.1.base.rdb": 4,
	}, files, "the manifest is not part of its own inventory")

	m := Manifest{Files: files}
	require.NoError(t, m.VerifyFiles(dir))
	require.NoError(t, Manifest{}.VerifyFiles(dir), "archives without an inventory are accepted")

	write("shard-0/data/dump.rdb", "REDIS")
	require.NoError(t, os.Remove(filepath.Join(dir, "shard-0/data/appendonlydir/appendonly.aof.1.base.rdb")))
	err = m.VerifyFiles(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "appendonly.aof.1.base.rdb is missing")
	assert.Contains(t, err.Error(), "dump.rdb is 5 bytes, manifest recorded 9")
}

func TestLayoutDataPaths(t *testing.T) {
	assert.Equal(t, []string{"/data/dump.rdb"},
		Layout{Dir: "/data", DBFilename: "dump.rdb"}.DataPaths())
	assert.Equal(t, []string{"/data/dump.rdb", "/data/appendonlydir"},
		Layout{Dir: "/data", DBFilename: "dump.rdb", AppendOnly: true, AppendDirname: "appendonlydir", AppendFilename: "appendonly.aof"}.DataPaths())
	assert.Equal(t, []string{"/data/dump.rdb", "/data/appendonly.aof"},
		Layout{Dir: "/data", DBFilename: "dump.rdb", AppendOnly: true, AppendFilename: "appendonly.aof"}.DataPaths(),
		"Redis 6 keeps a single AOF file, which must be cleared too")
}

func TestExtractTarRefusesEscapes(t *testing.T) {
	build := func(entries map[string]byte) *bytes.Buffer {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for name, typ := range entries {
			hdr := &tar.Header{Name: name, Typeflag: typ, Mode: 0o600}
			switch typ {
			case tar.TypeSymlink:
				hdr.Linkname = "/etc"
			case tar.TypeReg:
				hdr.Size = 1
			}
			require.NoError(t, tw.WriteHeader(hdr))
			if typ == tar.TypeReg {
				_, _ = tw.Write([]byte("x"))
			}
		}
		require.NoError(t, tw.Close())
		return &buf
	}

	dir := t.TempDir()
	require.NoError(t, extractTar(build(map[string]byte{"ok/dump.rdb": tar.TypeReg, "link": tar.TypeSymlink}), dir))
	_, err := os.Stat(filepath.Join(dir, "ok", "dump.rdb"))
	require.NoError(t, err)
	_, err = os.Lstat(filepath.Join(dir, "link"))
	assert.True(t, os.IsNotExist(err), "symlinks are never materialised")

	for _, name := range []string{"../escape", "/abs/path", "a/../../b"} {
		err := extractTar(build(map[string]byte{name: tar.TypeReg}), t.TempDir())
		assert.Error(t, err, "entry %q must be refused", name)
	}
}

func TestSkipReconcileAnnotation(t *testing.T) {
	for _, k := range []TargetKind{KindRedis, KindRedisReplication, KindRedisCluster, KindRedisSentinel} {
		a, ok := SkipReconcileAnnotation(k)
		assert.True(t, ok, k)
		assert.NotEmpty(t, a, k)
	}
	_, ok := SkipReconcileAnnotation("Bogus")
	assert.False(t, ok)
}
