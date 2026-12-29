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

// Package backuputil holds what the RedisBackup and RedisRestore controllers
// share: resolving the pods behind a Redis CR, execing into them, and moving
// files between them and S3.
package backuputil

import (
	"context"
	"fmt"

	rvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redis/v1beta2"
	rcvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/rediscluster/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TargetKind is the kind of Redis workload a backup or restore points at.
type TargetKind string

const (
	KindRedis            TargetKind = "Redis"
	KindRedisReplication TargetKind = "RedisReplication"
	KindRedisCluster     TargetKind = "RedisCluster"
	// KindRedisSentinel is never a target, but restoring the replication it
	// watches has to suspend it.
	KindRedisSentinel TargetKind = "RedisSentinel"
)

// RestoreOwnerAnnotation records which RedisRestore set a skip-reconcile
// annotation, so a restore never clears a pause it does not own.
const RestoreOwnerAnnotation = "redisrestore.redis.redis.opstreelabs.in/restore-owner"

// SkipReconcileAnnotation returns the annotation that suspends the controller
// owning this kind.
func SkipReconcileAnnotation(kind TargetKind) (string, bool) {
	switch kind {
	case KindRedis:
		return common.RedisSkipReconcileAnnotation, true
	case KindRedisReplication:
		return common.RedisReplicationSkipReconcileAnnotation, true
	case KindRedisCluster:
		return common.RedisClusterSkipReconcileAnnotation, true
	case KindRedisSentinel:
		return common.RedisSentinelSkipReconcileAnnotation, true
	default:
		return "", false
	}
}

// Target is one Redis pod behind a CR. Names follow the operator's own
// conventions (see internal/k8sutils/redis-*.go):
//
//	Redis "foo"            -> sts foo,        pod foo-0,        container foo
//	RedisReplication "foo" -> sts foo,        pod foo-<i>,      container foo
//	RedisCluster "foo"     -> sts foo-leader, pod foo-leader-i, container foo-leader
//	                          sts foo-follower, ...
type Target struct {
	Kind        TargetKind
	Namespace   string
	StatefulSet string
	Pod         string
	Container   string
	Shard       int
	OwnerName   string
	Ordinal     int32

	// Primary pods hold a distinct copy of the data and are what a backup
	// reads: the standalone pod, the replication master, each cluster leader.
	// The rest derive their data by replication; a restore empties them so
	// they cannot come back holding pre-restore data.
	Primary bool
}

// Primaries returns the targets a backup reads from.
func Primaries(targets []Target) []Target { return filter(targets, true) }

// Secondaries returns the targets that derive their data by replication.
func Secondaries(targets []Target) []Target { return filter(targets, false) }

func filter(targets []Target, primary bool) []Target {
	out := make([]Target, 0, len(targets))
	for _, t := range targets {
		if t.Primary == primary {
			out = append(out, t)
		}
	}
	return out
}

// StatefulSetNames lists every distinct StatefulSet the targets live in.
func StatefulSetNames(targets []Target) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range targets {
		if !seen[t.StatefulSet] {
			seen[t.StatefulSet] = true
			out = append(out, t.StatefulSet)
		}
	}
	return out
}

// ResolveKind returns explicit if set, otherwise discovers the kind of the CR
// with this name.
func ResolveKind(ctx context.Context, c client.Client, namespace, name string, explicit TargetKind) (TargetKind, error) {
	if explicit != "" {
		return explicit, nil
	}
	key := types.NamespacedName{Namespace: namespace, Name: name}
	candidates := []struct {
		kind TargetKind
		obj  client.Object
	}{
		{KindRedis, &rvb2.Redis{}},
		{KindRedisReplication, &rrvb2.RedisReplication{}},
		{KindRedisCluster, &rcvb2.RedisCluster{}},
	}
	for _, cand := range candidates {
		err := c.Get(ctx, key, cand.obj)
		if err == nil {
			return cand.kind, nil
		}
		if !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("failed to look up %s %q: %w", cand.kind, name, err)
		}
	}
	return "", fmt.Errorf("no Redis, RedisReplication or RedisCluster named %q found in namespace %q", name, namespace)
}

// Resolve returns every pod behind the CR, sized from the live StatefulSets.
func Resolve(ctx context.Context, c client.Client, namespace, name string, kind TargetKind) ([]Target, error) {
	switch kind {
	case KindRedis:
		if _, err := getSts(ctx, c, namespace, name); err != nil {
			return nil, err
		}
		return []Target{newTarget(kind, namespace, name, name, 0, 0, true)}, nil
	case KindRedisReplication:
		return resolveReplication(ctx, c, namespace, name)
	case KindRedisCluster:
		return resolveCluster(ctx, c, namespace, name)
	default:
		return nil, fmt.Errorf("unsupported target kind %q (supported: Redis, RedisReplication, RedisCluster)", kind)
	}
}

func newTarget(kind TargetKind, namespace, owner, sts string, shard int, ordinal int32, primary bool) Target {
	return Target{
		Kind: kind, Namespace: namespace, OwnerName: owner,
		StatefulSet: sts, Pod: fmt.Sprintf("%s-%d", sts, ordinal), Container: sts,
		Shard: shard, Ordinal: ordinal, Primary: primary,
	}
}

// resolveReplication returns every pod with pod-0 provisionally primary; the
// backup re-marks the real master with ResolveReplicationPrimary.
func resolveReplication(ctx context.Context, c client.Client, namespace, name string) ([]Target, error) {
	sts, err := getSts(ctx, c, namespace, name)
	if err != nil {
		return nil, err
	}
	n := replicas(sts)
	if n == 0 {
		return nil, fmt.Errorf("statefulset %q has no replicas", name)
	}
	targets := make([]Target, 0, n)
	for i := range n {
		targets = append(targets, newTarget(KindRedisReplication, namespace, name, name, 0, i, i == 0))
	}
	return targets, nil
}

// resolveCluster returns one primary per leader (each a distinct slot range)
// followed by the followers.
func resolveCluster(ctx context.Context, c client.Client, namespace, name string) ([]Target, error) {
	leaderSts := name + "-leader"
	leaders, err := getSts(ctx, c, namespace, leaderSts)
	if err != nil {
		return nil, err
	}
	n := replicas(leaders)
	if n == 0 {
		return nil, fmt.Errorf("statefulset %q has no replicas to back up", leaderSts)
	}
	targets := make([]Target, 0, n*2)
	for i := range n {
		targets = append(targets, newTarget(KindRedisCluster, namespace, name, leaderSts, int(i), i, true))
	}
	// A cluster without followers is valid; failing to look them up is not,
	// or a restore would leave running followers holding the old data.
	followerSts := name + "-follower"
	followers, err := getSts(ctx, c, namespace, followerSts)
	if apierrors.IsNotFound(err) {
		return targets, nil
	}
	if err != nil {
		return nil, err
	}
	for i := range replicas(followers) {
		targets = append(targets, newTarget(KindRedisCluster, namespace, name, followerSts, int(i), i, false))
	}
	return targets, nil
}

// RoleProbe reports a pod's replication role and attached replica count.
type RoleProbe func(Target) (role string, connectedSlaves int, err error)

// ResolveReplicationPrimary marks the pod that is really the master, so a
// backup is never taken from a replica whose link may be down.
//
// In a split brain the master with replicas attached is the live side; if
// none has any, it refuses rather than guess.
func ResolveReplicationPrimary(targets []Target, probe RoleProbe) ([]Target, error) {
	best, bestSlaves, masters, firstErr := findMaster(targets, probe)
	if best < 0 {
		if firstErr != nil {
			return nil, fmt.Errorf("could not identify the replication master: %w", firstErr)
		}
		return nil, fmt.Errorf("no pod in the replication reports role:master; refusing to back up a replica")
	}
	if masters > 1 && bestSlaves == 0 {
		return nil, fmt.Errorf("%d pods report role:master and none has replicas attached; "+
			"the replication is split-brained, refusing to guess which side is live", masters)
	}
	out := make([]Target, len(targets))
	copy(out, targets)
	for i := range out {
		out[i].Primary = i == best
	}
	return out, nil
}

func findMaster(targets []Target, probe RoleProbe) (best, bestSlaves, masters int, firstErr error) {
	best, bestSlaves = -1, -1
	for i, t := range targets {
		role, slaves, err := probe(t)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if role != "master" {
			continue
		}
		masters++
		if slaves > bestSlaves {
			best, bestSlaves = i, slaves
		}
	}
	return best, bestSlaves, masters, firstErr
}

func getSts(ctx context.Context, c client.Client, namespace, name string) (*appsv1.StatefulSet, error) {
	sts := &appsv1.StatefulSet{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, sts); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("statefulset %q not found in namespace %q: %w", name, namespace, err)
		}
		return nil, fmt.Errorf("failed to get statefulset %q: %w", name, err)
	}
	return sts, nil
}

func replicas(sts *appsv1.StatefulSet) int32 {
	if sts.Spec.Replicas == nil {
		return 1
	}
	return *sts.Spec.Replicas
}
