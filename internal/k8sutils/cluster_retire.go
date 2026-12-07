package k8sutils

import (
	"context"
	"errors"
	"fmt"
	"slices"

	rcvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/rediscluster/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/monitoring"
	redisservice "github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	rediscli "github.com/redis/go-redis/v9"
	"k8s.io/client-go/kubernetes"
)

type clusterRetirement struct {
	*clusterNodePodNamer
	retainedLeaders, requiredFollowers []string
	clients                            map[string]*rediscli.Client
	failover                           func(context.Context, *rediscli.Client) error
}

func newClusterRetirement(client kubernetes.Interface, cr *rcvb2.RedisCluster, leaders, followers int32) *clusterRetirement {
	n := newClusterNodePodNamer(client, cr)
	n.leaders = ordinalPodNames(cr.Name+"-leader", leaders)
	n.followers = ordinalPodNames(cr.Name+"-follower", followers)
	n.names = slices.Concat(n.leaders, n.followers)
	return &clusterRetirement{
		clusterNodePodNamer: n,
		retainedLeaders:     n.leaders[:min(leaders, cr.Spec.GetReplicaCounts("leader"))],
		clients:             make(map[string]*rediscli.Client),
		failover:            redisservice.ClusterFailover,
	}
}

func (r *clusterRetirement) close() {
	for _, client := range r.clients {
		_ = client.Close()
	}
}

type retirementPod struct {
	name   string
	client *rediscli.Client
	nodes  []redisservice.ClusterNode
	self   redisservice.ClusterNode
}

func (p retirementPod) isolated() bool {
	return len(p.nodes) == 1 && p.self.IsMaster() && !p.self.HasSlots()
}

type retirementView map[string]*retirementPod

func (r *clusterRetirement) read(ctx context.Context) (retirementView, error) {
	view := make(retirementView)
	for _, name := range r.names {
		pod, err := r.pod(ctx, name)
		if err != nil {
			return nil, err
		}
		if !IsRedisPodProbeable(pod) {
			continue
		}
		client := r.clients[name]
		if client == nil {
			client = r.dial(ctx, pod.Status.PodIP)
			r.clients[name] = client
		}
		p, err := readRetirementPod(ctx, name, client)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", name, err)
		}
		view[name] = p
	}
	return view, nil
}

func readRetirementPod(ctx context.Context, name string, client *rediscli.Client) (*retirementPod, error) {
	nodes, err := redisservice.ReadClusterNodes(ctx, client)
	if err != nil {
		return nil, err
	}
	self, err := redisservice.SelfClusterNode(nodes)
	if err != nil {
		return nil, err
	}
	return &retirementPod{name, client, nodes, self}, nil
}

func (r *clusterRetirement) neverFormed(view retirementView) bool {
	if len(r.retainedLeaders) == 0 {
		return false
	}
	for _, name := range r.retainedLeaders {
		p := view[name]
		if p == nil || !p.isolated() {
			return false
		}
	}
	for _, p := range view {
		if !p.isolated() {
			return false
		}
	}
	return true
}

func (r *clusterRetirement) retiringIDs(ctx context.Context, view retirementView, name string) (map[string]bool, error) {
	live := make(map[string]string, len(view))
	for _, p := range view {
		live[p.self.ID] = p.name
	}
	ids := make(map[string]bool)
	if p := view[name]; p != nil && !p.isolated() {
		ids[p.self.ID] = true
	}
	for _, peer := range view {
		if peer.name == name {
			continue
		}
		for _, node := range peer.nodes {
			owner, err := r.nodeOwner(ctx, live, node, name, view[name] == nil)
			if err != nil {
				return nil, fmt.Errorf("reading peer %s: %w", peer.name, err)
			}
			if owner == name {
				if node.HasSlots() {
					return nil, fmt.Errorf("retiring node %s still owns slots on %s", node.ID, peer.name)
				}
				ids[node.ID] = true
			}
		}
	}
	return ids, nil
}

func (r *clusterRetirement) nodeOwner(ctx context.Context, live map[string]string, node redisservice.ClusterNode, retiring string, unavailable bool) (string, error) {
	if owner := live[node.ID]; owner != "" {
		return owner, nil
	}
	owner, _, err := r.matchPod(ctx, []string{node.ID, node.Address})
	if err != nil {
		return "", err
	}
	if owner == retiring || (unavailable && node.IsHealthy()) {
		return owner, nil
	}
	return "", fmt.Errorf("cannot verify cluster node %s (%s) on a reachable peer", node.ID, node.Address)
}

func (r *clusterRetirement) checkRetainedPods(view retirementView) error {
	for _, leader := range r.retainedLeaders {
		if view[leader] == nil || view[leader].isolated() {
			return fmt.Errorf("retained leader %s is unavailable or isolated", leader)
		}
	}
	if len(r.retainedLeaders) == 0 {
		return errors.New("no retained leader available")
	}
	for _, follower := range r.requiredFollowers {
		if view[follower] == nil {
			return fmt.Errorf("retained follower %s is unavailable", follower)
		}
	}
	return nil
}

func (r *clusterRetirement) verifyPeers(ctx context.Context, view retirementView, name string, ids map[string]bool) error {
	if err := r.checkRetainedPods(view); err != nil {
		return err
	}
	for _, peer := range r.names {
		p := view[peer]
		if p == nil || p.name == name || (p.isolated() && !slices.Contains(r.requiredFollowers, p.name)) {
			continue
		}
		if err := redisservice.CheckClusterState(ctx, p.client); err != nil {
			return fmt.Errorf("%s: %w", p.name, err)
		}
		if err := redisservice.VerifyRetainedClusterCoverage(p.nodes, ids); err != nil {
			return fmt.Errorf("%s: %w", p.name, err)
		}
	}
	return nil
}

func requireCleanPod(ctx context.Context, p *retirementPod) error {
	clean, err := redisservice.IsCleanIsolatedClusterNode(ctx, p.client)
	if err != nil {
		return err
	}
	if !clean {
		return fmt.Errorf("%s is not an isolated slotless master with zero keys", p.name)
	}
	return nil
}

func (r *clusterRetirement) forget(ctx context.Context, view retirementView, name string, ids map[string]bool) error {
	for _, peer := range r.names {
		p := view[peer]
		if p == nil || p.name == name {
			continue
		}
		for id := range ids {
			if err := redisservice.ClusterForget(ctx, p.client, id); err != nil {
				return fmt.Errorf("forgetting %s on %s: %w", id, peer, err)
			}
		}
	}
	return nil
}

func (r *clusterRetirement) detach(ctx context.Context, view retirementView, name string) error {
	p := view[name]
	if r.neverFormed(view) {
		if p == nil {
			return nil
		}
		return requireCleanPod(ctx, p)
	}
	ids, err := r.retiringIDs(ctx, view, name)
	if err != nil {
		return err
	}
	if err := r.verifyPeers(ctx, view, name, ids); err != nil {
		return err
	}
	if p == nil {
		if len(ids) > 0 {
			return fmt.Errorf("unavailable pod %s is still a cluster member", name)
		}
		return nil
	}
	return r.detachMember(ctx, view, p, ids)
}

func (r *clusterRetirement) detachMember(ctx context.Context, view retirementView, p *retirementPod, ids map[string]bool) error {
	if err := p.safeToDetach(ctx); err != nil {
		return err
	}
	if p.self.IsReplica() {
		monitoring.RedisClusterRemoveFollowerAttempt.WithLabelValues(r.cr.Namespace, r.cr.Name).Inc()
	}
	if err := r.forget(ctx, view, p.name, ids); err != nil {
		return err
	}
	var err error
	if p.isolated() {
		err = redisservice.FlushCleanIsolatedClusterNode(ctx, p.client)
	} else {
		err = redisservice.ResetAndFlushRetiredNode(ctx, p.client, p.self.IsReplica())
	}
	if err != nil {
		return err
	}
	return r.verifyDetached(ctx, p.name, ids)
}

func (p retirementPod) safeToDetach(ctx context.Context) error {
	switch {
	case p.isolated():
		return requireCleanPod(ctx, &p)
	case p.self.HasSlots():
		return fmt.Errorf("%s still has slots", p.name)
	case p.self.IsReplica():
		return nil
	case !p.self.IsMaster():
		return fmt.Errorf("unknown role on %s", p.name)
	}
	keys, err := redisservice.ClusterKeyCount(ctx, p.client)
	if err != nil {
		return err
	}
	if keys != 0 {
		return fmt.Errorf("%s still has %d keys", p.name, keys)
	}
	return nil
}

func (r *clusterRetirement) verifyDetached(ctx context.Context, name string, ids map[string]bool) error {
	view, err := r.read(ctx)
	if err != nil {
		return err
	}
	for _, peer := range view {
		if peer.name == name {
			continue
		}
		for _, node := range peer.nodes {
			if ids[node.ID] {
				return fmt.Errorf("%s still remembers retired node %s", peer.name, node.ID)
			}
		}
	}
	return r.verifyPeers(ctx, view, name, nil)
}

// DetachAndResetRetiringFollowers retires high ordinals before changing the follower StatefulSet.
func DetachAndResetRetiringFollowers(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, currentFollowers, desiredFollowers int32) (bool, error) {
	if desiredFollowers < 0 {
		return false, fmt.Errorf("invalid desired follower count %d", desiredFollowers)
	}
	if desiredFollowers >= currentFollowers {
		return false, nil
	}
	leaders, err := statefulSetReplicas(ctx, client, cr.Namespace, cr.Name+"-leader")
	if err != nil {
		return false, err
	}
	r := newClusterRetirement(client, cr, leaders, currentFollowers)
	defer r.close()
	return r.retireFollowers(ctx, desiredFollowers)
}

func (r *clusterRetirement) retireFollowers(ctx context.Context, desired int32) (bool, error) {
	r.requiredFollowers = r.followers[:desired]
	for i := len(r.followers) - 1; i >= int(desired); i-- {
		view, err := r.read(ctx)
		if err != nil {
			return false, err
		}
		name := r.followers[i]
		p := view[name]
		if p != nil && p.self.IsMaster() && p.self.HasSlots() {
			return r.restoreRetainedMaster(ctx, view, p)
		}
		if err := r.detach(ctx, view, name); err != nil {
			return false, fmt.Errorf("retiring follower %s: %w", name, err)
		}
	}
	return false, nil
}

func (r *clusterRetirement) restoreRetainedMaster(ctx context.Context, view retirementView, retiring *retirementPod) (bool, error) {
	for _, name := range slices.Concat(r.retainedLeaders, r.requiredFollowers) {
		p := view[name]
		if p == nil || !healthyReplicaOf(p.self, retiring.self.ID) {
			continue
		}
		for _, node := range retiring.nodes {
			if node.ID == p.self.ID && healthyReplicaOf(node, retiring.self.ID) {
				return true, r.failover(ctx, p.client)
			}
		}
	}
	return false, fmt.Errorf("promoted follower %s owns slots and has no healthy retained replica", retiring.name)
}

func healthyReplicaOf(node redisservice.ClusterNode, master string) bool {
	return node.IsHealthy() && node.IsReplica() && node.MasterID == master
}
