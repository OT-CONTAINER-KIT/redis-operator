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
	"fmt"

	"github.com/OT-CONTAINER-KIT/redis-operator/internal/backuputil"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// restoreCluster rebuilds a RedisCluster from a per-shard archive.
//
// nodes.conf is never restored: its node IDs and peer IPs belong to the old
// pods. Each leader is dissolved, loaded with its shard and restarted as a
// fresh node; slot ownership is rebuilt from the manifest, the leaders are
// meshed, and the followers rejoin last.
func (run *restoreRun) restoreCluster(ctx context.Context) error {
	expected, err := expectedSlots(run.manifest)
	if err != nil {
		return err
	}
	if err := run.stopFollowers(ctx); err != nil {
		return err
	}
	ids, addrs, err := run.rebuildLeaders(ctx, expected)
	if err != nil {
		return err
	}
	if err := run.attachFollowers(ctx, ids, addrs); err != nil {
		return err
	}
	if err := run.labelCluster(ctx); err != nil {
		return err
	}
	run.log.Info("Cluster restored", "leaders", len(run.primaries), "followers", len(run.secondaries))
	return nil
}

// expectedSlots checks the manifest describes a complete, disjoint keyspace
// and returns each shard's slots.
func expectedSlots(m backuputil.Manifest) ([]backuputil.SlotSet, error) {
	expected := make([]backuputil.SlotSet, len(m.PerShard))
	var union backuputil.SlotSet
	for i, shard := range m.PerShard {
		set, err := backuputil.ParseSlotRanges(shard.Slots)
		if err != nil {
			return nil, fmt.Errorf("shard %d: %w", i, err)
		}
		if set.Count() == 0 {
			return nil, fmt.Errorf("shard %d owned no slots when it was backed up; cannot rebuild the keyspace from it", i)
		}
		if overlap := set.Minus(set.Minus(union)); overlap.Count() > 0 {
			return nil, fmt.Errorf("shard %d and an earlier shard both claim slot %d; the backup's slot map is inconsistent",
				i, overlap.Ranges()[0][0])
		}
		for slot := range set {
			union[slot] = union[slot] || set[slot]
		}
		expected[i] = set
	}
	if got := union.Count(); got != backuputil.TotalSlots {
		return nil, fmt.Errorf("backup covers %d of %d slots; a cluster cannot be rebuilt from an incomplete keyspace", got, backuputil.TotalSlots)
	}
	return expected, nil
}

func (run *restoreRun) followerSts() string {
	if len(run.secondaries) == 0 {
		return ""
	}
	return run.secondaries[0].StatefulSet
}

// stopFollowers scales the followers to zero before any leader restarts: the
// leader preStop hook fails over to a replica, which would then serve the
// old data. Waiting for the scale-down also proves the suspension took.
func (run *restoreRun) stopFollowers(ctx context.Context) error {
	name := run.followerSts()
	if name == "" {
		return nil
	}
	sts, err := run.r.K8sClient.AppsV1().StatefulSets(run.ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get statefulset %q: %w", name, err)
	}
	if pol := sts.Spec.PersistentVolumeClaimRetentionPolicy; pol != nil &&
		pol.WhenScaled == appsv1.DeletePersistentVolumeClaimRetentionPolicyType {
		return fmt.Errorf("statefulset %q has persistentVolumeClaimRetentionPolicy.whenScaled=Delete; "+
			"a cluster restore scales it to zero and would destroy its volumes. Set whenScaled to Retain first", name)
	}
	if err := run.r.scale(ctx, run.ns, name, 0); err != nil {
		return err
	}
	if err := run.r.waitScaledDown(ctx, run.ns, name); err != nil {
		return err
	}
	run.log.Info("Followers scaled down", "statefulset", name)
	return nil
}

// rebuildLeaders reloads every leader and forms a healthy leader-only
// cluster. Leaders are dissolved in place rather than scaled away, which
// would load the old dataset once more for nothing.
func (run *restoreRun) rebuildLeaders(ctx context.Context, expected []backuputil.SlotSet) ([]string, []backuputil.ClusterAddress, error) {
	if err := run.r.waitAllReady(ctx, run.x, run.primaries); err != nil {
		return nil, nil, err
	}
	if err := run.markDestructive(ctx); err != nil {
		return nil, nil, err
	}
	if err := run.reloadLeaders(ctx); err != nil {
		return nil, nil, err
	}
	if err := run.r.restartPods(ctx, run.x, run.primaries); err != nil {
		return nil, nil, err
	}
	ids, err := run.assignSlots(ctx, expected)
	if err != nil {
		return nil, nil, err
	}
	addrs, err := run.meshLeaders(ctx)
	if err != nil {
		return nil, nil, err
	}
	return ids, addrs, run.verifyPrimaries(ctx)
}

func (run *restoreRun) reloadLeaders(ctx context.Context) error {
	for i, t := range run.primaries {
		layout, err := run.x.DiscoverLayout(ctx, t)
		if err != nil {
			return fmt.Errorf("shard %d (%s): %w", i, t.Pod, err)
		}
		if err := checkShardCompatible(t, run.manifest.PerShard[i], layout); err != nil {
			return err
		}
		if err := run.x.DissolveClusterNode(ctx, t, layout); err != nil {
			return fmt.Errorf("shard %d: %w", i, err)
		}
		if err := run.loadShard(ctx, t, i, run.manifest.PerShard[i], layout); err != nil {
			return err
		}
		run.log.Info("Leader dissolved and reloaded", "pod", t.Pod, "shard", i)
	}
	return nil
}

// assignSlots gives each restarted leader its backed-up slots and a distinct
// epoch, while every leader is still alone (SET-CONFIG-EPOCH is refused once
// a node knows a peer). A leader loading keys claims their slots by itself;
// the rest of its range is added explicitly.
func (run *restoreRun) assignSlots(ctx context.Context, expected []backuputil.SlotSet) ([]string, error) {
	ids := make([]string, len(run.primaries))
	for i, t := range run.primaries {
		owned, err := run.x.OwnedSlots(ctx, t)
		if err != nil {
			return nil, err
		}
		if !owned.SubsetOf(expected[i]) {
			return nil, fmt.Errorf("shard %d (%s) claimed slots outside its backed-up range after loading; "+
				"the archive holds keys that do not belong to this shard", i, t.Pod)
		}
		if err := run.x.AddSlots(ctx, t, expected[i].Minus(owned)); err != nil {
			return nil, fmt.Errorf("shard %d: %w", i, err)
		}
		if err := run.x.SetConfigEpoch(ctx, t, i+1); err != nil {
			return nil, fmt.Errorf("shard %d: %w", i, err)
		}
		if ids[i], err = run.x.NodeID(ctx, t); err != nil {
			return nil, err
		}
		run.log.Info("Slot ownership rebuilt", "pod", t.Pod, "slots", expected[i].Count(), "autoClaimed", owned.Count(), "nodeId", ids[i])
	}
	return ids, nil
}

func (run *restoreRun) meshLeaders(ctx context.Context) ([]backuputil.ClusterAddress, error) {
	addrs := make([]backuputil.ClusterAddress, len(run.primaries))
	for i, t := range run.primaries {
		ip, err := run.r.podIP(ctx, run.ns, t.Pod)
		if err != nil {
			return nil, err
		}
		if addrs[i], err = run.x.AnnouncedAddress(ctx, t, ip); err != nil {
			return nil, err
		}
	}
	for _, addr := range addrs[1:] {
		if err := run.x.Meet(ctx, run.primaries[0], addr); err != nil {
			return nil, err
		}
	}
	if err := run.x.WaitClusterOK(ctx, run.primaries[0], len(addrs), clusterFormTimeout); err != nil {
		return nil, err
	}
	run.log.Info("Leaders meshed", "nodes", len(addrs))
	return addrs, nil
}

// attachFollowers brings the followers back empty and attaches follower j to
// leader j % n, the operator's own mapping.
func (run *restoreRun) attachFollowers(ctx context.Context, ids []string, addrs []backuputil.ClusterAddress) error {
	name := run.followerSts()
	if name == "" {
		return nil
	}
	if err := run.r.scale(ctx, run.ns, name, run.original[name]); err != nil {
		return err
	}
	if err := run.r.waitAllReady(ctx, run.x, run.secondaries); err != nil {
		return err
	}
	for _, t := range run.secondaries {
		layout, err := run.x.DiscoverLayout(ctx, t)
		if err != nil {
			return fmt.Errorf("%s: %w", t.Pod, err)
		}
		if err := run.x.DissolveClusterNode(ctx, t, layout); err != nil {
			return err
		}
	}
	if err := run.r.restartPods(ctx, run.x, run.secondaries); err != nil {
		return err
	}
	for _, t := range run.secondaries {
		l := int(t.Ordinal) % len(ids)
		if err := run.attachFollower(ctx, t, ids[l], addrs[l]); err != nil {
			return err
		}
		run.log.Info("Follower attached", "pod", t.Pod, "leader", run.primaries[l].Pod)
	}
	return run.x.WaitClusterOK(ctx, run.primaries[0], len(ids)+len(run.secondaries), clusterFormTimeout)
}

func (run *restoreRun) attachFollower(ctx context.Context, t backuputil.Target, leaderID string, leader backuputil.ClusterAddress) error {
	if err := run.x.Meet(ctx, t, leader); err != nil {
		return err
	}
	if err := run.x.WaitKnownMaster(ctx, t, leaderID, clusterFormTimeout); err != nil {
		return err
	}
	if err := run.x.Replicate(ctx, t, leaderID); err != nil {
		return err
	}
	return run.x.WaitReplicaSynced(ctx, t, leader.IP, leader.Port, replicaSyncTimeout)
}

// labelCluster sets the role labels the suspended cluster controller maintains.
func (run *restoreRun) labelCluster(ctx context.Context) error {
	n := len(run.primaries)
	for i, t := range run.primaries {
		var mine []backuputil.Target
		for _, f := range run.secondaries {
			if int(f.Ordinal)%n == i {
				mine = append(mine, f)
			}
		}
		if err := run.r.setRoleLabels(ctx, run.ns, t, mine); err != nil {
			return err
		}
	}
	return nil
}
