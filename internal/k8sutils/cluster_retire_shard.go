package k8sutils

import (
	"context"
	"fmt"
	"slices"

	rcvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/rediscluster/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/monitoring"
	redisservice "github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	"k8s.io/client-go/kubernetes"
)

// RetireLeaderShards drains retiring shards before changing the leader StatefulSet.
func RetireLeaderShards(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, leaderCount, desiredLeaders int32) (bool, error) {
	if desiredLeaders < 1 {
		return false, fmt.Errorf("cannot retire all leaders")
	}
	followers, err := statefulSetReplicas(ctx, client, cr.Namespace, cr.Name+"-follower")
	if err != nil {
		return false, err
	}
	r := newClusterRetirement(client, cr, leaderCount, followers)
	defer r.close()
	return r.retireLeaders(ctx, desiredLeaders)
}

func (r *clusterRetirement) retireLeaders(ctx context.Context, desired int32) (bool, error) {
	var view retirementView
	var err error
	removed := false
	for i := len(r.leaders) - 1; i >= int(desired); i-- {
		view, err = r.read(ctx)
		if err != nil {
			return false, err
		}
		name := r.leaders[i]
		p := view[name]
		if p == nil || p.isolated() {
			if err := r.detach(ctx, view, name); err != nil {
				return false, err
			}
			continue
		}
		requeue, err := r.retireShard(ctx, view, p, r.leaders[i%int(desired)])
		if err != nil {
			return false, fmt.Errorf("retiring shard %s: %w", name, err)
		}
		if requeue {
			return true, nil
		}
		removed = true
	}
	if !removed {
		return r.rejoinDetachedFollowers(ctx, view)
	}
	if desired > 1 {
		return true, r.rebalance(ctx)
	}
	return true, nil
}

func (r *clusterRetirement) rejoinDetachedFollowers(ctx context.Context, view retirementView) (bool, error) {
	followers := r.followers[:min(len(r.followers), int(r.cr.Spec.GetReplicaCounts("follower")))]
	if len(followers) == len(r.followers) || r.neverFormed(view) {
		return false, nil
	}
	for _, name := range followers {
		if p := view[name]; p != nil && p.isolated() {
			if err := r.joinFollowers(ctx, r.retainedLeaders, followers); err != nil {
				return false, err
			}
			return true, nil
		}
	}
	return false, nil
}

func (r *clusterRetirement) rebalance(ctx context.Context) error {
	if err := RebalanceRedisCluster(ctx, r.client, r.cr); err != nil {
		return err
	}
	monitoring.RedisClusterRebalanceTotal.WithLabelValues(r.cr.Namespace, r.cr.Name).Inc()
	return nil
}

func (r *clusterRetirement) retireShard(ctx context.Context, view retirementView, shard *retirementPod, targetName string) (bool, error) {
	target := view[targetName]
	if target == nil || !target.self.IsHealthy() {
		return false, fmt.Errorf("transfer target %s is unavailable or unhealthy", targetName)
	}
	if target.self.IsReplica() {
		return true, r.failover(ctx, target.client)
	}
	if !target.self.IsMaster() {
		return false, fmt.Errorf("transfer target %s is not a master", targetName)
	}
	if shard.self.IsReplica() {
		if !r.replicatesRetainedLeader(view, shard.self.MasterID) {
			return true, r.failover(ctx, shard.client)
		}
		return false, r.detach(ctx, view, shard.name)
	}
	if !shard.self.IsMaster() {
		return false, fmt.Errorf("unknown role on %s", shard.name)
	}
	return r.retireMaster(ctx, view, shard, target)
}

func (r *clusterRetirement) retireMaster(ctx context.Context, view retirementView, shard, target *retirementPod) (bool, error) {
	for _, name := range r.retainedLeaders {
		p := view[name]
		if p != nil && healthyReplicaOf(p.self, shard.self.ID) {
			return true, r.failover(ctx, p.client)
		}
	}
	return false, r.drainMaster(ctx, shard, target)
}

func (r *clusterRetirement) replicatesRetainedLeader(view retirementView, id string) bool {
	for _, name := range r.retainedLeaders {
		p := view[name]
		if p != nil && p.self.IsMaster() && p.self.ID == id {
			return true
		}
	}
	return false
}

func (r *clusterRetirement) drainMaster(ctx context.Context, shard, target *retirementPod) error {
	stable, err := ClusterStableNoOpenSlots(ctx, r.client, r.cr)
	if err != nil {
		return err
	}
	if !stable {
		return fmt.Errorf("cluster is not stable before draining %s", shard.name)
	}
	for _, node := range shard.nodes {
		if node.IsReplica() && node.MasterID == shard.self.ID {
			if err := r.detachShardReplica(ctx, shard, node); err != nil {
				return err
			}
		}
	}
	if shard.self.HasSlots() {
		if err := ReshardRedisCluster(ctx, r.client, r.cr, target.name, shard.self, target.self); err != nil {
			return err
		}
		monitoring.RedisClusterReshardTotal.WithLabelValues(r.cr.Namespace, r.cr.Name).Inc()
	}
	return r.detachDrainedShard(ctx, shard)
}

func (r *clusterRetirement) detachDrainedShard(ctx context.Context, shard *retirementPod) error {
	view, err := r.read(ctx)
	if err != nil {
		return err
	}
	p := view[shard.name]
	if p == nil || p.self.ID != shard.self.ID || p.self.HasSlots() {
		return fmt.Errorf("shard %s changed identity or still owns slots after draining", shard.name)
	}
	keys, err := redisservice.ClusterKeyCount(ctx, p.client)
	if err != nil {
		return err
	}
	if keys != 0 {
		return fmt.Errorf("shard %s still has %d keys after draining", p.name, keys)
	}
	return r.detach(ctx, view, p.name)
}

func (r *clusterRetirement) detachShardReplica(ctx context.Context, shard *retirementPod, node redisservice.ClusterNode) error {
	name, _, err := r.resolvePod(ctx, []string{node.ID, node.Address})
	if err != nil {
		return err
	}
	view, err := r.read(ctx)
	if err != nil {
		return err
	}
	if slices.Contains(r.retainedLeaders, name) {
		return fmt.Errorf("retained leader %s still replicates %s", name, shard.name)
	}
	replica := view[name]
	if replica == nil || replica.self.ID != node.ID || !replica.self.IsReplica() || replica.self.MasterID != shard.self.ID {
		return fmt.Errorf("cannot confirm %s is an attached replica of %s", name, shard.name)
	}
	return r.detach(ctx, view, name)
}
