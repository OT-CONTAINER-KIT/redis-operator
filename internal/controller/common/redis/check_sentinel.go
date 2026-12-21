package redis

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	rsvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redissentinel/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

var (
	ErrElectedMasterUnverified = errors.New("could not verify the master elected by Sentinel")
	ErrSentinelUnconverged     = errors.New("waiting for Sentinel failover or consensus")
	ErrSentinelLookup          = errors.New("could not load Sentinel voters")
)

// PodsOfStatefulSet lists pods matching the StatefulSet selector and controller UID.
func PodsOfStatefulSet(ctx context.Context, k8s kubernetes.Interface, namespace, name string) ([]corev1.Pod, error) {
	sts, err := k8s.AppsV1().StatefulSets(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return ownedPods(ctx, k8s, sts)
}

func ownedPods(ctx context.Context, k8s kubernetes.Interface, sts *appsv1.StatefulSet) ([]corev1.Pod, error) {
	selector, err := metav1.LabelSelectorAsSelector(sts.Spec.Selector)
	if err != nil {
		return nil, err
	}
	pods, err := k8s.CoreV1().Pods(sts.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return nil, err
	}
	var owned []corev1.Pod
	for _, pod := range pods.Items {
		if !k8sutils.IsStatefulSetPod(&pod, sts) {
			continue
		}
		owned = append(owned, pod)
	}
	return owned, nil
}

// SentinelVoters describes how to reach the Sentinels monitoring one master group.
type SentinelVoters struct {
	Pods         []corev1.Pod
	ExpectedSize int
	Group        string
	Password     string
	TLS          *tls.Config
	Namespace    string
	standalone   bool
}

func StandaloneSentinelVoters(ctx context.Context, k8s kubernetes.Interface, rs *rsvb2.RedisSentinel) (*SentinelVoters, error) {
	password, err := GetPassword(ctx, k8s, rs.Namespace, rs.Spec.KubernetesConfig.ExistingPasswordSecret)
	if err != nil {
		return nil, err
	}
	cfg, err := k8sutils.LoadRedisTLSConfig(ctx, k8s, rs.Namespace, rs.Spec.TLS)
	if err != nil {
		return nil, err
	}
	pods, err := PodsOfStatefulSet(ctx, k8s, rs.Namespace, rs.GetStatefulSetName())
	if err != nil {
		return nil, err
	}
	return &SentinelVoters{
		Pods:         pods,
		ExpectedSize: int(ptr.Deref(rs.Spec.Size, 1)),
		Group:        rs.Spec.RedisSentinelConfig.MasterGroupName,
		Password:     password,
		TLS:          cfg,
		Namespace:    rs.Namespace,
		standalone:   true,
	}, nil
}

type SentinelObservation struct {
	FailoverInProgress bool
	Incomplete         bool
	Monitored          int
	Uninitialized      int
	UnreachablePods    []string
	Reports            []map[string]string
	ElectedHost        string
	agreedHost         string
	// missingVoters records that fewer Sentinel pods exist than the spec asks for.
	missingVoters bool
	// unobservedVoters records that an existing Sentinel pod could not be read.
	unobservedVoters bool
	// TrackedReplicas records membership for each owned Redis pod in a completed replica lookup.
	TrackedReplicas map[string]bool
}

// InitializingHost returns the unanimous monitored address when uninitialized voters
// can join the group but the existing voters cannot yet elect a master.
func (obs *SentinelObservation) InitializingHost() string {
	if obs == nil || obs.ElectedHost != "" || obs.Incomplete || obs.FailoverInProgress || obs.Uninitialized == 0 {
		return ""
	}
	return obs.agreedHost
}

// joiningHost returns the address every configured Sentinel monitors when the
// only reason the observation is incomplete is Sentinel pods that do not exist
// yet. An OrderedReady StatefulSet creates the next Sentinel only once the
// previous one is Ready, and a Sentinel that still monitors the bootstrap
// address may not be Ready, so these Sentinels must be configured before the
// missing ones exist. Every existing pod must have been read, at least one must
// monitor a master, all of them must agree and none may be failing over.
func (obs *SentinelObservation) joiningHost() string {
	if obs == nil || !obs.missingVoters || obs.unobservedVoters || obs.FailoverInProgress ||
		obs.Monitored == 0 || obs.Uninitialized == 0 {
		return ""
	}
	return obs.agreedHost
}

// Pending reports whether Sentinel is failing over or its monitoring view cannot settle an election.
func (obs *SentinelObservation) Pending() bool {
	return obs != nil && (obs.FailoverInProgress || (obs.Monitored > 0 && obs.ElectedHost == "" && obs.InitializingHost() == ""))
}

// ElectionDisputed reports whether any monitoring voter still has a different host or epoch.
func (obs *SentinelObservation) ElectionDisputed() bool {
	return obs.ElectedHost != "" && obs.agreedHost == ""
}

// ObserveSentinels reads each probeable voter once. Only votes from the newest
// observed configuration epoch can establish a majority.
func ObserveSentinels(ctx context.Context, client redis.Client, voters *SentinelVoters, candidates []corev1.Pod, readReplicas bool) (SentinelObservation, error) {
	obs, monitors, err := voters.observeElection(ctx, client, candidates)
	if err != nil || !readReplicas || obs.ElectedHost == "" || obs.Pending() || obs.Incomplete {
		return obs, err
	}
	if obs.ElectionDisputed() {
		return obs, ErrSentinelUnconverged
	}
	obs.TrackedReplicas, err = trackedReplicaPods(ctx, monitors, voters.Group, candidates)
	return obs, err
}

func (voters *SentinelVoters) observeElection(ctx context.Context, client redis.Client, candidates []corev1.Pod) (SentinelObservation, []redis.Service, error) {
	var obs SentinelObservation
	obs.missingVoters = len(voters.Pods) < voters.ExpectedSize
	obs.Incomplete = obs.missingVoters
	var monitors []redis.Service
	probeable := 0
	var maxEpoch uint64
	votes := make(map[string]int)
	aliases := podAddressAliases(candidates)
	for _, pod := range voters.Pods {
		if !voters.canQuery(&pod) {
			obs.Incomplete = true
			obs.unobservedVoters = true
			continue
		}
		probeable++
		svc := voters.connect(client, pod)
		fields, err := svc.SentinelMaster(ctx, voters.Group)
		if err != nil {
			if ctx.Err() != nil {
				return obs, nil, ctx.Err()
			}
			log.FromContext(ctx).V(1).Info("could not read sentinel master", "pod", pod.Name, "error", err)
			obs.Incomplete = true
			obs.unobservedVoters = true
			obs.UnreachablePods = append(obs.UnreachablePods, pod.Name)
			continue
		}
		if redis.SentinelFailoverInProgress(fields) {
			obs.FailoverInProgress = true
		}
		if fields == nil || isPlaceholderAddress(fields["ip"]) {
			obs.Uninitialized++
			continue
		}
		monitors = append(monitors, svc)
		maxEpoch = obs.countVote(fields, maxEpoch, votes, aliases)
	}
	quorum := max(1, voters.ExpectedSize, probeable)/2 + 1
	obs.finishElection(votes, quorum)
	return obs, monitors, ctx.Err()
}

func trackedReplicaPods(ctx context.Context, monitors []redis.Service, group string, candidates []corev1.Pod) (map[string]bool, error) {
	endpoints := make(map[string]bool)
	for _, monitor := range monitors {
		replicas, err := monitor.SentinelReplicas(ctx, group)
		if err != nil {
			return nil, fmt.Errorf("read replicas of Sentinel group %s: %w", group, err)
		}
		for _, endpoint := range replicas {
			endpoints[endpoint] = true
		}
	}
	tracked := make(map[string]bool, len(candidates))
	for _, pod := range candidates {
		tracked[pod.Name] = slices.ContainsFunc(podAliases(pod.Namespace, &pod), func(alias string) bool {
			return endpoints[net.JoinHostPort(addressHost(alias), "6379")]
		})
	}
	return tracked, ctx.Err()
}

func (obs *SentinelObservation) finishElection(votes map[string]int, quorum int) {
	for host, count := range votes {
		if count == obs.Monitored {
			obs.agreedHost = host
		}
		if count >= quorum {
			obs.ElectedHost = host
		}
	}
}

func isSentinelReachable(pod *corev1.Pod) bool {
	return pod != nil && pod.Status.Phase == corev1.PodRunning && pod.Status.PodIP != "" && pod.DeletionTimestamp == nil
}

func (v *SentinelVoters) canQuery(pod *corev1.Pod) bool {
	if v.standalone {
		return isSentinelReachable(pod)
	}
	return k8sutils.IsRedisPodProbeable(pod)
}

func (v *SentinelVoters) connect(client redis.Client, pod corev1.Pod) redis.Service {
	conn := &redis.ConnectionInfo{Host: pod.Status.PodIP, Port: "26379", Password: v.Password, TLSConfig: v.TLS}
	if v.standalone && v.TLS != nil {
		ns := pod.Namespace
		if ns == "" {
			ns = v.Namespace
		}
		configureSentinelPodTLS(conn, &pod, podHostname(ns, pod.Name))
	}
	return client.Connect(conn)
}

func (obs *SentinelObservation) countVote(fields map[string]string, maxEpoch uint64, votes map[string]int, aliases map[string]string) uint64 {
	obs.Monitored++
	obs.Reports = append(obs.Reports, fields)
	epoch, err := strconv.ParseUint(fields["config-epoch"], 10, 64)
	if err != nil {
		obs.Incomplete = true
		obs.unobservedVoters = true
		return maxEpoch
	}
	if epoch < maxEpoch {
		return maxEpoch
	}
	if epoch > maxEpoch {
		clear(votes)
	}
	if host := addressHost(fields["ip"]); host != "" {
		if canonical, ok := aliases[host]; ok {
			host = canonical
		}
		votes[host]++
	}
	return epoch
}

func podAddressAliases(pods []corev1.Pod) map[string]string {
	aliases := make(map[string]string, len(pods))
	for _, pod := range pods {
		if ip := addressHost(pod.Status.PodIP); ip != "" {
			for _, alias := range podAliases(pod.Namespace, &pod) {
				aliases[addressHost(alias)] = ip
			}
		}
	}
	return aliases
}

func isPlaceholderAddress(raw string) bool {
	addr, err := netip.ParseAddr(addressHost(raw))
	return err == nil && addr.IsUnspecified()
}

func addressHost(raw string) string {
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	}
	return redis.NormalizeHost(strings.Trim(raw, "[]"))
}

func podAliases(namespace string, pod *corev1.Pod) []string {
	var aliases []string
	if pod.Name != "" {
		aliases = append(aliases, podHostname(namespace, pod.Name))
	}
	if pod.Status.PodIP != "" {
		aliases = append(aliases, pod.Status.PodIP)
	}
	for _, addr := range pod.Status.PodIPs {
		if addr.IP != "" && !slices.Contains(aliases, addr.IP) {
			aliases = append(aliases, addr.IP)
		}
	}
	return aliases
}

// SentinelMasterConnection describes the address to monitor and all equivalent pod addresses.
func SentinelMasterConnection(namespace string, pod *corev1.Pod, resolveHostnames string) *redis.ConnectionInfo {
	if pod.Namespace != "" {
		namespace = pod.Namespace
	}
	host := pod.Status.PodIP
	if resolveHostnames == "yes" {
		host = podHostname(namespace, pod.Name)
	}
	return &redis.ConnectionInfo{Host: host, Port: "6379", Aliases: podAliases(namespace, pod)}
}

// SentinelHostMatchesPod compares a reported master address with all addresses of the pod.
func SentinelHostMatchesPod(host, namespace string, pod *corev1.Pod) bool {
	conn := redis.ConnectionInfo{Aliases: podAliases(namespace, pod)}
	return conn.MatchesHost(addressHost(host))
}

func (c *checker) SentinelsMonitoring(ctx context.Context, rs *rsvb2.RedisSentinel, master corev1.Pod) (configured, expected int, err error) {
	expected = int(ptr.Deref(rs.Spec.Size, 1))
	if rs.Spec.RedisSentinelConfig == nil {
		return 0, expected, nil
	}
	ns := master.Namespace
	if ns == "" {
		ns = rs.Namespace
	}
	err = forEachSentinel(ctx, c.k8s, c.redis, rs, func(sentinel redis.Service) error {
		fields, err := sentinel.SentinelMaster(ctx, rs.Spec.RedisSentinelConfig.MasterGroupName)
		if err != nil {
			return err
		}
		port := fields["port"]
		if (port == "" || port == "6379") && SentinelHostMatchesPod(fields["ip"], ns, &master) {
			configured++
		}
		return nil
	})
	return configured, expected, err
}

// GetSentinelElectedMaster verifies the monitored pod or permits Redis role discovery
// when the group is uninitialized or its elected address is demonstrably stale.
func (c *checker) GetSentinelElectedMaster(ctx context.Context, rs *rsvb2.RedisSentinel, rr *rrvb2.RedisReplication) (corev1.Pod, error) {
	if rs.Spec.RedisSentinelConfig == nil {
		return corev1.Pod{}, nil
	}
	voters, err := StandaloneSentinelVoters(ctx, c.k8s, rs)
	if err != nil {
		return corev1.Pod{}, fmt.Errorf("%w: %w", ErrSentinelLookup, err)
	}
	pods, err := PodsOfStatefulSet(ctx, c.k8s, rr.Namespace, rr.GetStatefulSetName())
	if err != nil {
		return corev1.Pod{}, fmt.Errorf("%w: %w", ErrElectedMasterUnverified, err)
	}
	obs, err := ObserveSentinels(ctx, c.redis, voters, pods, false)
	if err != nil {
		return corev1.Pod{}, fmt.Errorf("%w: %w", ErrSentinelLookup, err)
	}
	if host := obs.joiningHost(); host != "" {
		return c.verifyJoiningMaster(ctx, rr, pods, host)
	}
	master, err := c.masterFromObservation(ctx, rr, pods, &obs)
	if err != nil || master.Name != "" || !obs.knowsReplica() {
		return master, err
	}
	return c.masterUnlessLeftToFailover(ctx, rr, pods)
}

func (c *checker) masterFromObservation(ctx context.Context, rr *rrvb2.RedisReplication, pods []corev1.Pod, obs *SentinelObservation) (corev1.Pod, error) {
	if obs.Pending() || (obs.Incomplete && (obs.Monitored > 0 || obs.Uninitialized == 0)) {
		return corev1.Pod{}, ErrSentinelUnconverged
	}
	host := obs.ElectedHost
	if host == "" {
		host = obs.InitializingHost()
	}
	if host == "" {
		return corev1.Pod{}, nil
	}
	pod, err := c.verifyElectedMaster(ctx, rr, pods, host)
	if err != nil {
		return corev1.Pod{}, fmt.Errorf("%w (%s): %w", ErrElectedMasterUnverified, host, err)
	}
	if obs.ElectedHost == "" && pod.Name == "" {
		return corev1.Pod{}, ErrElectedMasterUnverified
	}
	return pod, nil
}

// masterUnlessLeftToFailover is asked when the Sentinels name no verified
// master but still know a replica. A sole master
// that restarted without its data is then left alone: pointing the Sentinels at
// it would make them forget the replicas they are about to fail over to.
func (c *checker) masterUnlessLeftToFailover(ctx context.Context, rr *rrvb2.RedisReplication, pods []corev1.Pod) (corev1.Pod, error) {
	master, sole, err := c.replicationMaster(ctx, rr)
	if err != nil {
		return corev1.Pod{}, fmt.Errorf("%w: %w", ErrElectedMasterUnverified, err)
	}
	if !sole {
		return master, nil
	}
	lost, err := c.lostItsData(ctx, rr, pods, master)
	if err != nil {
		return corev1.Pod{}, fmt.Errorf("%w: %w", ErrElectedMasterUnverified, err)
	}
	if lost {
		log.FromContext(ctx).Info("The only master holds no keys while another pod holds data or cannot be read, leaving the failover to Sentinel",
			"master", master.Name)
		return corev1.Pod{}, ErrSentinelUnconverged
	}
	return master, nil
}

func (obs *SentinelObservation) knowsReplica() bool {
	return slices.ContainsFunc(obs.Reports, func(fields map[string]string) bool {
		replicas, _ := strconv.Atoi(fields["num-slaves"])
		return replicas > 0
	})
}

// verifyJoiningMaster checks the address that the configured Sentinels agree
// on before uninitialized Sentinels are pointed at it: fewer Sentinels than a
// quorum vouch for it, so the pod must report role:master and every other
// Redis pod must report that it is not a master.
func (c *checker) verifyJoiningMaster(ctx context.Context, rr *rrvb2.RedisReplication, pods []corev1.Pod, host string) (corev1.Pod, error) {
	master, err := c.verifyElectedMaster(ctx, rr, pods, host)
	if err != nil {
		return corev1.Pod{}, fmt.Errorf("%w (%s): %w", ErrElectedMasterUnverified, host, err)
	}
	if master.Name == "" {
		return corev1.Pod{}, fmt.Errorf("%w (%s): not a Redis master", ErrElectedMasterUnverified, host)
	}
	password, err := c.GetPassword(ctx, rr.Namespace, rr.Spec.KubernetesConfig.ExistingPasswordSecret)
	if err != nil {
		return corev1.Pod{}, err
	}
	for _, pod := range pods {
		if pod.Name == master.Name {
			continue
		}
		other, err := c.probeMasterRole(ctx, rr, pod, password)
		if err != nil {
			return corev1.Pod{}, fmt.Errorf("%w (%s): %w", ErrElectedMasterUnverified, host, err)
		}
		if other {
			return corev1.Pod{}, fmt.Errorf("%w (%s): %s also reports role:master", ErrElectedMasterUnverified, host, pod.Name)
		}
	}
	return master, nil
}

func (c *checker) verifyElectedMaster(ctx context.Context, rr *rrvb2.RedisReplication, pods []corev1.Pod, host string) (corev1.Pod, error) {
	password, err := c.GetPassword(ctx, rr.Namespace, rr.Spec.KubernetesConfig.ExistingPasswordSecret)
	if err != nil {
		return corev1.Pod{}, err
	}
	for _, pod := range pods {
		if !SentinelHostMatchesPod(host, rr.Namespace, &pod) {
			continue
		}
		master, err := c.probeMasterRole(ctx, rr, pod, password)
		if err != nil {
			return corev1.Pod{}, err
		}
		if !master {
			log.FromContext(ctx).Info("Sentinel quorum names a pod that does not report role:master, not trusting it", "pod", pod.Name)
			return corev1.Pod{}, nil
		}
		return pod, nil
	}
	if err := c.verifyRetiredAddress(ctx, rr, pods, password); err != nil {
		return corev1.Pod{}, fmt.Errorf("no replication pod matches %s: %w", host, err)
	}
	log.FromContext(ctx).Info("Sentinel monitors a retired address", "host", host)
	return corev1.Pod{}, nil
}

func (c *checker) verifyRetiredAddress(ctx context.Context, rr *rrvb2.RedisReplication, pods []corev1.Pod, password string) error {
	if len(pods) != int(ptr.Deref(rr.Spec.Size, 1)) {
		return errors.New("replication pod list is incomplete")
	}
	var found bool
	for _, pod := range pods {
		master, err := c.probeMasterRole(ctx, rr, pod, password)
		if err != nil {
			return err
		}
		if master && found {
			return errors.New("multiple Redis pods report role:master")
		}
		found = found || master
	}
	return nil
}

func (c *checker) probeMasterRole(ctx context.Context, rr *rrvb2.RedisReplication, pod corev1.Pod, password string) (bool, error) {
	if !k8sutils.IsRedisPodProbeable(&pod) {
		return false, fmt.Errorf("pod %s is not ready", pod.Name)
	}
	conn, err := createConnectionInfo(ctx, pod, password, rr.Spec.TLS, c.k8s, rr.Namespace, "6379")
	if err != nil {
		return false, err
	}
	return c.redis.Connect(conn).IsMaster(ctx)
}
