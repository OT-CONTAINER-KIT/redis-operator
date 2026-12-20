package k8sutils

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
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
	redisservice "github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/util"
	retry "github.com/avast/retry-go"
	redis "github.com/redis/go-redis/v9"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/utils/ptr"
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

type podExecFunc func(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, cmd []string, podName string) (string, error)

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
	secret := cr.Spec.KubernetesConfig.ExistingPasswordSecret
	if secret == nil {
		return []string{}, nil
	}
	passwordInEnv, err := checkRedisCLIAuthInEnv(ctx, client, cr, podName, *secret.Name, *secret.Key)
	if err != nil {
		return []string{}, fmt.Errorf("error checking pod authentication config: %w", err)
	}
	if passwordInEnv {
		return []string{}, nil
	}
	if features.Enabled(features.AvoidCommandLinePassword) {
		return []string{}, errors.New("refusing to use command-line authentication because AvoidCommandLinePassword is set")
	}
	pass, err := getRedisPassword(ctx, client, cr.Namespace, *secret.Name, *secret.Key)
	if err != nil {
		return []string{}, fmt.Errorf("error getting Redis password: %w", err)
	}
	return []string{"-a", pass}, nil
}

func executeSingleLeaderAddSlots(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, execute podExecFunc) error {
	podName := cr.Name + "-leader-0"
	flags, err := getRedisClusterAuthArgs(ctx, client, cr, podName)
	if err != nil {
		return err
	}
	flags = append(flags, getRedisTLSArgs(cr.Spec.TLS, podName)...)
	if port := ptr.Deref(cr.Spec.Port, 6379); port != 6379 {
		flags = append(flags, "-p", strconv.Itoa(port))
	}
	prefix := append([]string{"redis-cli"}, flags...)
	prefix = prefix[:len(prefix):len(prefix)]
	assign := func(args ...string) error {
		out, err := execute(ctx, client, cr, append(prefix, args...), podName)
		if err != nil {
			return err
		}
		if strings.TrimSpace(out) != "OK" {
			return fmt.Errorf("slot assignment on %s failed: %s", podName, strings.TrimSpace(out))
		}
		return nil
	}
	if cr.Spec.ClusterVersion != nil && util.IsRedisVersionAtLeastV7(*cr.Spec.ClusterVersion) {
		return assign("CLUSTER", "ADDSLOTSRANGE", "0", "16383")
	}
	const batchSize = 1000
	for start := 0; start < 16384; start += batchSize {
		args := []string{"CLUSTER", "ADDSLOTS"}
		for i := start; i < min(start+batchSize, 16384); i++ {
			args = append(args, strconv.Itoa(i))
		}
		if err := assign(args...); err != nil {
			return err
		}
	}
	return nil
}

// RepairDisconnectedNodes reconnects remembered peers from each leader's view.
// Followers provide additional views when leaders are isolated or unavailable.
func RepairDisconnectedNodes(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) error {
	pods := newClusterNodePodNamer(client, cr)
	r := disconnectedNodeRepair{pods: pods, replicated: make(map[string]bool)}
	return r.run(ctx)
}

type disconnectedNodeRepair struct {
	pods         *clusterNodePodNamer
	replicated   map[string]bool
	disconnected int
	attempted    int
	accepted     int
	peerErr      error
}

func (r *disconnectedNodeRepair) run(ctx context.Context) error {
	seen, err := r.repairFromPods(ctx, r.pods.leaders)
	if !seen || err != nil {
		followerView, followerErr := r.repairFromPods(ctx, r.pods.followers)
		if !seen && !followerView {
			return errors.Join(err, followerErr)
		}
	}
	if r.disconnected > 0 && r.accepted == 0 {
		return fmt.Errorf("no CLUSTER MEET accepted for %d disconnected peer observations (%d attempted): %w", r.disconnected, r.attempted, r.peerErr)
	}
	return r.peerErr
}

func (r *disconnectedNodeRepair) repairFromPods(ctx context.Context, names []string) (bool, error) {
	var seen bool
	var lastErr error
	for _, name := range names {
		multi, err := r.repairFrom(ctx, name)
		if err != nil {
			lastErr = err
			log.FromContext(ctx).V(1).Info("Could not read cluster nodes", "pod", name, "error", err)
			continue
		}
		seen = seen || multi
	}
	return seen, lastErr
}

func (r *disconnectedNodeRepair) repairFrom(ctx context.Context, name string) (bool, error) {
	source, err := r.pods.connect(ctx, name)
	if err != nil {
		return false, err
	}
	defer source.Close()
	nodes, err := redisservice.ClusterNodes(ctx, source)
	if err != nil || len(nodes) <= 1 {
		return false, err
	}
	for _, node := range nodes {
		if !nodeFailedOrDisconnected(node) || hasFlag(node[2], "myself") {
			continue
		}
		r.disconnected++
		if err := r.reconnect(ctx, source, node); err != nil {
			r.peerErr = err
			log.FromContext(ctx).Error(err, "Failed to reconnect cluster peer", "source", name, "nodeID", node[0])
		}
	}
	return true, nil
}

func (r *disconnectedNodeRepair) reconnect(ctx context.Context, source *redis.Client, node clusterNodesResponse) error {
	name, _, err := r.pods.resolvePod(ctx, node)
	if err != nil {
		return err
	}
	ip, err := r.pods.podIP(ctx, name)
	if err != nil {
		return err
	}
	target := r.pods.dial(ctx, ip)
	defer target.Close()
	if err := verifyClusterNodeID(ctx, target, node[0]); err != nil {
		return err
	}
	r.attempted++
	if err := source.ClusterMeet(ctx, ip, strconv.Itoa(*r.pods.cr.Spec.Port)).Err(); err != nil {
		return err
	}
	r.accepted++
	if !nodeIsOfType(node, "slave") || r.replicated[name] {
		return nil
	}
	r.replicated[name] = true
	if err := verifyClusterNodeID(ctx, target, node[0]); err != nil {
		return err
	}
	return target.ClusterReplicate(ctx, node[3]).Err()
}

func verifyClusterNodeID(ctx context.Context, client *redis.Client, expectedID string) error {
	id, err := client.ClusterMyID(ctx).Result()
	if err != nil {
		return fmt.Errorf("CLUSTER MYID for node %s: %w", expectedID, err)
	}
	if id = strings.TrimSpace(id); id != expectedID {
		return fmt.Errorf("CLUSTER MYID returned %q, expected %q", id, expectedID)
	}
	return nil
}

// RepairStaleReplication checks connected followers for broken replication
// (master_link_status != up) to a stale master address and re-issues CLUSTER REPLICATE to force
// the follower to re-resolve its master's current IP from gossip.
// This handles the scenario where a master pod restarts with a new IP:
// gossip propagates the update, but follower replication remains
// pointed at the stale address until explicitly refreshed.
//
// A broken replication link is invisible to gossip-based health checks
// (the follower still reports as "connected" in CLUSTER NODES), so this
// cannot be gated behind UnhealthyNodesInCluster. Detection requires
// asking each follower directly: one CLUSTER NODES call on leader-0 plus
// one INFO replication call per connected follower, and a CLUSTER NODES call
// on followers whose link is down. Address-based matches also require a
// matching CLUSTER MYID before reading replication state.
// Returns the number of followers that were repaired and any error.
func RepairStaleReplication(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) (int, error) {
	redisClient := configureRedisClient(ctx, client, cr, cr.Name+"-leader-0")
	defer redisClient.Close()
	namer := newClusterNodePodNamer(client, cr)
	return repairStaleReplication(ctx, redisClient, func(podName string) *redis.Client {
		return configureRedisClient(ctx, client, cr, podName)
	}, namer.resolvePod)
}

func repairStaleReplication(ctx context.Context, redisClient *redis.Client, makeClient func(podName string) *redis.Client, resolvePod func(context.Context, clusterNodesResponse) (string, bool, error)) (int, error) {
	nodes, err := redisservice.ClusterNodes(ctx, redisClient)
	if err != nil {
		return 0, err
	}
	var repaired int
	var lastError error
	for _, node := range nodes {
		if !nodeIsOfType(node, "slave") || nodeFailedOrDisconnected(node) {
			continue
		}
		podName, byAddress, err := resolvePod(ctx, node)
		if err != nil {
			lastError = err
			continue
		}
		didRepair, err := repairStaleFollower(ctx, makeClient(podName), node, podName, byAddress)
		if err != nil {
			lastError = err
			log.FromContext(ctx).Error(err, "Failed to repair follower replication", "Follower", podName, "MasterNodeID", node[3])
			continue
		}
		if didRepair {
			repaired++
		}
	}
	return repaired, lastError
}

func repairStaleFollower(ctx context.Context, follower *redis.Client, node clusterNodesResponse, podName string, byAddress bool) (bool, error) {
	defer follower.Close()
	if byAddress {
		if err := verifyClusterNodeID(ctx, follower, node[0]); err != nil {
			return false, err
		}
	}
	info, err := follower.Info(ctx, "replication").Result()
	if err != nil {
		return false, err
	}
	if replicationLinkUp(info) {
		return false, nil
	}
	logger := log.FromContext(ctx).WithValues("Follower", podName, "MasterNodeID", node[3])
	if replicationSyncInProgress(info) {
		logger.V(1).Info("Follower is performing a full resync, not re-issuing CLUSTER REPLICATE")
		return false, nil
	}
	stale, err := followerTargetsStaleMaster(ctx, follower, info, node[3])
	if err != nil {
		return false, err
	}
	if !stale {
		logger.V(1).Info("Follower does not target a stale master address, not re-issuing CLUSTER REPLICATE")
		return false, nil
	}
	if byAddress {
		if err := verifyClusterNodeID(ctx, follower, node[0]); err != nil {
			return false, err
		}
	}
	logger.Info("Follower replication link is down, re-issuing CLUSTER REPLICATE")
	err = follower.ClusterReplicate(ctx, node[3]).Err()
	return err == nil, err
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

func replicationSyncInProgress(info string) bool {
	for _, line := range strings.Split(info, "\r\n") {
		if strings.HasPrefix(line, "master_sync_in_progress:") {
			return strings.TrimPrefix(line, "master_sync_in_progress:") == "1"
		}
	}
	return false
}

func followerTargetsStaleMaster(ctx context.Context, follower *redis.Client, info, masterID string) (bool, error) {
	nodes, err := redisservice.ReadClusterNodes(ctx, follower)
	if err != nil {
		return false, err
	}
	self, err := redisservice.SelfClusterNode(nodes)
	if err != nil {
		return false, err
	}
	if !self.IsReplica() || self.MasterID != masterID {
		return false, nil
	}
	master, found := lo.Find(nodes, func(node redisservice.ClusterNode) bool {
		return node.ID == masterID
	})
	if !found || !master.IsMaster() {
		return false, nil
	}
	address, err := parseClusterNodeAddress(clusterNodesResponse{master.ID, master.Address})
	if err != nil || address.ip == "" {
		return false, nil
	}
	replication := redisservice.ParseClusterInfo(info)
	return replication["master_host"] != address.ip || replication["master_port"] != address.port, nil
}

type clusterNodeAddress struct {
	ip       string
	port     string
	hostname string
}

func parseClusterNodeAddress(node clusterNodesResponse) (clusterNodeAddress, error) {
	if len(node) < 2 {
		return clusterNodeAddress{}, fmt.Errorf("cluster node entry has %d fields, want at least 2", len(node))
	}

	var address clusterNodeAddress
	field := node[1]
	if ipPort, rest, found := strings.Cut(field, ","); found {
		field = ipPort
		address.hostname, _, _ = strings.Cut(rest, ",")
	}
	field, _, _ = strings.Cut(field, "@")

	separator := strings.LastIndex(field, ":")
	if separator < 0 {
		return clusterNodeAddress{}, fmt.Errorf("cluster node address %q has no port", node[1])
	}
	address.ip, address.port = field[:separator], field[separator+1:]
	return address, nil
}

func clusterPodNames(cr *rcvb2.RedisCluster, role string) []string {
	return ordinalPodNames(cr.Name+"-"+role, cr.Spec.GetReplicaCounts(role))
}

func ordinalPodNames(prefix string, count int32) []string {
	names := make([]string, 0, count)
	for i := range count {
		names = append(names, fmt.Sprintf("%s-%d", prefix, i))
	}
	return names
}

type clusterNodePodNamer struct {
	*clusterPods
	byAddr   map[string]string
	byNodeID map[string]string
	indexErr error
}

type clusterPods struct {
	client                    kubernetes.Interface
	cr                        *rcvb2.RedisCluster
	leaders, followers, names []string
	dial                      func(context.Context, string) *redis.Client
	pods                      map[string]*corev1.Pod
}

func newClusterNodePodNamer(client kubernetes.Interface, cr *rcvb2.RedisCluster) *clusterNodePodNamer {
	return &clusterNodePodNamer{clusterPods: newClusterPods(client, cr)}
}

func newClusterPods(client kubernetes.Interface, cr *rcvb2.RedisCluster) *clusterPods {
	leaders, followers := clusterPodNames(cr, "leader"), clusterPodNames(cr, "follower")
	return &clusterPods{
		client: client, cr: cr, pods: make(map[string]*corev1.Pod),
		leaders: leaders, followers: followers, names: slices.Concat(leaders, followers),
		dial: func(ctx context.Context, ip string) *redis.Client {
			return configureRedisClientForIP(ctx, client, cr, ip)
		},
	}
}

func (n *clusterPods) pod(ctx context.Context, name string) (*corev1.Pod, error) {
	if pod, ok := n.pods[name]; ok {
		return pod, nil
	}
	pod, err := n.client.CoreV1().Pods(n.cr.Namespace).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		pod = nil
	case err != nil:
		return nil, err
	case !isClusterMemberPod(pod):
		pod = nil
	}
	n.pods[name] = pod
	return pod, nil
}

func isClusterMemberPod(pod *corev1.Pod) bool {
	owner := metav1.GetControllerOf(pod)
	if owner == nil {
		return pod.UID == ""
	}
	return owner.Kind == "StatefulSet" && owner.Name == pod.Name[:strings.LastIndexByte(pod.Name, '-')]
}

func (n *clusterPods) podIP(ctx context.Context, name string) (string, error) {
	pod, err := n.pod(ctx, name)
	if err != nil {
		return "", err
	}
	if pod == nil || pod.Status.PodIP == "" {
		return "", fmt.Errorf("failed to get IP for pod %s", name)
	}
	return pod.Status.PodIP, nil
}

func (n *clusterPods) connect(ctx context.Context, name string) (*redis.Client, error) {
	ip, err := n.podIP(ctx, name)
	if err != nil {
		return nil, err
	}
	return n.dial(ctx, ip), nil
}

func (n *clusterPods) nodes(ctx context.Context, name string) ([]clusterNodesResponse, error) {
	client, err := n.connect(ctx, name)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	return redisservice.ClusterNodes(ctx, client)
}

func (n *clusterNodePodNamer) resolvePod(ctx context.Context, node clusterNodesResponse) (string, bool, error) {
	name, fallback, err := n.matchPod(ctx, node)
	if err == nil && name == "" {
		return "", false, fmt.Errorf("no pod of redis cluster %s/%s announces address %q or has node ID %s", n.cr.Namespace, n.cr.Name, node[1], node[0])
	}
	return name, fallback, err
}

func (n *clusterNodePodNamer) matchPod(ctx context.Context, node clusterNodesResponse) (string, bool, error) {
	address, err := parseClusterNodeAddress(node)
	if err != nil {
		return "", false, err
	}
	name, _, _ := strings.Cut(address.hostname, ".")
	if slices.Contains(n.names, name) {
		return name, false, nil
	}
	if n.byAddr == nil && n.indexErr == nil {
		n.byAddr, n.indexErr = n.buildAddressIndex(ctx)
	}
	if n.indexErr != nil {
		return "", false, n.indexErr
	}
	key := address.ip
	if n.cr.Spec.KubernetesConfig.GetServiceType() == "NodePort" {
		key = address.port
	}
	if name, ok := n.byAddr[key]; ok {
		return name, true, nil
	}
	if n.byNodeID == nil {
		n.byNodeID = n.buildNodeIDIndex(ctx)
	}
	if name, ok := n.byNodeID[node[0]]; ok {
		return name, true, nil
	}
	return "", false, nil
}

func (n *clusterNodePodNamer) buildNodeIDIndex(ctx context.Context) map[string]string {
	byID := make(map[string]string)
	for _, name := range n.names {
		pod, err := n.pod(ctx, name)
		if err != nil || !IsRedisPodProbeable(pod) {
			continue
		}
		client := n.dial(ctx, pod.Status.PodIP)
		id, err := client.ClusterMyID(ctx).Result()
		_ = client.Close()
		if err == nil {
			byID[strings.TrimSpace(id)] = name
		}
	}
	return byID
}

func (n *clusterNodePodNamer) buildAddressIndex(ctx context.Context) (map[string]string, error) {
	nodePort := n.cr.Spec.KubernetesConfig.GetServiceType() == "NodePort"
	byAddr := make(map[string]string)
	for _, name := range n.names {
		address, err := n.announcedAddressOf(ctx, name, nodePort)
		if err != nil {
			return nil, err
		}
		if address != "" {
			byAddr[address] = name
		}
	}
	return byAddr, nil
}

func (n *clusterNodePodNamer) announcedAddressOf(ctx context.Context, podName string, nodePort bool) (string, error) {
	if nodePort {
		svc, err := getService(ctx, n.client, n.cr.Namespace, podName)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return "", nil
			}
			return "", err
		}
		clientPort, found := lo.Find(svc.Spec.Ports, func(port corev1.ServicePort) bool {
			return port.Name == redisClientPortName
		})
		if !found || clientPort.NodePort == 0 {
			return "", nil
		}
		return strconv.Itoa(int(clientPort.NodePort)), nil
	}

	pod, err := n.pod(ctx, podName)
	if err != nil || pod == nil {
		return "", err
	}
	return pod.Status.PodIP, nil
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
func ExecuteRedisClusterCommand(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) error {
	podName := cr.Name + "-leader-0"
	if cr.Spec.GetReplicaCounts("leader") == 1 {
		leader := configureRedisClient(ctx, client, cr, podName)
		defer leader.Close()
		return bootstrapSingleLeader(ctx, client, cr, leader, executeCommand1)
	}
	cmd := CreateMultipleLeaderRedisCommand(ctx, client, cr)
	authArgs, err := getRedisClusterAuthArgs(ctx, client, cr, podName)
	if err != nil {
		return err
	}
	cmd.AddFlag(authArgs...)
	cmd.AddFlag(getRedisTLSArgs(cr.Spec.TLS, podName)...)
	_, err = executeCommand1(ctx, client, cr, cmd.Args(), podName)
	return err
}

func bootstrapSingleLeader(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, leader *redis.Client, execute podExecFunc) error {
	if err := redisservice.ResetIsolatedClusterMaster(ctx, leader); err != nil {
		return fmt.Errorf("bootstrapping %s-leader-0: %w", cr.Name, err)
	}
	return executeSingleLeaderAddSlots(ctx, client, cr, execute)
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

// ExecuteRedisReplicationCommand joins each missing follower to the cluster.
func ExecuteRedisReplicationCommand(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) error {
	pods := newClusterNodePodNamer(client, cr)
	return pods.joinFollowers(ctx, pods.leaders, pods.followers)
}

func (pods *clusterNodePodNamer) joinFollowers(ctx context.Context, leaders, followers []string) error {
	if len(leaders) == 0 {
		return errors.New("cannot join followers without a leader")
	}
	nodes, err := pods.nodes(ctx, leaders[0])
	if err != nil {
		return err
	}
	for followerIdx, name := range followers {
		present, err := pods.isPodInClusterNodes(ctx, nodes, name)
		if err != nil {
			return err
		}
		if present {
			continue
		}
		leader := RedisDetails{PodName: leaders[followerIdx%len(leaders)], Namespace: pods.cr.Namespace}
		follower := RedisDetails{PodName: name, Namespace: pods.cr.Namespace}
		cmd := createRedisReplicationCommand(ctx, pods.client, pods.cr, leader, follower)
		if err := clusterCLIResult(executeCommand1(ctx, pods.client, pods.cr, cmd, leader.PodName)); err != nil {
			return fmt.Errorf("adding follower %s: %w", name, err)
		}
	}
	return nil
}

type clusterNodesResponse = []string

// CheckRedisNodeCount will check the count of redis nodes known to the cluster
// (including failed/disconnected ones). This is used by the controller to
// decide whether the cluster topology exists at all. For detecting unhealthy
// nodes that need repair, use UnhealthyNodesInCluster instead.
func CheckRedisNodeCount(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, nodeType string) (int32, error) {
	leader := cr.Name + "-leader-0"
	var redisNodeType string
	clusterNodes, err := newClusterPods(client, cr).nodes(ctx, leader)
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

// ProbeExistingClusterTopology reports whether a pod remembers peers or assigned slots.
// Without such evidence, every leader must confirm it is fresh before bootstrap.
func ProbeExistingClusterTopology(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) (bool, error) {
	return newClusterPods(client, cr).probeExistingTopology(ctx)
}

func (n *clusterPods) probeExistingTopology(ctx context.Context) (bool, error) {
	var leaderErr error
	for _, name := range n.names {
		remembered, err := n.podHasTopology(ctx, name)
		if remembered {
			return true, nil
		}
		if err != nil && slices.Contains(n.leaders, name) {
			leaderErr = fmt.Errorf("probing cluster topology on %s: %w", name, err)
		}
	}
	return false, leaderErr
}

func (n *clusterPods) podHasTopology(ctx context.Context, name string) (bool, error) {
	client, err := n.connect(ctx, name)
	if err != nil {
		return false, err
	}
	defer client.Close()
	return redisservice.HasClusterTopology(ctx, client)
}

// RedisClusterStatusHealth requires a successful cluster check and cluster_state:ok on every leader.
func RedisClusterStatusHealth(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) bool {
	pods := newClusterPods(client, cr)
	return pods.statusHealth(ctx, func(name string) error {
		return retry.Do(func() error {
			return checkClusterHealth(ctx, client, cr, name)
		}, retry.Attempts(3), retry.Delay(500*time.Millisecond), retry.DelayType(retry.BackOffDelay), retry.Context(ctx))
	})
}

func (n *clusterPods) statusHealth(ctx context.Context, check func(string) error) bool {
	for _, name := range n.leaders {
		if err := check(name); err != nil {
			log.FromContext(ctx).V(1).Info("Cluster check failed", "pod", name, "error", err)
			continue
		}
		for _, leader := range n.leaders {
			if err := n.checkLeaderState(ctx, leader); err != nil {
				log.FromContext(ctx).V(1).Info("Leader has not converged", "pod", leader, "error", err)
				return false
			}
		}
		return true
	}
	return false
}

func (n *clusterPods) checkLeaderState(ctx context.Context, name string) error {
	client, err := n.connect(ctx, name)
	if err != nil {
		return err
	}
	defer client.Close()
	return redisservice.CheckClusterState(ctx, client)
}

// CheckRedisClusterHealth inspects CLUSTER INFO directly on every leader pod.
// It returns (true, nil) when all leaders report a healthy cluster, (false, nil)
// when any leader confirms an unhealthy cluster state or slot loss, and
// (false, err) when observation failed without confirmed degradation.
func CheckRedisClusterHealth(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) (bool, error) {
	return newClusterPods(client, cr).clusterHealth(ctx)
}

func (n *clusterPods) clusterHealth(ctx context.Context) (bool, error) {
	var obsErr error
	for _, leader := range n.leaders {
		err := n.checkLeaderHealth(ctx, leader)
		if err == nil {
			continue
		}
		if errors.Is(err, redisservice.ErrClusterUnhealthy) {
			log.FromContext(ctx).V(1).Info("Cluster health check reported unhealthy leader", "pod", leader, "error", err)
			return false, nil
		}
		log.FromContext(ctx).V(1).Info("Could not observe cluster health", "pod", leader, "error", err)
		obsErr = fmt.Errorf("checking cluster health on %s: %w", leader, err)
	}
	if obsErr != nil {
		return false, obsErr
	}
	return true, nil
}

func (n *clusterPods) checkLeaderHealth(ctx context.Context, name string) error {
	client, err := n.connect(ctx, name)
	if err != nil {
		return err
	}
	defer client.Close()
	return redisservice.CheckClusterHealth(ctx, client)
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

// UnhealthyNodesInCluster counts distinct nodes reported as failed or disconnected by any leader.
func UnhealthyNodesInCluster(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) (int, error) {
	return newClusterPods(client, cr).unhealthyNodes(ctx)
}

func (n *clusterPods) unhealthyNodes(ctx context.Context) (int, error) {
	unhealthy := make(map[string]bool)
	var lastErr error
	for _, name := range n.leaders {
		nodes, err := n.nodes(ctx, name)
		if err != nil {
			lastErr = fmt.Errorf("reading cluster nodes from %s: %w", name, err)
			continue
		}
		for _, node := range nodes {
			if nodeFailedOrDisconnected(node) {
				unhealthy[node[0]] = true
			}
		}
	}
	return len(unhealthy), lastErr
}

func nodeIsOfType(node clusterNodesResponse, nodeType string) bool {
	return strings.Contains(node[2], nodeType)
}

func nodeFailedOrDisconnected(node clusterNodesResponse) bool {
	return strings.Contains(node[2], "fail") || strings.Contains(node[7], "disconnected")
}

func configureRedisClient(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, podName string) *redis.Client {
	redisInfo := RedisDetails{
		PodName:   podName,
		Namespace: cr.Namespace,
	}
	return configureRedisClientForIP(ctx, client, cr, getRedisServerIP(ctx, client, redisInfo))
}

func configureRedisClientForIP(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster, ip string) *redis.Client {
	var err error
	var pass string
	if cr.Spec.KubernetesConfig.ExistingPasswordSecret != nil {
		pass, err = getRedisPassword(ctx, client, cr.Namespace, *cr.Spec.KubernetesConfig.ExistingPasswordSecret.Name, *cr.Spec.KubernetesConfig.ExistingPasswordSecret.Key)
		if err != nil {
			log.FromContext(ctx).Error(err, "Error in getting redis password")
		}
	}
	opts := &redis.Options{
		Addr:         formatRedisAddress(ip, *cr.Spec.Port),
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
		return "", fmt.Errorf("could not find leader container in pod %s", podName)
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

func redisReplicationMasterAddress(ctx context.Context, client kubernetes.Interface, cr *rrvb2.RedisReplication, realMasterInfo RedisDetails, linkByHostname bool) (string, error) {
	if cr.Spec.TLS != nil || linkByHostname {
		return getRedisReplicationHostname(realMasterInfo, cr), nil
	}
	realMasterPodIP := getRedisServerIP(ctx, client, realMasterInfo)
	if realMasterPodIP == "" {
		return "", errors.New("CreateMasterSlaveReplication got empty master IP, refusing")
	}
	return realMasterPodIP, nil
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

func checkAttachedSlave(ctx context.Context, redisClient *redis.Client, podName string) int {
	info, err := redisClient.Info(ctx, "Replication").Result()
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to get the connected slaves count of the", "redis pod", podName)
		return -1
	}

	lines := strings.Split(info, "\r\n")
	for _, line := range lines {
		value, found := strings.CutPrefix(line, "connected_slaves:")
		if !found {
			continue
		}
		connected, err := strconv.Atoi(value)
		if err != nil || connected < 0 {
			log.FromContext(ctx).Error(err, "Invalid connected_slaves count", "pod", podName, "value", value)
			return -1
		}
		log.FromContext(ctx).V(1).Info("Connected Slaves of the Redis Pod", "pod", podName, "connected_slaves", connected)
		return connected
	}

	log.FromContext(ctx).Error(nil, "Failed to find connected_slaves from Info # Replication in", "redis pod", podName)
	return -1
}

// CreateMasterSlaveReplication links each target pod other than realMasterPod to the master.
func CreateMasterSlaveReplication(ctx context.Context, client kubernetes.Interface, cr *rrvb2.RedisReplication, masterPods []string, realMasterPod string, linkByHostname bool) error {
	return createMasterSlaveReplication(ctx, client, cr, masterPods, realMasterPod, linkByHostname, func(podName string) *redis.Client {
		return configureRedisReplicationClient(ctx, client, cr, podName)
	})
}

func createMasterSlaveReplication(ctx context.Context, client kubernetes.Interface, cr *rrvb2.RedisReplication, masterPods []string, realMasterPod string, linkByHostname bool, makeClient func(podName string) *redis.Client) error {
	log.FromContext(ctx).V(1).Info("Redis Master Node is set to", "pod", realMasterPod)
	realMasterInfo := RedisDetails{
		PodName:   realMasterPod,
		Namespace: cr.Namespace,
	}

	realMasterAddr, err := redisReplicationMasterAddress(ctx, client, cr, realMasterInfo, linkByHostname)
	if err != nil {
		return err
	}
	log.FromContext(ctx).V(1).Info("Linking replicas to the master", "masterAddr", realMasterAddr, "hostname", linkByHostname || cr.Spec.TLS != nil)

	for i := 0; i < len(masterPods); i++ {
		if masterPods[i] != realMasterPod {
			redisClient := makeClient(masterPods[i])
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

// GetRedisReplicationAttachedSlaves returns the pod's connected replica count, or -1 on error.
func GetRedisReplicationAttachedSlaves(ctx context.Context, client kubernetes.Interface, cr *rrvb2.RedisReplication, podName string) int {
	redisClient := configureRedisReplicationClient(ctx, client, cr, podName)
	defer redisClient.Close()
	return checkAttachedSlave(ctx, redisClient, podName)
}

func GetRedisReplicationRealMaster(ctx context.Context, client kubernetes.Interface, cr *rrvb2.RedisReplication, masterPods []string) string {
	for _, podName := range masterPods {
		if GetRedisReplicationAttachedSlaves(ctx, client, cr, podName) > 0 {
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
