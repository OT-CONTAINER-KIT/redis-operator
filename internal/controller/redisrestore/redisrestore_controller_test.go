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

package redisrestore

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OT-CONTAINER-KIT/redis-operator/internal/backuputil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

func podWith(statuses ...corev1.ContainerStatus) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "redis-0", Namespace: "ns"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: statuses},
	}
}

// C1: the exporter sidecar has no readiness probe and is Ready the instant it
// starts. waitPodReady must key on the Redis container, not on any container.
func TestWaitPodReadyIgnoresReadySidecar(t *testing.T) {
	pod := podWith(
		corev1.ContainerStatus{Name: "redis-exporter", Ready: true},
		corev1.ContainerStatus{Name: "redis", Ready: false},
	)
	r := &Reconciler{K8sClient: k8sfake.NewSimpleClientset(pod)}
	x := &backuputil.Executor{K8sClient: r.K8sClient}
	target := backuputil.Target{Namespace: "ns", Pod: "redis-0", Container: "redis"}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := r.waitPodReady(ctx, x, target)
	require.Error(t, err, "a NotReady redis container must keep the restore waiting")
	assert.True(t, errors.Is(err, context.DeadlineExceeded), "expected to still be waiting, got %v", err)
}

func TestWaitPodReadySurfacesCrashLoop(t *testing.T) {
	pod := podWith(corev1.ContainerStatus{
		Name:                 "redis",
		State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Message: "Bad file format reading the append only file"}},
	})
	r := &Reconciler{K8sClient: k8sfake.NewSimpleClientset(pod)}
	x := &backuputil.Executor{K8sClient: r.K8sClient}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := r.waitPodReady(ctx, x, backuputil.Target{Namespace: "ns", Pod: "redis-0", Container: "redis"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "crash-looping")
	assert.Contains(t, err.Error(), "Bad file format")
}

func TestCheckShardCompatible(t *testing.T) {
	tgt := backuputil.Target{Pod: "p-0"}
	rdbOnly := backuputil.Layout{DBFilename: "dump.rdb"}
	aof7 := backuputil.Layout{DBFilename: "dump.rdb", AppendOnly: true, AppendDirname: "appendonlydir", AppendFilename: "appendonly.aof"}
	aof6 := backuputil.Layout{DBFilename: "dump.rdb", AppendOnly: true, AppendFilename: "appendonly.aof"}

	require.NoError(t, checkShardCompatible(tgt, rdbOnly, rdbOnly))
	require.NoError(t, checkShardCompatible(tgt, aof7, rdbOnly), "an AOF archive still carries dump.rdb")
	require.NoError(t, checkShardCompatible(tgt, aof7, aof7))
	require.NoError(t, checkShardCompatible(tgt, aof6, aof7), "Redis 7 converts a legacy single AOF")
	require.NoError(t, checkShardCompatible(tgt, aof6, aof6))

	assert.ErrorContains(t, checkShardCompatible(tgt, rdbOnly, aof7), "only contains an RDB")
	assert.ErrorContains(t, checkShardCompatible(tgt, rdbOnly, aof6), "only contains an RDB")
	assert.ErrorContains(t, checkShardCompatible(tgt, aof7, aof6), "multi-part AOF")
}

// C4: the restored count is asserted, not just logged.
func TestCheckRestoredKeys(t *testing.T) {
	exact := backuputil.Layout{DBSize: 2000, DBSizeExact: true}
	approx := backuputil.Layout{DBSize: 2000}

	require.NoError(t, checkRestoredKeys("p", 2000, exact))
	assert.ErrorContains(t, checkRestoredKeys("p", 1999, exact), "exactly 2000")
	assert.ErrorContains(t, checkRestoredKeys("p", 2001, exact), "exactly 2000")

	require.NoError(t, checkRestoredKeys("p", 1990, approx), "drift from live writes is tolerated")
	require.NoError(t, checkRestoredKeys("p", 2050, approx))
	assert.ErrorContains(t, checkRestoredKeys("p", 0, approx), "is empty")
	assert.ErrorContains(t, checkRestoredKeys("p", 900, approx), "did not load correctly")

	require.NoError(t, checkRestoredKeys("p", 0, backuputil.Layout{DBSize: 0, DBSizeExact: true}),
		"an empty backup restores to an empty server")
}

func TestReadManifest(t *testing.T) {
	write := func(t *testing.T, m any) string {
		t.Helper()
		dir := t.TempDir()
		blob, err := json.Marshal(m)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, backuputil.ManifestFile), blob, 0o600))
		return dir
	}

	_, err := readManifest(t.TempDir())
	assert.ErrorContains(t, err, "upload never finished")

	_, err = readManifest(write(t, backuputil.Manifest{Version: 99}))
	assert.ErrorContains(t, err, "version 99")

	_, err = readManifest(write(t, backuputil.Manifest{
		Version: backuputil.ManifestVersion, Shards: 3,
		PerShard: []backuputil.Layout{{}},
	}))
	assert.ErrorContains(t, err, "declares 3 shards but describes 1")

	m, err := readManifest(write(t, backuputil.Manifest{
		Version: backuputil.ManifestVersion, Kind: backuputil.KindRedis,
		Shards: 1, PerShard: []backuputil.Layout{{DBFilename: "dump.rdb", DBSize: 5}},
	}))
	require.NoError(t, err)
	assert.Equal(t, backuputil.KindRedis, m.Kind)
	assert.EqualValues(t, 5, m.PerShard[0].DBSize)
}
