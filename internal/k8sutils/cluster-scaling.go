package k8sutils

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	rcvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/rediscluster/v1beta2"
	redisservice "github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	redis "github.com/redis/go-redis/v9"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// ClusterHasEmptyMasters returns true if the cluster contains at least one master
// with no slot ranges assigned.
// This is useful to decide if `redis-cli --cluster rebalance --cluster-use-empty-masters`
// should be attempted.
func ClusterHasEmptyMasters(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) (bool, error) {
	seedPod := fmt.Sprintf("%s-leader-0", cr.Name)
	redisClient := configureRedisClient(ctx, client, cr, seedPod)
	defer redisClient.Close()

	nodes, err := redisservice.ClusterNodes(ctx, redisClient)
	if err != nil {
		return false, err
	}

	return clusterHasEmptyMasters(nodes), nil
}

func clusterHasEmptyMasters(nodes []clusterNodesResponse) bool {
	for _, fields := range nodes {
		// CLUSTER NODES format:
		// 0:id 1:addr 2:flags 3:master 4:ping 5:pong 6:epoch 7:link [8+:slots...]
		if len(fields) < 8 {
			// malformed line; ignore rather than failing hard
			continue
		}

		flags := fields[2]
		linkState := fields[7]

		if !hasFlag(flags, "master") {
			continue
		}

		// Ignore masters that are clearly not healthy participants
		if hasAnyFlag(flags, "fail", "handshake", "noaddr") || linkState != "connected" {
			continue
		}

		// Slots are everything after index 7.
		// If none exist, this master is "empty".
		if len(fields) == 8 {
			return true
		}

		hasSlotToken := false
		for _, tok := range fields[8:] {
			if looksLikeSlotToken(tok) {
				hasSlotToken = true
				break
			}
		}
		if !hasSlotToken {
			return true
		}
	}

	return false
}

func hasAnyFlag(flags string, wanted ...string) bool {
	for _, w := range wanted {
		if hasFlag(flags, w) {
			return true
		}
	}
	return false
}

func hasFlag(flags string, flag string) bool {
	// flags are comma-separated: "master", "myself,master", "slave", ...
	for _, f := range strings.Split(flags, ",") {
		if f == flag {
			return true
		}
	}
	return false
}

func looksLikeSlotToken(tok string) bool {
	// Very permissive on purpose.
	// We only need to distinguish "some slot-related token exists" from "none".
	if tok == "" {
		return false
	}
	// migration markers are also slot-related
	if strings.Contains(tok, "->-") || strings.Contains(tok, "-<-") {
		return true
	}
	// common cases: "0-5460" or "5461"
	if tok[0] >= '0' && tok[0] <= '9' {
		return true
	}
	// bracketed forms: "[0-5460]" or "[5461->-...]"
	if strings.HasPrefix(tok, "[") && len(tok) > 1 && tok[1] >= '0' && tok[1] <= '9' {
		return true
	}
	return false
}

// ClusterStableNoOpenSlots returns true if the cluster appears safe for
// disruptive operations like rebalance/reshard:
//   - cluster_state == ok
//   - no migrating/importing slot markers in CLUSTER NODES ("->-" / "-<-")
//   - no nodes in handshake/fail/noaddr
//   - (optional) cluster_slot_migration_active_tasks == 0 if present in CLUSTER INFO
func ClusterStableNoOpenSlots(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) (bool, error) {
	seedPod := fmt.Sprintf("%s-leader-0", cr.Name)
	redisClient := configureRedisClient(ctx, client, cr, seedPod)
	defer redisClient.Close()

	info, err := redisClient.ClusterInfo(ctx).Result()
	if err != nil {
		return false, err
	}

	nodes, err := redisservice.ClusterNodes(ctx, redisClient)
	if err != nil {
		return false, err
	}

	return clusterStableNoOpenSlots(info, nodes), nil
}

func clusterStableNoOpenSlots(clusterInfo string, nodes []clusterNodesResponse) bool {
	kv := redisservice.ParseClusterInfo(clusterInfo)
	if kv["cluster_state"] != "ok" {
		return false
	}

	if v, ok := kv["cluster_slot_migration_active_tasks"]; ok {
		n, convErr := strconv.Atoi(strings.TrimSpace(v))
		if convErr == nil && n > 0 {
			return false
		}
	}

	parsed, err := redisservice.ParseClusterNodes(nodes)
	if err != nil {
		return false
	}
	for _, node := range parsed {
		if !node.IsHealthy() || node.HasOpenSlots() {
			return false
		}
	}
	return true
}

func waitForClusterNoOpenSlots(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, timeout time.Duration) error {
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		return ClusterStableNoOpenSlots(ctx, client, cr)
	})
	if err != nil {
		return fmt.Errorf("waiting for a stable cluster without open slots: %w", err)
	}
	return nil
}

// ReshardRedisCluster moves all owned slots from the retiring master to its retained target.
func ReshardRedisCluster(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, target string, source, destination redisservice.ClusterNode) error {
	count, err := source.OwnedSlotCount()
	if err != nil {
		return err
	}
	pod := RedisDetails{PodName: target, Namespace: cr.Namespace}
	args := []string{
		"redis-cli", "--cluster", "reshard", getEndpoint(ctx, client, cr, pod),
		"--cluster-from", source.ID, "--cluster-to", destination.ID, "--cluster-slots", strconv.Itoa(count), "--cluster-yes",
	}
	if err := runClusterCLI(ctx, client, cr, target, args); err != nil {
		return err
	}
	return waitForClusterNoOpenSlots(ctx, client, cr, 2*time.Minute)
}

func getRedisClusterSlots(ctx context.Context, redisClient *redis.Client, nodeID string) string {
	totalSlots := 0

	redisSlots, err := redisClient.ClusterSlots(ctx).Result()
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to get cluster slots")
		return ""
	}
	for _, slot := range redisSlots {
		for _, node := range slot.Nodes {
			if node.ID == nodeID {
				// Each slot range is a continuous block managed by the node
				totalSlots += slot.End - slot.Start + 1
				break
			}
		}
	}

	return strconv.Itoa(totalSlots)
}

// getRedisNodeID would return nodeID of a redis node by passing pod
func getRedisNodeID(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, pod RedisDetails) string {
	redisClient := configureRedisClient(ctx, client, cr, pod.PodName)
	defer redisClient.Close()

	pong, err := redisClient.Ping(ctx).Result()
	if err != nil || pong != "PONG" {
		log.FromContext(ctx).Error(err, "Failed to ping Redis server")
		return ""
	}

	cmd := redis.NewStringCmd(ctx, "cluster", "myid")
	err = redisClient.Process(ctx, cmd)
	if err != nil {
		log.FromContext(ctx).Error(err, "Redis command failed with this error")
		return ""
	}

	output, err := cmd.Result()
	if err != nil {
		log.FromContext(ctx).Error(err, "Redis command failed with this error")
		return ""
	}
	log.FromContext(ctx).V(1).Info("Redis node ID ", "is", output)
	return output
}

// FixRedisCluster runs `redis-cli --cluster fix` to resolve any open/stuck slots
// (e.g., slots left in migrating/importing state from a previous interrupted rebalance).
// This must be called before add-node or rebalance when the cluster may have open slots.
func FixRedisCluster(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) error {
	pod := RedisDetails{
		PodName:   cr.Name + "-leader-0",
		Namespace: cr.Namespace,
	}
	cmd := []string{"redis-cli", "--cluster", "fix"}
	cmd = append(cmd, getEndpoint(ctx, client, cr, pod))
	authArgs, err := getRedisClusterAuthArgs(ctx, client, cr, cr.Name+"-leader-0")
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to get password authentication arguments")
		return err
	}
	cmd = append(cmd, authArgs...)
	cmd = append(cmd, "--cluster-yes")
	cmd = append(cmd, getRedisTLSArgs(cr.Spec.TLS, cr.Name+"-leader-0")...)

	_, err = executeCommand1(ctx, client, cr, cmd, cr.Name+"-leader-0")
	return err
}

// Rebalance the Redis CLuster using the Empty Master Nodes
func RebalanceRedisClusterEmptyMasters(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) {
	if err := waitForClusterNoOpenSlots(ctx, client, cr, 2*time.Minute); err != nil {
		log.FromContext(ctx).Info("Skipping rebalance: cluster not ready", "reason", err.Error())
		return
	}

	// cmd = redis-cli --cluster rebalance <redis>:<port> --cluster-use-empty-masters
	var cmd []string
	pod := RedisDetails{
		PodName:   cr.Name + "-leader-1",
		Namespace: cr.Namespace,
	}
	cmd = []string{"redis-cli", "--cluster", "rebalance"}
	cmd = append(cmd, getEndpoint(ctx, client, cr, pod))
	cmd = append(cmd, "--cluster-use-empty-masters")
	authArgs, err := getRedisClusterAuthArgs(ctx, client, cr, cr.Name+"-leader-0")
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to get password authentication arguments")
	}
	cmd = append(cmd, authArgs...)

	cmd = append(cmd, getRedisTLSArgs(cr.Spec.TLS, cr.Name+"-leader-0")...)

	executeCommand(ctx, client, cr, cmd, cr.Name+"-leader-1")
}

func CheckIfEmptyMasters(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) error {
	totalRedisLeaderNodes, err := CheckRedisNodeCount(ctx, client, cr, "leader")
	if err != nil {
		return err
	}
	redisClient := configureRedisClient(ctx, client, cr, cr.Name+"-leader-0")
	defer redisClient.Close()

	for i := 0; i < int(totalRedisLeaderNodes); i++ {
		pod := RedisDetails{
			PodName:   cr.Name + "-leader-" + strconv.Itoa(i),
			Namespace: cr.Namespace,
		}
		podNodeID := getRedisNodeID(ctx, client, cr, pod)
		podSlots := getRedisClusterSlots(ctx, redisClient, podNodeID)

		if podSlots == "0" || podSlots == "" {
			log.FromContext(ctx).V(1).Info("Found Empty Redis Leader Node", "pod", pod)
			RebalanceRedisClusterEmptyMasters(ctx, client, cr)
			break
		}
	}
	return nil
}

// RebalanceRedisCluster redistributes slots among the remaining masters.
func RebalanceRedisCluster(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) error {
	pod := RedisDetails{PodName: cr.Name + "-leader-0", Namespace: cr.Namespace}
	return runClusterCLI(ctx, client, cr, pod.PodName, []string{"redis-cli", "--cluster", "rebalance", getEndpoint(ctx, client, cr, pod)})
}

func runClusterCLI(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, pod string, cmd []string) error {
	auth, err := getRedisClusterAuthArgs(ctx, client, cr, pod)
	if err != nil {
		return err
	}
	cmd = append(cmd, auth...)
	cmd = append(cmd, getRedisTLSArgs(cr.Spec.TLS, pod)...)
	return clusterCLIResult(executeCommand1(ctx, client, cr, cmd, pod))
}

func clusterCLIResult(output string, err error) error {
	for line := range strings.SplitSeq(output, "\n") {
		if strings.Contains(line, "[ERR]") {
			if err != nil {
				return fmt.Errorf("%s: %w", line, err)
			}
			return fmt.Errorf("redis-cli: %s", line)
		}
	}
	return err
}

func waitForNodePresence(ctx context.Context, pods *clusterNodePodNamer, name string, timeout time.Duration) error {
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		nodes, err := pods.nodes(ctx, pods.leaders[0])
		if err != nil {
			return false, err
		}
		return pods.isPodInClusterNodes(ctx, nodes, name)
	})
	if err != nil {
		return fmt.Errorf("waiting for %s to join Redis cluster: %w", name, err)
	}
	return nil
}

func (n *clusterNodePodNamer) isPodInClusterNodes(ctx context.Context, nodes []clusterNodesResponse, name string) (bool, error) {
	client, err := n.connect(ctx, name)
	if err != nil {
		return false, err
	}
	defer client.Close()
	id, err := client.ClusterMyID(ctx).Result()
	if err != nil {
		return false, fmt.Errorf("reading CLUSTER MYID on %s: %w", name, err)
	}
	for _, node := range nodes {
		if node[0] == id {
			return true, nil
		}
	}
	for _, node := range nodes {
		peer, _, err := n.resolvePod(ctx, node)
		if err != nil {
			return false, err
		}
		if peer == name {
			return true, nil
		}
	}
	return false, nil
}

// AddRedisNodeToCluster adds the first desired leader missing from the seed's view.
func AddRedisNodeToCluster(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) error {
	pods := newClusterNodePodNamer(client, cr)
	seed := RedisDetails{PodName: cr.Name + "-leader-0", Namespace: cr.Namespace}
	nodes, err := pods.nodes(ctx, seed.PodName)
	if err != nil {
		return err
	}
	for _, name := range pods.leaders {
		present, err := pods.isPodInClusterNodes(ctx, nodes, name)
		if err != nil {
			return err
		}
		if present {
			continue
		}
		target := RedisDetails{PodName: name, Namespace: cr.Namespace}
		cmd := []string{"redis-cli", "--cluster", "add-node", getEndpoint(ctx, client, cr, target), getEndpoint(ctx, client, cr, seed)}
		if err := runClusterCLI(ctx, client, cr, seed.PodName, cmd); err != nil {
			return fmt.Errorf("adding %s: %w", name, err)
		}
		return waitForNodePresence(ctx, pods, name, 90*time.Second)
	}
	return nil
}

// getAttachedFollowerNodeIDs would return a slice of redis followers attached to a redis leader
func getAttachedFollowerNodeIDs(ctx context.Context, redisClient *redis.Client, masterNodeID string) []string {
	// 3acb029fead40752f432c84f9bed2e639119a573 192.168.84.239:6379@16379,redis-cluster-v1beta2-follower-5 slave e3299968586dd457a8dba04fc6c747cecd38510f 0 1713595736542 6 connected
	slaveNodes, err := redisClient.ClusterSlaves(ctx, masterNodeID).Result()
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to get attached follower node IDs", "masterNodeID", masterNodeID)
		return nil
	}
	slaveIDs := make([]string, 0, len(slaveNodes))
	for _, slave := range slaveNodes {
		stringSlice := strings.Split(slave, " ")
		slaveIDs = append(slaveIDs, stringSlice[0])
	}
	log.FromContext(ctx).V(1).Info("Slaves Nodes attached to", "node", masterNodeID, "are", slaveIDs)
	return slaveIDs
}

func verifyLeaderPodInfo(ctx context.Context, redisClient *redis.Client, podName string) bool {
	info, err := redisClient.Info(ctx, "replication").Result()
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to Get the role Info of the", "redis pod", podName)
		return false
	}

	lines := strings.Split(info, "\r\n")
	var role string
	for _, line := range lines {
		if strings.HasPrefix(line, "role:") {
			role = strings.TrimPrefix(line, "role:")
			return role == "master"
		}
	}
	return false
}
