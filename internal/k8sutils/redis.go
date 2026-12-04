package k8sutils

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redis/v1beta2"
	rcvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/rediscluster/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	common "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/envs"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/features"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/util"
	retry "github.com/avast/retry-go"
	redis "github.com/redis/go-redis/v9"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// RedisDetails will hold the information for Redis Pod
type RedisDetails struct {
	PodName   string
	Namespace string
}

func (rd *RedisDetails) FQDN() string {
	return fmt.Sprintf("%s.%s.%s.svc.%s", rd.PodName, common.GetHeadlessServiceNameFromPodName(rd.PodName), rd.Namespace, envs.GetServiceDNSDomain())
}

func (rd *RedisDetails) String() string {
	return fmt.Sprintf("%s.%s", rd.PodName, rd.Namespace)
}

// getRedisServerIP will return the IP of redis service
func getRedisServerIP(ctx context.Context, client kubernetes.Interface, redisInfo RedisDetails) string {
	log.FromContext(ctx).V(1).Info("Fetching Redis pod", "namespace", redisInfo.Namespace, "podName", redisInfo.PodName)

	redisPod, err := client.CoreV1().Pods(redisInfo.Namespace).Get(context.TODO(), redisInfo.PodName, metav1.GetOptions{})
	if err != nil {
		log.FromContext(ctx).Error(err, "Error in getting Redis pod IP", "namespace", redisInfo.Namespace, "podName", redisInfo.PodName)
		return ""
	}

	redisIP := redisPod.Status.PodIP
	log.FromContext(ctx).V(1).Info("Fetched Redis pod IP", "ip", redisIP)

	// Check if IP is empty
	if redisIP == "" {
		log.FromContext(ctx).V(1).Info("Redis pod IP is empty", "namespace", redisInfo.Namespace, "podName", redisInfo.PodName)
		return ""
	}

	// If we're NOT IPv4, assume we're IPv6..
	if net.ParseIP(redisIP).To4() == nil {
		log.FromContext(ctx).V(1).Info("Redis is using IPv6", "ip", redisIP)
	}

	log.FromContext(ctx).V(1).Info("Successfully got the IP for Redis", "ip", redisIP)
	return redisIP
}

func getRedisServerAddress(ctx context.Context, client kubernetes.Interface, rd RedisDetails, port int) string {
	return formatRedisAddress(getRedisServerIP(ctx, client, rd), port)
}

func getEndpoint(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, rd RedisDetails) string {
	var (
		host string
		port int
	)
	port = *cr.Spec.Port
	if cr.Spec.ClusterVersion != nil && util.IsRedisVersionAtLeastV7(*cr.Spec.ClusterVersion) {
		host = rd.FQDN()
	} else {
		host = getRedisServerIP(ctx, client, rd)
		if host == "" {
			return ""
		}
	}
	if cr.Spec.KubernetesConfig.GetServiceType() == "NodePort" {
		svc, err := getService(ctx, client, cr.Namespace, rd.PodName)
		if err != nil {
			log.FromContext(ctx).Error(err, "Failed to get service for redis pod", "Pod", rd.PodName)
			return ""
		}
		if svc.Spec.Type != corev1.ServiceTypeNodePort {
			log.FromContext(ctx).Error(errors.New("service type mismatch"), "Expected NodePort service type", "Pod", rd.PodName, "ActualType", svc.Spec.Type)
			return ""
		}
		svcPort, ok := lo.Find(svc.Spec.Ports, func(item corev1.ServicePort) bool {
			return item.Name == redisClientPortName
		})
		if ok {
			port = int(svcPort.NodePort)
		}
		pod, err := client.CoreV1().Pods(rd.Namespace).Get(ctx, rd.PodName, metav1.GetOptions{})
		if err != nil {
			log.FromContext(ctx).Error(err, "")
			return ""
		}
		host = pod.Status.HostIP
	}
	return host + ":" + strconv.Itoa(port)
}

// podExecFunc matches executeCommand's signature; it is injected into
// executeSingleLeaderAddSlots so the command assembly and batching logic
// can be unit tested without a live pod exec.
type podExecFunc func(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, cmd []string, podName string)

// checkRedisCLIAuthInEnv returns true if we can use the pod's REDISCLI_AUTH variable instead of sending redis-cli -a <password>.
// It checks only variables specified via env[].valueFrom since this is what the operator sets; it does not look at envFrom.
func checkRedisCLIAuthInEnv(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, podName, secretName, secretKey string) (bool, error) {
	redisPod, err := client.CoreV1().Pods(cr.Namespace).Get(context.TODO(), podName, metav1.GetOptions{})
	if err != nil {
		log.FromContext(ctx).Error(err, "Error checking Redis pod's REDISCLI_AUTH variable", "namespace", cr.Namespace, "podName", podName)
		return false, err
	}

	for _, tr := range redisPod.Spec.Containers {
		if tr.Name == cr.Name+"-leader" {
			for _, e := range tr.Env {
				if e.Name != "REDISCLI_AUTH" {
					continue
				}

				if e.ValueFrom == nil || e.ValueFrom.SecretKeyRef == nil {
					continue
				}

				if e.ValueFrom.SecretKeyRef.Name != secretName || e.ValueFrom.SecretKeyRef.Key != secretKey {
					return false, nil
				}

				return true, nil
			}

			log.FromContext(ctx).V(1).Info("Leader container not configured with REDISCLI_AUTH", "podName", podName)
			return false, nil
		}
	}

	log.FromContext(ctx).V(1).Info("Leader container not found in pod", "podName", podName)
	return false, nil
}

func getRedisClusterAuthArgs(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, podName string) ([]string, error) {
	if cr.Spec.KubernetesConfig.ExistingPasswordSecret != nil {
		passwordInEnv, err := checkRedisCLIAuthInEnv(ctx, client, cr, podName, *cr.Spec.KubernetesConfig.ExistingPasswordSecret.Name, *cr.Spec.KubernetesConfig.ExistingPasswordSecret.Key)
		if err != nil {
			return []string{}, fmt.Errorf("error checking pod authentication config: %w", err)
		}

		if !passwordInEnv {
			if features.Enabled(features.AvoidCommandLinePassword) {
				return []string{}, errors.New("refusing to use command-line authentication because AvoidCommandLinePassword is set")
			}

			pass, err := getRedisPassword(ctx, client, cr.Namespace, *cr.Spec.KubernetesConfig.ExistingPasswordSecret.Name, *cr.Spec.KubernetesConfig.ExistingPasswordSecret.Key)
			if err != nil {
				return []string{}, fmt.Errorf("error getting Redis password: %w", err)
			}

			return []string{"-a", pass}, nil
		}
	}

	return []string{}, nil
}

// executeSingleLeaderAddSlots assigns all 16384 hash slots to the single
// leader node. On Redis 7+ it uses CLUSTER ADDSLOTSRANGE 0 16383 (a single
// compact command). On older versions it falls back to batched CLUSTER
// ADDSLOTS calls to stay within the Kubernetes pod exec URL length limit.
func executeSingleLeaderAddSlots(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, execute podExecFunc) {
	logger := log.FromContext(ctx)

	podName := cr.Name + "-leader-0"

	authArgs, err := getRedisClusterAuthArgs(ctx, client, cr, podName)
	if err != nil {
		// Bail out instead of assigning slots unauthenticated: doing so would
		// either fail outright or, worse, corrupt the new cluster's topology.
		logger.Error(err, "Failed to get password authentication arguments")
		return
	}
	var flags []string
	flags = append(flags, authArgs...)
	flags = append(flags, getRedisTLSArgs(cr.Spec.TLS, cr.Name+"-leader-0")...)

	// Redis 7+ supports ADDSLOTSRANGE which takes a start-end pair instead
	// of listing every slot number individually — avoids the URL length issue entirely.
	if cr.Spec.ClusterVersion != nil && util.IsRedisVersionAtLeastV7(*cr.Spec.ClusterVersion) {
		cmd := []string{"redis-cli"}
		cmd = append(cmd, flags...)
		cmd = append(cmd, "CLUSTER", "ADDSLOTSRANGE", "0", "16383")
		logger.V(1).Info("Executing CLUSTER ADDSLOTSRANGE 0 16383")
		execute(ctx, client, cr, cmd, podName)
		return
	}

	// Fallback for Redis <7: batch ADDSLOTS into chunks of 1000 to stay
	// within the pod exec URL length limit. CLUSTER ADDSLOTS is idempotent
	// for unassigned slots, so partial retries on the next reconcile are safe.
	const totalSlots = 16384
	const batchSize = 1000
	for start := 0; start < totalSlots; start += batchSize {
		end := min(start+batchSize, totalSlots)
		cmd := []string{"redis-cli"}
		cmd = append(cmd, flags...)
		cmd = append(cmd, "CLUSTER", "ADDSLOTS")
		for i := start; i < end; i++ {
			cmd = append(cmd, strconv.Itoa(i))
		}
		logger.V(1).Info("Executing CLUSTER ADDSLOTS batch",
			"SlotsRange", fmt.Sprintf("%d-%d", start, end-1))
		execute(ctx, client, cr, cmd, podName)
	}
}

// RepairDisconnectedNodes attempts to repair disconnected/failed nodes (both masters and slaves)
// by issuing CLUSTER MEET with the updated address, and for slaves, re-establishing replication
// via CLUSTER REPLICATE so the follower resolves its master's current IP from gossip.
func RepairDisconnectedNodes(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) error {
	redisClient := configureRedisClient(ctx, client, cr, cr.Name+"-leader-0")
	defer redisClient.Close()
	return repairDisconnectedNodes(ctx, client, cr, redisClient, func(podName string) *redis.Client {
		return configureRedisClient(ctx, client, cr, podName)
	})
}

func repairDisconnectedNodes(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, redisClient *redis.Client, makeClient func(podName string) *redis.Client) error {
	nodes, err := clusterNodes(ctx, redisClient)
	if err != nil {
		return err
	}
	var lastError error
	for _, node := range nodes {
		if !nodeFailedOrDisconnected(node) {
			continue
		}
		host, err := getHostFromClusterNode(node)
		if err != nil {
			lastError = err
			log.FromContext(ctx).V(1).Error(err, "Failed to get pod name from cluster node. Continuing with other nodes.", "Node", node)
			continue
		}
		podName := strings.Split(host, ".")[0]
		ip := getRedisServerIP(ctx, client, RedisDetails{
			PodName:   podName,
			Namespace: cr.Namespace,
		})
		if ip == "" {
			lastError = fmt.Errorf("failed to get IP for pod %s", podName)
			log.FromContext(ctx).V(1).Error(lastError, "Empty IP for pod, skipping.", "Pod", podName)
			continue
		}
		if err = redisClient.ClusterMeet(ctx, ip, strconv.Itoa(*cr.Spec.Port)).Err(); err != nil {
			lastError = err
			log.FromContext(ctx).V(1).Error(err, "Failed to execute CLUSTER MEET on node. Continuing with other nodes.", "Node", node)
			continue
		}
		if nodeIsOfType(node, "slave") {
			masterNodeID := node[3]
			followerClient := makeClient(podName)
			if err = followerClient.ClusterReplicate(ctx, masterNodeID).Err(); err != nil {
				lastError = err
				log.FromContext(ctx).V(1).Error(err, "Failed to execute CLUSTER REPLICATE on follower.", "Follower", podName, "MasterNodeID", masterNodeID)
			}
			followerClient.Close()
		}
	}
	return lastError
}

// RepairStaleReplication checks connected followers for broken replication
// (master_link_status != up) and re-issues CLUSTER REPLICATE to force
// the follower to re-resolve its master's current IP from gossip.
// This handles the scenario where a master pod restarts with a new IP:
// gossip propagates the update, but follower replication remains
// pointed at the stale address until explicitly refreshed.
//
// A broken replication link is invisible to gossip-based health checks
// (the follower still reports as "connected" in CLUSTER NODES), so this
// cannot be gated behind UnhealthyNodesInCluster. Detection requires
// asking each follower directly: one CLUSTER NODES call on leader-0 plus
// one INFO replication call per connected follower, per invocation.
// Returns the number of followers that were repaired and any error.
func RepairStaleReplication(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) (int, error) {
	redisClient := configureRedisClient(ctx, client, cr, cr.Name+"-leader-0")
	defer redisClient.Close()
	return repairStaleReplication(ctx, redisClient, func(podName string) *redis.Client {
		return configureRedisClient(ctx, client, cr, podName)
	})
}

func repairStaleReplication(ctx context.Context, redisClient *redis.Client, makeClient func(podName string) *redis.Client) (int, error) {
	logger := log.FromContext(ctx)

	nodes, err := clusterNodes(ctx, redisClient)
	if err != nil {
		return 0, err
	}

	repaired := 0
	var lastError error
	for _, node := range nodes {
		if !nodeIsOfType(node, "slave") {
			continue
		}
		if nodeFailedOrDisconnected(node) {
			continue
		}
		host, err := getHostFromClusterNode(node)
		if err != nil {
			lastError = err
			continue
		}
		podName := strings.Split(host, ".")[0]
		masterNodeID := node[3]

		followerClient := makeClient(podName)
		info, err := followerClient.Info(ctx, "replication").Result()
		if err != nil {
			followerClient.Close()
			lastError = err
			logger.V(1).Error(err, "Failed to get replication info", "Follower", podName)
			continue
		}

		if replicationLinkUp(info) {
			followerClient.Close()
			continue
		}

		logger.Info("Follower replication link is down, re-issuing CLUSTER REPLICATE",
			"Follower", podName, "MasterNodeID", masterNodeID)
		if err = followerClient.ClusterReplicate(ctx, masterNodeID).Err(); err != nil {
			lastError = err
			logger.Error(err, "Failed to re-establish replication",
				"Follower", podName, "MasterNodeID", masterNodeID)
		} else {
			repaired++
		}
		followerClient.Close()
	}
	return repaired, lastError
}

// replicationLinkUp returns true when the INFO Replication output
// contains master_link_status:up, indicating healthy replication.
// Returns true for master nodes (no master_link_status field).
func replicationLinkUp(info string) bool {
	for _, line := range strings.Split(info, "\r\n") {
		if strings.HasPrefix(line, "master_link_status:") {
			return strings.TrimPrefix(line, "master_link_status:") == "up"
		}
	}
	return true
}

// totalRedisClusterSlots is the number of hash slots a complete Redis Cluster owns.
const totalRedisClusterSlots = 16384

// staleLeaderRejoinTimeout bounds how long a rejoined pod is given to learn the
// existing cluster's node table before the rejoin is retried on a later pass.
const staleLeaderRejoinTimeout = 30 * time.Second

// clusterMembership describes what a single pod believes about the cluster.
type clusterMembership int

const (
	// clusterMembershipUnknown means the pod could not be asked, or reports a
	// view that is neither a complete cluster nor a standalone one.
	clusterMembershipUnknown clusterMembership = iota
	// clusterMembershipFormed means the pod takes part in a cluster that
	// already owns every hash slot.
	clusterMembershipFormed
	// clusterMembershipIsolated means the pod believes it is a cluster of its
	// own: it forgot (or never received) the rest of the cluster.
	clusterMembershipIsolated
)

// probeClusterMembership classifies the pod's own cluster view.
//
// A recreated pod that lost its nodes.conf reports a single known node, while a
// pod that is part of the cluster reports the whole node table and a complete
// slot map. Anything in between (a partially created cluster, an uncovered slot
// range after a node loss) is deliberately reported as unknown: it is not
// evidence of a pod that fell out of a healthy cluster, and clearing such a
// pod's slots could drop coverage that no other node has.
func probeClusterMembership(ctx context.Context, redisClient *redis.Client) clusterMembership {
	info, err := redisClient.ClusterInfo(ctx).Result()
	if err != nil {
		return clusterMembershipUnknown
	}
	return clusterMembershipFromInfo(info)
}

// clusterMembershipFromInfo classifies a CLUSTER INFO reply. See
// probeClusterMembership for the reasoning behind the three states.
func clusterMembershipFromInfo(info string) clusterMembership {
	fields := parseClusterInfo(info)
	knownNodes, err := strconv.Atoi(fields["cluster_known_nodes"])
	if err != nil {
		return clusterMembershipUnknown
	}
	slots, err := strconv.Atoi(fields["cluster_slots_assigned"])
	if err != nil {
		return clusterMembershipUnknown
	}
	if knownNodes <= 1 {
		// A cluster of one node is legitimate when it owns every slot; a single
		// node with a partial slot map is what a pod that lost its nodes.conf
		// comes back as.
		if slots == totalRedisClusterSlots {
			return clusterMembershipFormed
		}
		return clusterMembershipIsolated
	}
	if slots != totalRedisClusterSlots {
		return clusterMembershipUnknown
	}
	return clusterMembershipFormed
}

// RejoinStaleNodes rejoins pods that have fallen out of an existing cluster, and
// reports whether such a cluster exists.
//
// Recreating a pod without a persistent nodes.conf gives it a new node ID and
// cluster state of its own -- a standalone node that owns a slot or two -- while
// the remaining nodes keep serving. Every topology check reads leader-0, so when
// that pod is the orphaned one the operator sees a one-node cluster and loops on
// `redis-cli --cluster create`, which cannot work: it fails with
// "Node ... is not empty". A master pod that comes back this way also leaves its
// shard without a replica until it is reattached.
//
// The pod is reattached instead. The remaining nodes still list the orphan under
// its old node ID as a failed replica of its shard's master, which is what a
// failover leaves behind. Its stale slot claims and its stale dataset are dropped
// (the dataset is a replica copy by definition, and the full sync that follows
// replaces it anyway), it is met into the cluster, and it is pointed back at that
// master -- the end state a cluster reaches on its own after a failover, driven
// explicitly because a pod that owns no slots of the live cluster is not
// reachable by the gossip layer on its own.
//
// Leader and follower pods are both checked: rolling out a change replaces every
// pod, so every pod that lost its node ID has to be attached back, no matter
// which role its name carries.
//
// formed is true when at least one pod belongs to a cluster with a complete slot
// map; the caller must not run `--cluster create` in that case.
// repaired counts the pods reattached during this pass.
func RejoinStaleNodes(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) (formed bool, repaired int, err error) {
	return rejoinStaleNodes(ctx, client, cr, func(podName string) *redis.Client {
		return configureRedisClient(ctx, client, cr, podName)
	})
}

func rejoinStaleNodes(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, makeClient func(podName string) *redis.Client) (bool, int, error) {
	logger := log.FromContext(ctx)

	var (
		formedPod string
		stalePods []string
	)
	pods := make([]string, 0, cr.Spec.GetReplicaCounts("leader")+cr.Spec.GetReplicaCounts("follower"))
	for i := int32(0); i < cr.Spec.GetReplicaCounts("leader"); i++ {
		pods = append(pods, fmt.Sprintf("%s-leader-%d", cr.Name, i))
	}
	for i := int32(0); i < cr.Spec.GetReplicaCounts("follower"); i++ {
		pods = append(pods, fmt.Sprintf("%s-follower-%d", cr.Name, i))
	}
	for _, podName := range pods {
		pod, err := client.CoreV1().Pods(cr.Namespace).Get(ctx, podName, metav1.GetOptions{})
		if err != nil || !IsRedisPodProbeable(pod) {
			continue
		}
		redisClient := makeClient(podName)
		membership := probeClusterMembership(ctx, redisClient)
		redisClient.Close()

		switch membership {
		case clusterMembershipFormed:
			if formedPod == "" {
				formedPod = podName
			}
		case clusterMembershipIsolated:
			stalePods = append(stalePods, podName)
		}
	}

	if formedPod == "" {
		return false, 0, nil
	}
	if len(stalePods) == 0 {
		return true, 0, nil
	}

	formedClient := makeClient(formedPod)
	defer formedClient.Close()

	formedNodes, err := clusterNodes(ctx, formedClient)
	if err != nil {
		return true, 0, fmt.Errorf("failed to read cluster nodes from %s: %w", formedPod, err)
	}

	port := strconv.Itoa(*cr.Spec.Port)
	repaired := 0
	var lastError error
	for _, podName := range stalePods {
		rejoined, err := rejoinStaleNode(ctx, client, cr, formedClient, makeClient, podName, formedNodes, port)
		if err != nil {
			lastError = err
			logger.Error(err, "Failed to rejoin pod into the existing cluster", "Pod", podName)
		}
		// A pod can be attached and still report an error, for example when the
		// previous incarnation could not be forgotten on every node. It is
		// reattached either way, and the caller has to re-read the node counts
		// instead of retrying the same pass from the old table.
		if rejoined {
			repaired++
		}
	}
	return true, repaired, lastError
}

func rejoinStaleNode(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, formedClient *redis.Client, makeClient func(podName string) *redis.Client, podName string, formedNodes []clusterNodesResponse, port string) (bool, error) {
	logger := log.FromContext(ctx)

	redisClient := makeClient(podName)
	defer redisClient.Close()

	ownNodes, err := clusterNodes(ctx, redisClient)
	if err != nil {
		return false, fmt.Errorf("failed to read the node's own cluster view: %w", err)
	}
	myself, ok := myselfNode(ownNodes)
	if !ok {
		return false, fmt.Errorf("failed to find the node's own entry in CLUSTER NODES")
	}
	nodeID := myself[0]

	// The live cluster still lists the pod under the node ID it had before the
	// restart, but that ID is not a reliable way to find the pod's shard: a pod
	// without a persistent nodes.conf comes back with a new ID, which is exactly
	// the state this repair has to handle. The shard is therefore derived from
	// the entries the live cluster keeps for the pod's hostname, with the pods of
	// the same shard as a fallback.
	plan, err := planStaleRejoin(formedNodes, cr, podName, nodeID)
	if err != nil {
		return false, err
	}
	masterID := plan.masterID

	ip := getRedisServerIP(ctx, client, RedisDetails{PodName: podName, Namespace: cr.Namespace})
	if ip == "" {
		return false, fmt.Errorf("failed to get the pod IP")
	}

	// A master cannot become a replica while it claims slots or holds keys, and
	// CLUSTER RESET is refused for the same reason on a master with a dataset.
	// Both are leftovers of the interrupted failover that preceded the pod's
	// deletion: the cluster already reports this node as a replica, so its keys
	// are a replica copy and the full sync after CLUSTER REPLICATE replaces them.
	if err = discardStaleDataset(ctx, redisClient); err != nil {
		return false, err
	}
	if err = releaseNodeSlots(ctx, redisClient, staleLeaderRejoinTimeout); err != nil {
		return false, err
	}
	// MEET is issued from the healthy pod: the orphan's own node table still
	// points at the addresses its nodes.conf was written with, while the healthy
	// side knows the orphan's node ID and can update its address.
	if err = formedClient.ClusterMeet(ctx, ip, port).Err(); err != nil {
		return false, fmt.Errorf("failed to meet the node at %s:%s: %w", ip, port, err)
	}
	// CLUSTER MEET only starts the handshake: the node learns the cluster's node
	// table a few gossip rounds later, and CLUSTER REPLICATE needs the master in
	// that table.
	if err = waitForClusterNodeID(ctx, redisClient, masterID, staleLeaderRejoinTimeout); err != nil {
		return false, err
	}
	if err = redisClient.ClusterReplicate(ctx, masterID).Err(); err != nil {
		return false, fmt.Errorf("failed to replicate from master %s: %w", masterID, err)
	}

	// The pod is a replica again, but every node still lists its previous
	// incarnation. Leaving those entries behind keeps the cluster wider than the
	// desired size, so the node counts never match and reconciliation never
	// settles. The replicas are forgotten only after the replication link is
	// established, because FORGET on a node that still owns slots is refused.
	forgetErr := forgetStaleNodeIDs(ctx, makeClient, redisClient, podName, formedNodes, plan.forgetIDs)

	logger.Info("Rejoined pod to the existing cluster as a replica", "Pod", podName, "NodeID", nodeID, "MasterNodeID", masterID)
	if forgetErr != nil {
		return true, forgetErr
	}
	return true, nil
}

// staleRejoinPlan describes how a pod that fell out of the cluster is attached
// back to the shard it belongs to.
type staleRejoinPlan struct {
	// masterID is the master the pod has to replicate from.
	masterID string
	// forgetIDs are the pod's previous incarnations: the live cluster still
	// lists them under the addresses and IDs from before the restart.
	forgetIDs []string
}

// planStaleRejoin finds the shard of a pod that came back isolated.
//
// A pod without a persistent nodes.conf gets a new node ID on every restart,
// while the live cluster keeps the old incarnation in its table as a failed
// replica of the master that was promoted in its place. The old ID is therefore
// not an input to this decision; it is only something to clean up afterwards.
// The shard is read from the entries the cluster keeps for the pod's hostname,
// and when that entry is gone, from the pods of the same shard, because a
// follower is created as a replica of its leader (follower N -> leader N).
//
// A pod the cluster does not know, and whose shard has no healthy master, is
// reported as an error instead of being re-added blind: attaching it to the
// wrong shard, or as an empty master, changes the topology the user asked for.
func planStaleRejoin(nodes []clusterNodesResponse, cr *rcvb2.RedisCluster, podName, nodeID string) (staleRejoinPlan, error) {
	var plan staleRejoinPlan
	orphanedSlots := 0
	for _, node := range nodes {
		if len(node) < 4 || nodePodName(node) != podName {
			continue
		}
		// An entry under the pod's current node ID is the same incarnation and
		// is only read for its role; anything else is a previous incarnation
		// that has to be forgotten once the pod is back.
		if node[0] != nodeID {
			plan.forgetIDs = append(plan.forgetIDs, node[0])
		}
		if nodeIsOfType(node, "master") {
			orphanedSlots += len(nodeSlots(node))
		}
		if masterID, ok := replicaMasterID(nodes, node[0]); ok && nodeHealthyMaster(nodes, masterID) {
			plan.masterID = masterID
		}
	}
	if plan.masterID != "" {
		return plan, nil
	}

	// The cluster may already have forgotten the pod, for example after the
	// failed entry was cleaned up by hand. The shard is still known: the pods
	// of a shard are created in a fixed pairing, and whichever of them is a
	// healthy master right now is the one the pod has to follow.
	for _, partner := range shardPartnerPods(cr, podName) {
		for _, node := range nodes {
			if len(node) < 3 || nodePodName(node) != partner {
				continue
			}
			if nodeIsOfType(node, "master") && !nodeFailedOrDisconnected(node) {
				plan.masterID = node[0]
				return plan, nil
			}
		}
	}

	if orphanedSlots > 0 {
		return plan, fmt.Errorf("pod %s is recorded as the master of %d slots and no replica holds them; refusing to flush the only copy of the data", podName, orphanedSlots)
	}
	return plan, fmt.Errorf("the cluster has no record of pod %s (node ID %s) and none of its shard peers is a master", podName, nodeID)
}

// nodePodName returns the pod name the cluster recorded for a node, or an empty
// string when the entry carries no hostname.
func nodePodName(node clusterNodesResponse) string {
	if len(node) < 2 {
		return ""
	}
	addressAndHost := strings.Split(node[1], ",")
	if len(addressAndHost) != 2 {
		return ""
	}
	return strings.Split(addressAndHost[1], ".")[0]
}

// nodeHealthyMaster reports whether nodeID is listed as a master that has not
// been marked as failed or disconnected.
func nodeHealthyMaster(nodes []clusterNodesResponse, nodeID string) bool {
	for _, node := range nodes {
		if len(node) > 2 && node[0] == nodeID {
			return nodeIsOfType(node, "master") && !nodeFailedOrDisconnected(node)
		}
	}
	return false
}

// shardPartnerPods returns the other pods of the shard podName belongs to.
// Follower N replicates from leader N, the pairing used when the cluster is
// created (see ExecuteRedisReplicationCommand).
func shardPartnerPods(cr *rcvb2.RedisCluster, podName string) []string {
	leaderCount := int(cr.Spec.GetReplicaCounts("leader"))
	followerCount := int(cr.Spec.GetReplicaCounts("follower"))
	if leaderCount <= 0 {
		return nil
	}

	if idx, ok := podIndex(cr.Name+"-leader-", podName); ok {
		var partners []string
		for followerIdx := 0; followerIdx < followerCount; followerIdx++ {
			if followerIdx%leaderCount == idx {
				partners = append(partners, fmt.Sprintf("%s-follower-%d", cr.Name, followerIdx))
			}
		}
		return partners
	}
	if idx, ok := podIndex(cr.Name+"-follower-", podName); ok {
		return []string{fmt.Sprintf("%s-leader-%d", cr.Name, idx%leaderCount)}
	}
	return nil
}

func podIndex(prefix, podName string) (int, bool) {
	if !strings.HasPrefix(podName, prefix) {
		return 0, false
	}
	idx, err := strconv.Atoi(strings.TrimPrefix(podName, prefix))
	if err != nil {
		return 0, false
	}
	return idx, true
}

// forgetStaleNodeIDs removes the pod's previous incarnations from the node
// table of the pods that are currently part of the cluster. A node cannot
// forget itself, so the rejoined pod is asked first, through the client it was
// repaired with. The targets come from the cluster's own view instead of the
// desired pod list: a pod that is down cannot be asked, and gossip does not
// reintroduce a node that no live node knows.
func forgetStaleNodeIDs(ctx context.Context, makeClient func(podName string) *redis.Client, self *redis.Client, podName string, nodes []clusterNodesResponse, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	logger := log.FromContext(ctx)

	var lastError error
	forget := func(client *redis.Client, on string) {
		for _, id := range ids {
			if err := client.ClusterForget(ctx, id).Err(); err != nil && !isUnknownNodeError(err) {
				lastError = err
				logger.V(1).Error(err, "Failed to forget the pod's previous node ID", "Pod", podName, "On", on, "NodeID", id)
			}
		}
	}

	forget(self, podName)
	seen := map[string]struct{}{podName: {}}
	for _, node := range nodes {
		host := nodePodName(node)
		if host == "" {
			continue
		}
		if _, ok := seen[host]; ok {
			continue
		}
		seen[host] = struct{}{}
		client := makeClient(host)
		forget(client, host)
		client.Close()
	}
	return lastError
}

// isUnknownNodeError reports whether CLUSTER FORGET failed only because the node
// was already gone from that node's table, which is the expected result when a
// previous pass already cleaned it up.
func isUnknownNodeError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "unknown node")
}

// myselfNode returns the CLUSTER NODES entry of the node that produced the view.
func myselfNode(nodes []clusterNodesResponse) (clusterNodesResponse, bool) {
	for _, node := range nodes {
		if len(node) > 2 && hasFlag(node[2], "myself") {
			return node, true
		}
	}
	return nil, false
}

// replicaMasterID returns the master the cluster associates with nodeID, or
// false when the node is unknown or is not a replica.
func replicaMasterID(nodes []clusterNodesResponse, nodeID string) (string, bool) {
	for _, node := range nodes {
		if len(node) < 4 || node[0] != nodeID {
			continue
		}
		if !nodeIsOfType(node, "slave") || node[3] == "-" {
			return "", false
		}
		return node[3], true
	}
	return "", false
}

// waitForClusterNodeID waits until the node's cluster view contains nodeID.
func waitForClusterNodeID(ctx context.Context, redisClient *redis.Client, nodeID string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		nodes, err := clusterNodes(ctx, redisClient)
		if err == nil && clusterNodeIDPresent(nodes, nodeID) {
			return nil
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("node %s did not appear in the node table within %s", nodeID, timeout)
}

func clusterNodeIDPresent(nodes []clusterNodesResponse, nodeID string) bool {
	for _, node := range nodes {
		if len(node) > 0 && node[0] == nodeID {
			return true
		}
	}
	return false
}

// nodeSlots returns the slots a node claims for itself.
func nodeSlots(node clusterNodesResponse) []int {
	if len(node) <= 8 {
		return nil
	}
	return parseSlotTokens(node[8:])
}

// parseSlotTokens turns the slot column of a CLUSTER NODES entry into individual
// slot numbers. Migrating/importing markers are skipped: they point at a slot
// that belongs to another node, not to this one.
func parseSlotTokens(tokens []string) []int {
	var slots []int
	for _, token := range tokens {
		if strings.HasPrefix(token, "[") {
			continue
		}
		first, last, isRange := strings.Cut(token, "-")
		start, err := strconv.Atoi(first)
		if err != nil || start < 0 || start >= totalRedisClusterSlots {
			continue
		}
		end := start
		if isRange {
			if end, err = strconv.Atoi(last); err != nil || end < start || end >= totalRedisClusterSlots {
				continue
			}
		}
		for slot := start; slot <= end; slot++ {
			slots = append(slots, slot)
		}
	}
	return slots
}

// discardStaleDataset removes the keys a recreated pod kept on its PVC. Both
// CLUSTER RESET and CLUSTER REPLICATE refuse to run on a master that holds keys,
// so the stale replica copy has to go before the node can rejoin. The dataset is
// replaced by a full sync from the master anyway.
func discardStaleDataset(ctx context.Context, redisClient *redis.Client) error {
	keys, err := redisClient.DBSize(ctx).Result()
	if err != nil {
		return fmt.Errorf("failed to count the node's keys: %w", err)
	}
	if keys == 0 {
		return nil
	}
	if err = redisClient.FlushAll(ctx).Err(); err != nil {
		return fmt.Errorf("failed to drop the stale dataset: %w", err)
	}
	return nil
}

// releaseNodeSlots unassigns every slot the node claims, because a master with
// assigned slots cannot become a replica. CLUSTER DELSLOTS is all-or-nothing and
// rejects a slot that is already unassigned, and gossip may take a conflicting
// slot away from the node while the rejoin is running, so the claims are re-read
// between attempts.
func releaseNodeSlots(ctx context.Context, redisClient *redis.Client, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out releasing the node's slots after %s", timeout)
		}
		nodes, err := clusterNodes(ctx, redisClient)
		if err != nil {
			return fmt.Errorf("failed to read the node's own cluster view: %w", err)
		}
		myself, ok := myselfNode(nodes)
		if !ok {
			return fmt.Errorf("failed to find the node's own entry in CLUSTER NODES")
		}
		slots := nodeSlots(myself)
		if len(slots) == 0 {
			return nil
		}
		if err = redisClient.ClusterDelSlots(ctx, slots...).Err(); err != nil {
			time.Sleep(time.Second)
			continue
		}
		// Gossip may hand a conflicting slot back to the node between the two
		// reads above; give it a moment instead of spinning on the socket.
		time.Sleep(100 * time.Millisecond)
	}
}

func getHostFromClusterNode(node clusterNodesResponse) (string, error) {
	addressAndHost := node[1]
	s := strings.Split(addressAndHost, ",")
	if len(s) != 2 {
		return "", fmt.Errorf("failed to extract host from host and address string, unexpected number of elements: %d", len(s))
	}
	return strings.Split(addressAndHost, ",")[1], nil
}

// CreateMultipleLeaderRedisCommand will create command for single leader cluster creation
func CreateMultipleLeaderRedisCommand(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) RedisInvocation {
	cmd := RedisInvocation{
		Command: []string{"redis-cli", "--cluster", "create"},
	}
	replicas := cr.Spec.GetReplicaCounts("leader")
	for podCount := 0; podCount < int(replicas); podCount++ {
		rd := RedisDetails{
			PodName:   cr.Name + "-leader-" + strconv.Itoa(podCount),
			Namespace: cr.Namespace,
		}
		cmd.AddFlag(getEndpoint(ctx, client, cr, rd))
	}
	cmd.AddFlag("--cluster-yes")
	return cmd
}

// RedisInvocation models an invocation of redis-cli
type RedisInvocation struct {
	Command      []string // e.g. {"redis-cli", "--cluster", "create"}
	Flags        []string // e.g. {"-h", "localhost", "-p", "6379"}
	RedisCommand []string // e.g. {"CLUSTER", "ADDSLOTS", "1", "2", "3"}
}

// Builds the full argv for executeCommand
func (ri *RedisInvocation) Args() []string {
	args := append([]string{}, ri.Command...)
	args = append(args, ri.Flags...)
	args = append(args, ri.RedisCommand...)
	return args
}

func (ri *RedisInvocation) AddFlag(flag ...string) *RedisInvocation {
	ri.Flags = append(ri.Flags, flag...)
	return ri
}

// ExecuteRedisClusterCommand will execute redis cluster creation command
func ExecuteRedisClusterCommand(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) {
	replicas := cr.Spec.GetReplicaCounts("leader")
	switch int(replicas) {
	case 1:
		err := executeFailoverCommand(ctx, client, cr, "leader")
		if err != nil {
			log.FromContext(ctx).Error(err, "error executing failover command")
		}
		executeSingleLeaderAddSlots(ctx, client, cr, executeCommand)
	default:
		cmd := CreateMultipleLeaderRedisCommand(ctx, client, cr)
		authArgs, err := getRedisClusterAuthArgs(ctx, client, cr, cr.Name+"-leader-0")
		if err != nil {
			// Bail out instead of creating the cluster unauthenticated: that
			// would either fail or build a cluster the operator cannot manage.
			log.FromContext(ctx).Error(err, "Failed to get password authentication arguments")
			return
		}
		for _, arg := range authArgs {
			cmd.AddFlag(arg)
		}
		cmd.AddFlag(getRedisTLSArgs(cr.Spec.TLS, cr.Name+"-leader-0")...)
		executeCommand(ctx, client, cr, cmd.Args(), cr.Name+"-leader-0")
	}
}

// getRedisTLSArgs returns the TLS flags for the redis-cli commands the operator
// executes inside the Redis pods. The client certificate is always sent: Redis
// defaults to `tls-auth-clients yes`, so a server requiring client certificates
// rejects the TLS handshake when redis-cli presents none. This matches the flags
// the generated liveness and readiness probes already use.
func getRedisTLSArgs(tlsConfig *commonapi.TLSConfig, clientHost string) []string {
	cmd := []string{}
	if tlsConfig != nil {
		caFile, certFile, keyFile := getTLSSecretKeys(tlsConfig)
		cmd = append(cmd, "--tls")
		if tlsConfig.CaCertFile != "" {
			cmd = append(cmd, "--cacert")
			cmd = append(cmd, "/tls/"+caFile)
		}
		cmd = append(cmd, "--cert")
		cmd = append(cmd, "/tls/"+certFile)
		cmd = append(cmd, "--key")
		cmd = append(cmd, "/tls/"+keyFile)
		cmd = append(cmd, "--insecure")
	}
	return cmd
}

// createRedisReplicationCommand will create redis replication creation command
func createRedisReplicationCommand(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, leaderPod RedisDetails, followerPod RedisDetails) []string {
	cmd := []string{"redis-cli", "--cluster", "add-node"}
	cmd = append(cmd, getEndpoint(ctx, client, cr, followerPod))
	cmd = append(cmd, getEndpoint(ctx, client, cr, leaderPod))
	cmd = append(cmd, "--cluster-slave")
	authArgs, err := getRedisClusterAuthArgs(ctx, client, cr, leaderPod.PodName)
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to get password authentication arguments")
	}
	cmd = append(cmd, authArgs...)
	cmd = append(cmd, getRedisTLSArgs(cr.Spec.TLS, leaderPod.PodName)...)
	return cmd
}

// ExecuteRedisReplicationCommand will execute the replication command
func ExecuteRedisReplicationCommand(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) {
	var podIP string
	followerCounts := cr.Spec.GetReplicaCounts("follower")
	leaderCounts := cr.Spec.GetReplicaCounts("leader")
	followerPerLeader := followerCounts / leaderCounts

	redisClient := configureRedisClient(ctx, client, cr, cr.Name+"-leader-0")
	defer redisClient.Close()

	nodes, err := clusterNodes(ctx, redisClient)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to get cluster nodes")
	}
	for followerIdx := 0; followerIdx <= int(followerCounts)-1; {
		for i := 0; i < int(followerPerLeader) && followerIdx <= int(followerCounts)-1; i++ {
			followerPod := RedisDetails{
				PodName:   cr.Name + "-follower-" + strconv.Itoa(followerIdx),
				Namespace: cr.Namespace,
			}
			leaderPod := RedisDetails{
				PodName:   cr.Name + "-leader-" + strconv.Itoa(followerIdx%int(leaderCounts)),
				Namespace: cr.Namespace,
			}
			podIP = getRedisServerIP(ctx, client, followerPod)
			if !checkRedisNodePresence(ctx, nodes, podIP) {
				log.FromContext(ctx).V(1).Info("Adding node to cluster.", "Node.IP", podIP, "Follower.Pod", followerPod)
				cmd := createRedisReplicationCommand(ctx, client, cr, leaderPod, followerPod)
				redisClient := configureRedisClient(ctx, client, cr, followerPod.PodName)
				pong, err := redisClient.Ping(ctx).Result()
				redisClient.Close()
				if err != nil {
					log.FromContext(ctx).Error(err, "Failed to ping Redis server", "Follower.Pod", followerPod)
					continue
				}
				if pong == "PONG" {
					executeCommand(ctx, client, cr, cmd, cr.Name+"-leader-0")
				} else {
					log.FromContext(ctx).V(1).Info("Skipping execution of command due to failed Redis ping", "Follower.Pod", followerPod)
				}
			} else {
				log.FromContext(ctx).V(1).Info("Skipping Adding node to cluster, already present.", "Follower.Pod", followerPod)
			}

			followerIdx++
		}
	}
}

type clusterNodesResponse []string

// clusterNodes will returns the response of CLUSTER NODES
func clusterNodes(ctx context.Context, redisClient *redis.Client) ([]clusterNodesResponse, error) {
	output, err := redisClient.ClusterNodes(ctx).Result()
	if err != nil {
		return nil, err
	}

	csvOutput := csv.NewReader(strings.NewReader(output))
	csvOutput.Comma = ' '
	csvOutput.FieldsPerRecord = -1
	csvOutputRecords, err := csvOutput.ReadAll()
	if err != nil {
		return nil, err
	}
	response := make([]clusterNodesResponse, 0, len(csvOutputRecords))
	for _, record := range csvOutputRecords {
		response = append(response, record)
	}
	return response, nil
}

// ExecuteFailoverOperation will execute redis failover operations
func ExecuteFailoverOperation(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) error {
	err := executeFailoverCommand(ctx, client, cr, "leader")
	if err != nil {
		return err
	}
	err = executeFailoverCommand(ctx, client, cr, "follower")
	if err != nil {
		return err
	}
	return nil
}

// executeFailoverCommand will execute failover command
func executeFailoverCommand(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, role string) error {
	replicas := cr.Spec.GetReplicaCounts(role)
	podName := fmt.Sprintf("%s-%s-", cr.Name, role)
	for podCount := 0; podCount <= int(replicas)-1; podCount++ {
		log.FromContext(ctx).V(1).Info("Executing redis failover operations", "Redis Node", podName+strconv.Itoa(podCount))
		client := configureRedisClient(ctx, client, cr, podName+strconv.Itoa(podCount))
		defer client.Close()
		cmd := redis.NewStringCmd(ctx, "cluster", "reset")
		err := client.Process(ctx, cmd)
		if err != nil {
			log.FromContext(ctx).Error(err, "Redis command failed with this error")
			flushcommand := redis.NewStringCmd(ctx, "flushall")
			err = client.Process(ctx, flushcommand)
			if err != nil {
				log.FromContext(ctx).Error(err, "Redis flush command failed with this error")
				return err
			}
		}
		err = client.Process(ctx, cmd)
		if err != nil {
			log.FromContext(ctx).Error(err, "Redis command failed with this error")
			return err
		}
		output, err := cmd.Result()
		if err != nil {
			log.FromContext(ctx).Error(err, "Redis command failed with this error")
			return err
		}
		log.FromContext(ctx).V(1).Info("Redis cluster failover executed", "Output", output)
	}
	return nil
}

// CheckRedisNodeCount will check the count of redis nodes known to the cluster
// (including failed/disconnected ones). This is used by the controller to
// decide whether the cluster topology exists at all. For detecting unhealthy
// nodes that need repair, use UnhealthyNodesInCluster instead.
func CheckRedisNodeCount(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, nodeType string) (int32, error) {
	leader := cr.Name + "-leader-0"
	redisClient := configureRedisClient(ctx, client, cr, leader)
	defer redisClient.Close()
	var redisNodeType string
	clusterNodes, err := clusterNodes(ctx, redisClient)
	if err != nil {
		return 0, fmt.Errorf("failed to get Redis cluster topology from %s: %w", leader, err)
	}
	count := len(clusterNodes)

	switch nodeType {
	case "leader":
		redisNodeType = "master"
	case "follower":
		redisNodeType = "slave"
	default:
		redisNodeType = nodeType
	}
	if nodeType != "" {
		count = 0
		for _, node := range clusterNodes {
			if nodeIsOfType(node, redisNodeType) {
				count++
			}
		}
		log.FromContext(ctx).V(1).Info("Number of redis nodes are", "Nodes", strconv.Itoa(count), "Type", nodeType)
	} else {
		log.FromContext(ctx).V(1).Info("Total number of redis nodes are", "Nodes", strconv.Itoa(count))
	}
	return int32(count), nil
}

// RedisClusterStatusHealth use `redis-cli --cluster check 127.0.0.1:6379`
func RedisClusterStatusHealth(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) bool {
	logger := log.FromContext(ctx)
	leaderReplicas := cr.Spec.GetReplicaCounts("leader")

	// Try to check cluster health from multiple leader nodes with retry logic
	var lastErr error
	for i := int32(0); i < leaderReplicas; i++ {
		podName := fmt.Sprintf("%s-leader-%d", cr.Name, i)

		// Retry logic with exponential backoff for each node
		err := retry.Do(
			func() error {
				return checkClusterHealth(ctx, client, cr, podName)
			},
			retry.Attempts(3),
			retry.Delay(500*time.Millisecond),
			retry.DelayType(retry.BackOffDelay),
			retry.OnRetry(func(n uint, err error) {
				logger.V(1).Info("Retrying cluster health check", "pod", podName, "attempt", n+1, "error", err)
			}),
		)

		if err == nil {
			// Successfully verified cluster health from this node
			logger.V(1).Info("Cluster health check passed", "pod", podName)
			return true
		}

		lastErr = err
		logger.V(1).Info("Cluster health check failed from node", "pod", podName, "error", err)
	}

	// All nodes failed the health check
	if lastErr != nil {
		logger.Error(lastErr, "Cluster health check failed from all leader nodes")
	}
	return false
}

// clusterCheckExecTimeout bounds a single `redis-cli --cluster check` exec.
//
// `--cluster check` dials every node recorded in the cluster config and
// redis-cli applies no connect timeout of its own, so it blocks indefinitely on
// any node whose recorded address is stale -- which is exactly the state left
// behind when pods come back on new IPs (a StatefulSet recreate, an eviction, a
// node drain). Because the health check runs 3 attempts against each leader, a
// stuck dial can pin a single reconcile for far longer than
// defaultExecCommandTimeout, so the reconcile never reaches
// RepairDisconnectedNodes, which is what would issue the CLUSTER MEET that
// corrects those addresses. The cluster then stays out of Ready indefinitely
// instead of self-healing.
//
// The bound is applied to the exec context rather than through redis-cli's `-t`
// flag because `-t` only exists in redis-cli 7.4 and later. Passing it to any
// older redis-cli aborts the command with "Unrecognized option or bad number of
// args for: '-t'", which breaks the health check outright on Redis 6.x and
// 7.0-7.2 clusters. Bounding it operator-side keeps the anti-hang guarantee for
// every supported Redis version.
const clusterCheckExecTimeout = 15 * time.Second

// clusterCheckCommand builds the `redis-cli --cluster check` argv. It carries no
// timeout flag on purpose; see clusterCheckExecTimeout.
func clusterCheckCommand(port int, authArgs, tlsArgs []string) []string {
	cmd := []string{"redis-cli", "--cluster", "check", fmt.Sprintf("127.0.0.1:%d", port)}
	cmd = append(cmd, authArgs...)
	cmd = append(cmd, tlsArgs...)
	return cmd
}

// checkClusterHealth performs a single cluster health check against a specific pod.
func checkClusterHealth(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, podName string) error {
	logger := log.FromContext(ctx)

	authArgs, err := getRedisClusterAuthArgs(ctx, client, cr, podName)
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to get password authentication arguments")
	}
	cmd := clusterCheckCommand(*cr.Spec.Port, authArgs, getRedisTLSArgs(cr.Spec.TLS, podName))

	execCtx, cancel := context.WithTimeout(ctx, clusterCheckExecTimeout)
	defer cancel()

	out, err := executeCommand1(execCtx, client, cr, cmd, podName)
	if err != nil {
		return fmt.Errorf("failed to execute cluster check command: %w", err)
	}

	// Check for the expected success indicators
	// [OK] xxx keys in xxx masters.
	// [OK] All nodes agree about slots configuration.
	// [OK] All 16384 slots covered.
	okCount := strings.Count(out, "[OK]")
	if okCount != 3 {
		logger.V(1).Info("Cluster health check output", "pod", podName, "okCount", okCount, "output", out)
		return fmt.Errorf("cluster health check failed: expected 3 [OK] messages, got %d", okCount)
	}

	// Additional check: ensure no [ERR] or [WARNING] in critical lines
	if strings.Contains(out, "[ERR]") {
		return fmt.Errorf("cluster health check found errors in output")
	}

	return nil
}

// UnhealthyNodesInCluster returns the number of unhealthy nodes in the cluster cr
func UnhealthyNodesInCluster(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) (int, error) {
	redisClient := configureRedisClient(ctx, client, cr, cr.Name+"-leader-0")
	defer redisClient.Close()
	clusterNodes, err := clusterNodes(ctx, redisClient)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, node := range clusterNodes {
		if nodeFailedOrDisconnected(node) {
			count++
		}
	}
	log.FromContext(ctx).V(1).Info("Number of failed nodes in cluster", "Failed Node Count", count)
	return count, nil
}

func nodeIsOfType(node clusterNodesResponse, nodeType string) bool {
	return strings.Contains(node[2], nodeType)
}

func nodeFailedOrDisconnected(node clusterNodesResponse) bool {
	return strings.Contains(node[2], "fail") || strings.Contains(node[7], "disconnected")
}

// configureRedisClient will configure the Redis Client
func configureRedisClient(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, podName string) *redis.Client {
	redisInfo := RedisDetails{
		PodName:   podName,
		Namespace: cr.Namespace,
	}
	var err error
	var pass string
	if cr.Spec.KubernetesConfig.ExistingPasswordSecret != nil {
		pass, err = getRedisPassword(ctx, client, cr.Namespace, *cr.Spec.KubernetesConfig.ExistingPasswordSecret.Name, *cr.Spec.KubernetesConfig.ExistingPasswordSecret.Key)
		if err != nil {
			log.FromContext(ctx).Error(err, "Error in getting redis password")
		}
	}
	opts := &redis.Options{
		Addr:         getRedisServerAddress(ctx, client, redisInfo, *cr.Spec.Port),
		Password:     pass,
		DB:           0,
		DialTimeout:  defaultRedisClientTimeout,
		ReadTimeout:  defaultRedisClientTimeout,
		WriteTimeout: defaultRedisClientTimeout,
	}
	if cr.Spec.TLS != nil {
		opts.TLSConfig = GetRedisTLSConfig(ctx, client, cr.Namespace, cr.Spec.TLS)
	}
	return redis.NewClient(opts)
}

func configureRedisStandaloneClient(ctx context.Context, client kubernetes.Interface, cr *rvb2.Redis, podName string) *redis.Client {
	redisInfo := RedisDetails{
		PodName:   podName,
		Namespace: cr.Namespace,
	}
	var err error
	var pass string
	if cr.Spec.KubernetesConfig.ExistingPasswordSecret != nil {
		pass, err = getRedisPassword(ctx, client, cr.Namespace, *cr.Spec.KubernetesConfig.ExistingPasswordSecret.Name, *cr.Spec.KubernetesConfig.ExistingPasswordSecret.Key)
		if err != nil {
			log.FromContext(ctx).Error(err, "Error in getting redis password")
		}
	}
	opts := &redis.Options{
		Addr:     getRedisServerAddress(ctx, client, redisInfo, common.RedisPort),
		Password: pass,
		DB:       0,
	}
	if cr.Spec.TLS != nil {
		opts.TLSConfig = GetRedisTLSConfig(ctx, client, cr.Namespace, cr.Spec.TLS)
	}
	return redis.NewClient(opts)
}

// executeCommand will execute the commands in pod
func executeCommand(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, cmd []string, podName string) {
	execOut, execErr := executeCommand1(ctx, client, cr, cmd, podName)
	if execErr != nil {
		log.FromContext(ctx).Error(execErr, "Could not execute command", "Command", cmd, "Output", execOut)
		return
	}
	log.FromContext(ctx).V(1).Info("Successfully executed the command", "Command", cmd, "Output", execOut)
}

// defaultExecCommandTimeout bounds a single exec stream against a redis pod. It is generous
// enough for a legitimate slow `redis-cli --cluster create` while still guaranteeing the stream
// (and therefore the reconcile worker) cannot block forever. Override with EXEC_COMMAND_TIMEOUT.
const defaultExecCommandTimeout = 5 * time.Minute

// defaultRedisClientTimeout bounds dial/read/write operations of the go-redis clients the
// reconciler opens against redis pods, so an unreachable pod cannot stall a reconcile.
const defaultRedisClientTimeout = 5 * time.Second

// wrapRedisCLIAuthSanitize wraps a redis-cli argv in a shell shim that strips
// CR/LF from the container's REDISCLI_AUTH before redis-cli reads it (see
// redisCLIAuthSanitizer for why). The original argv is forwarded via "$@" so
// no re-quoting is needed and the password still never appears on the command
// line. Non-redis-cli commands are passed through untouched.
func wrapRedisCLIAuthSanitize(cmd []string) []string {
	if len(cmd) == 0 || cmd[0] != "redis-cli" {
		return cmd
	}
	return append([]string{"sh", "-c", redisCLIAuthSanitizer + `; exec "$@"`, "sh"}, cmd...)
}

func executeCommand1(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, cmd []string, podName string) (stdout string, stderr error) {
	var (
		execOut bytes.Buffer
		execErr bytes.Buffer
	)
	cmd = wrapRedisCLIAuthSanitize(cmd)
	config, err := GenerateK8sConfig()()
	if err != nil {
		log.FromContext(ctx).Error(err, "Could not find pod to execute")
		return "", err
	}
	targetContainer, pod := getContainerID(ctx, client, cr, podName)
	if targetContainer < 0 {
		log.FromContext(ctx).Error(err, "Could not find pod to execute")
		return "", err
	}

	req := client.CoreV1().RESTClient().Post().Resource("pods").Name(podName).Namespace(cr.Namespace).SubResource("exec")
	req.VersionedParams(&corev1.PodExecOptions{
		Container: pod.Spec.Containers[targetContainer].Name,
		Command:   cmd,
		Stdout:    true,
		Stderr:    true,
	}, scheme.ParameterCodec)
	exec, err := remotecommand.NewSPDYExecutor(config, "POST", req.URL())
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to init executor")
		return "", err
	}

	// Bound the exec stream with the reconcile ctx and a timeout so a blocked command (e.g. a
	// `redis-cli --cluster create` against pods that cannot yet form a cluster) returns an error
	// and requeues instead of pinning the reconcile worker forever, which would starve every
	// other Redis resource across all namespaces.
	execCtx, cancel := context.WithTimeout(ctx, envs.GetExecCommandTimeout(defaultExecCommandTimeout))
	defer cancel()
	err = exec.StreamWithContext(execCtx, remotecommand.StreamOptions{
		Stdout: &execOut,
		Stderr: &execErr,
		Tty:    false,
	})
	if err != nil {
		return execOut.String(), fmt.Errorf("execute command with error: %w, stderr: %s", err, execErr.String())
	}
	return execOut.String(), nil
}

// getContainerID will return the id of container from pod
func getContainerID(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, podName string) (int, *corev1.Pod) {
	pod, err := client.CoreV1().Pods(cr.Namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		log.FromContext(ctx).Error(err, "Could not get pod info", "Pod Name", podName, "Namespace", cr.Namespace)
		return -1, nil
	}

	log.FromContext(ctx).V(1).Info("Pod info retrieved successfully", "Pod Name", podName, "Namespace", cr.Namespace)

	targetContainer := -1
	for containerID, tr := range pod.Spec.Containers {
		log.FromContext(ctx).V(1).Info("Inspecting container", "Pod Name", podName, "Container ID", containerID, "Container Name", tr.Name)
		if tr.Name == cr.Name+"-leader" {
			targetContainer = containerID
			log.FromContext(ctx).V(1).Info("Leader container found", "Container ID", containerID, "Container Name", tr.Name)
			break
		}
	}

	if targetContainer == -1 {
		log.FromContext(ctx).V(1).Info("Leader container not found in pod", "Pod Name", podName)
		return -1, nil
	}

	return targetContainer, pod
}

// checkRedisNodePresence will check if the redis node exist in cluster or not
func checkRedisNodePresence(ctx context.Context, nodeList []clusterNodesResponse, nodeName string) bool {
	log.FromContext(ctx).V(1).Info("Checking if Node is in cluster", "Node", nodeName)
	for _, node := range nodeList {
		s := strings.Split(node[1], ":")
		if s[0] == nodeName {
			return true
		}
	}
	return false
}

// configureRedisClient will configure the Redis Client
func configureRedisReplicationClient(ctx context.Context, client kubernetes.Interface, cr *rrvb2.RedisReplication, podName string) *redis.Client {
	pod, err := client.CoreV1().Pods(cr.Namespace).Get(ctx, podName, metav1.GetOptions{})
	if err == nil {
		return configureRedisReplicationClientForPod(ctx, client, cr, pod)
	}

	log.FromContext(ctx).V(1).Info("Falling back to redis replication pod lookup during client configuration", "pod", podName, "error", err)
	return configureRedisReplicationClientForAddress(ctx, client, cr, RedisDetails{
		PodName:   podName,
		Namespace: cr.Namespace,
	}, "")
}

func configureRedisReplicationClientForPod(ctx context.Context, client kubernetes.Interface, cr *rrvb2.RedisReplication, pod *corev1.Pod) *redis.Client {
	return configureRedisReplicationClientForAddress(ctx, client, cr, RedisDetails{
		PodName:   pod.Name,
		Namespace: cr.Namespace,
	}, pod.Status.PodIP)
}

func configureRedisReplicationClientForAddress(ctx context.Context, client kubernetes.Interface, cr *rrvb2.RedisReplication, redisInfo RedisDetails, podIP string) *redis.Client {
	var err error
	var pass string
	if cr.Spec.KubernetesConfig.ExistingPasswordSecret != nil {
		pass, err = getRedisPassword(ctx, client, cr.Namespace, *cr.Spec.KubernetesConfig.ExistingPasswordSecret.Name, *cr.Spec.KubernetesConfig.ExistingPasswordSecret.Key)
		if err != nil {
			log.FromContext(ctx).Error(err, "Error in getting redis password")
		}
	}
	var addr string
	if cr.Spec.TLS != nil {
		// Use DNS name for TLS connections
		addr = fmt.Sprintf("%s:%d", getRedisReplicationHostname(redisInfo, cr), 6379)
	} else {
		if podIP == "" {
			podIP = getRedisServerIP(ctx, client, redisInfo)
		}
		addr = formatRedisAddress(podIP, 6379)
	}
	opts := &redis.Options{
		Addr:         addr,
		Password:     pass,
		DB:           0,
		DialTimeout:  defaultRedisClientTimeout,
		ReadTimeout:  defaultRedisClientTimeout,
		WriteTimeout: defaultRedisClientTimeout,
	}
	if cr.Spec.TLS != nil {
		opts.TLSConfig = GetRedisTLSConfig(ctx, client, cr.Namespace, cr.Spec.TLS)
	}
	return redis.NewClient(opts)
}

func formatRedisAddress(ip string, port int) string {
	if ip == "" {
		return fmt.Sprintf("%s:%d", ip, port)
	}
	format := "%s:%d"
	if net.ParseIP(ip).To4() == nil {
		format = "[%s]:%d"
	}
	return fmt.Sprintf(format, ip, port)
}

func getRedisReplicationHostname(redisInfo RedisDetails, cr *rrvb2.RedisReplication) string {
	return fmt.Sprintf("%s.%s-headless.%s.svc.%s", redisInfo.PodName, cr.Name, cr.Namespace, envs.GetServiceDNSDomain())
}

func IsRedisPodProbeable(pod *corev1.Pod) bool {
	if pod == nil || pod.Status.Phase != corev1.PodRunning || pod.Status.PodIP == "" {
		return false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// Check the Redis Server Role i.e. master, slave and sentinel
func checkRedisServerRole(ctx context.Context, redisClient *redis.Client, podName string) (string, error) {
	info, err := redisClient.Info(ctx, "Replication").Result()
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to Get the role Info of the", "redis pod", podName)
		return "", err
	}
	lines := strings.Split(info, "\r\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "role:") {
			role := strings.TrimPrefix(line, "role:")
			log.FromContext(ctx).V(1).Info("Role of the Redis Pod", "pod", podName, "role", role)
			return role, nil
		}
	}
	log.FromContext(ctx).Error(err, "Failed to find role from Info # Replication in", "redis pod", podName)
	return "", err
}

func checkRedisOffset(ctx context.Context, redisClient *redis.Client, podName string) (int64, error) {
	info, err := redisClient.Info(ctx, "Replication").Result()
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to Get the role Info of the", "redis pod", podName)
		return 0, err
	}
	lines := strings.Split(info, "\r\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "master_repl_offset:") {
			offsetStr := strings.TrimPrefix(line, "master_repl_offset:")
			offset, err := strconv.ParseInt(offsetStr, 10, 64)
			if err != nil {
				log.FromContext(ctx).Error(err, "Failed to convert master_repl_offset to int64 for", "redis pod", podName)
				return 0, err
			}
			log.FromContext(ctx).V(1).Info("Master replication offset of the Redis Pod", "pod", podName, "offset", offset)
			return offset, nil
		}
	}
	log.FromContext(ctx).Error(err, "Failed to find master_repl_offset from Info # Replication in", "redis pod", podName)
	return 0, errors.New("master_repl_offset not found")
}

// checkAttachedSlave would return redis pod name which has slave
func checkAttachedSlave(ctx context.Context, redisClient *redis.Client, podName string) int {
	info, err := redisClient.Info(ctx, "Replication").Result()
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to get the connected slaves count of the", "redis pod", podName)
		return -1 // return -1 if failed to get the connected slaves count
	}

	lines := strings.Split(info, "\r\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "connected_slaves:") {
			var connected_slaves int
			connected_slaves, err = strconv.Atoi(strings.TrimPrefix(line, "connected_slaves:"))
			if err != nil {
				log.FromContext(ctx).Error(err, "Failed to convert the connected slaves count of the", "redis pod", podName)
				return -1
			}
			log.FromContext(ctx).V(1).Info("Connected Slaves of the Redis Pod", "pod", podName, "connected_slaves", connected_slaves)
			return connected_slaves
		}
	}

	log.FromContext(ctx).Error(nil, "Failed to find connected_slaves from Info # Replication in", "redis pod", podName)
	return 0
}

func CreateMasterSlaveReplication(ctx context.Context, client kubernetes.Interface, cr *rrvb2.RedisReplication, masterPods []string, realMasterPod string) error {
	log.FromContext(ctx).V(1).Info("Redis Master Node is set to", "pod", realMasterPod)
	realMasterInfo := RedisDetails{
		PodName:   realMasterPod,
		Namespace: cr.Namespace,
	}

	var realMasterAddr string
	if cr.Spec.TLS != nil {
		// Use DNS name for TLS connections to match certificate validation
		realMasterAddr = getRedisReplicationHostname(realMasterInfo, cr)
		log.FromContext(ctx).V(1).Info("Using DNS address for TLS master replication", "masterAddr", realMasterAddr)
	} else {
		// Use IP address for non-TLS connections
		realMasterPodIP := getRedisServerIP(ctx, client, realMasterInfo)
		if realMasterPodIP == "" {
			return errors.New("CreateMasterSlaveReplication got empty master IP, refusing")
		}
		realMasterAddr = realMasterPodIP
		log.FromContext(ctx).V(1).Info("Using IP address for non-TLS master replication", "masterAddr", realMasterAddr)
	}

	for i := 0; i < len(masterPods); i++ {
		if masterPods[i] != realMasterPod {
			redisClient := configureRedisReplicationClient(ctx, client, cr, masterPods[i])
			defer redisClient.Close()
			log.FromContext(ctx).V(1).Info("Setting the", "pod", masterPods[i], "to slave of", realMasterPod, "masterAddr", realMasterAddr)
			err := redisClient.SlaveOf(ctx, realMasterAddr, "6379").Err()
			if err != nil {
				log.FromContext(ctx).Error(err, "Failed to set", "pod", masterPods[i], "to slave of", realMasterPod, "masterAddr", realMasterAddr)
				return err
			}
		}
	}

	return nil
}

func GetRedisReplicationRealMaster(ctx context.Context, client kubernetes.Interface, cr *rrvb2.RedisReplication, masterPods []string) string {
	for _, podName := range masterPods {
		redisClient := configureRedisReplicationClient(ctx, client, cr, podName)
		defer redisClient.Close()

		if checkAttachedSlave(ctx, redisClient, podName) > 0 {
			return podName
		}
	}
	return ""
}

func GetRedisReplicationBestMaster(ctx context.Context, client kubernetes.Interface, cr *rrvb2.RedisReplication, masterPods []string) string {
	var bestMasterPod string
	var bestOffset int64 = -1

	for _, podName := range masterPods {
		redisClient := configureRedisReplicationClient(ctx, client, cr, podName)
		defer redisClient.Close()

		offset, err := checkRedisOffset(ctx, redisClient, podName)
		if err != nil {
			log.FromContext(ctx).Error(err, "Failed to get replication offset for", "pod", podName)
			continue
		}

		if offset > bestOffset {
			bestOffset = offset
			bestMasterPod = podName
		}
	}

	return bestMasterPod
}

func applyDynamicConfig(ctx context.Context, redisClient *redis.Client, podName string, dynamicConfig []string) (bool, error) {
	pong, err := redisClient.Ping(ctx).Result()
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to ping Redis instance", "pod", podName)
		return false, nil
	}
	if pong != "PONG" {
		log.FromContext(ctx).V(1).Info("Redis instance not ready", "pod", podName)
		return false, nil
	}

	for _, config := range dynamicConfig {
		parts := strings.SplitN(config, " ", 2)
		if len(parts) != 2 {
			log.FromContext(ctx).Error(nil, "Invalid config format", "config", config)
			continue
		}

		if err := redisClient.ConfigSet(ctx, parts[0], parts[1]).Err(); err != nil {
			log.FromContext(ctx).Error(err, "Failed to set config",
				"key", parts[0],
				"value", parts[1],
				"pod", podName)
			return true, err
		}

		log.FromContext(ctx).V(1).Info("Successfully set config",
			"key", parts[0],
			"value", parts[1],
			"pod", podName)
	}

	return true, nil
}

// SetRedisClusterDynamicConfig applies dynamic configuration to each Redis instance in the cluster
func SetRedisClusterDynamicConfig(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) error {
	return setRedisClusterDynamicConfig(ctx, cr, func(podName string) *redis.Client {
		return configureRedisClient(ctx, client, cr, podName)
	})
}

func setRedisClusterDynamicConfig(ctx context.Context, cr *rcvb2.RedisCluster, makeClient func(podName string) *redis.Client) error {
	// Get dynamic configuration
	dynamicConfig := cr.Spec.GetRedisDynamicConfig()
	if len(dynamicConfig) == 0 {
		return nil
	}

	// Get the number of leader and follower pods
	leaderReplicas := cr.Spec.GetReplicaCounts("leader")
	followerReplicas := cr.Spec.GetReplicaCounts("follower")

	// Apply configuration to each Redis instance
	for i := 0; i < int(leaderReplicas+followerReplicas); i++ {
		var podName string
		if i < int(leaderReplicas) {
			podName = cr.Name + "-leader-" + strconv.Itoa(i)
		} else {
			podName = cr.Name + "-follower-" + strconv.Itoa(i-int(leaderReplicas))
		}

		redisClient := makeClient(podName)
		_, err := applyDynamicConfig(ctx, redisClient, podName, dynamicConfig)
		redisClient.Close()
		if err != nil {
			return err
		}
	}

	return nil
}

func SetRedisReplicationDynamicConfig(ctx context.Context, client kubernetes.Interface, cr *rrvb2.RedisReplication) error {
	return setRedisReplicationDynamicConfig(ctx, cr, func(podName string) *redis.Client {
		return configureRedisReplicationClient(ctx, client, cr, podName)
	})
}

func setRedisReplicationDynamicConfig(ctx context.Context, cr *rrvb2.RedisReplication, makeClient func(podName string) *redis.Client) error {
	dynamicConfig := cr.Spec.GetRedisDynamicConfig()
	if len(dynamicConfig) == 0 {
		return nil
	}

	replicas := cr.Spec.GetReplicationCounts("")
	for i := 0; i < int(replicas); i++ {
		podName := cr.Name + "-" + strconv.Itoa(i)

		redisClient := makeClient(podName)
		_, err := applyDynamicConfig(ctx, redisClient, podName, dynamicConfig)
		redisClient.Close()
		if err != nil {
			return err
		}
	}

	return nil
}

func SetRedisStandaloneDynamicConfig(ctx context.Context, client kubernetes.Interface, cr *rvb2.Redis) (bool, error) {
	return setRedisStandaloneDynamicConfig(ctx, cr, func(podName string) *redis.Client {
		return configureRedisStandaloneClient(ctx, client, cr, podName)
	})
}

func setRedisStandaloneDynamicConfig(ctx context.Context, cr *rvb2.Redis, makeClient func(podName string) *redis.Client) (bool, error) {
	dynamicConfig := cr.Spec.GetRedisDynamicConfig()
	if len(dynamicConfig) == 0 {
		return true, nil
	}

	podName := cr.Name + "-0"
	redisClient := makeClient(podName)
	defer redisClient.Close()

	return applyDynamicConfig(ctx, redisClient, podName, dynamicConfig)
}
