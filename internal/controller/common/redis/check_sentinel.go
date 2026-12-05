package redis

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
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
	usePodDNS    bool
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
		usePodDNS:    cfg != nil,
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
}

// Pending reports whether Sentinel is failing over or its monitoring view cannot settle an election.
func (obs *SentinelObservation) Pending() bool {
	return obs != nil && (obs.FailoverInProgress || (obs.Monitored > 0 && obs.ElectedHost == ""))
}

// ObserveSentinels reads each probeable voter once. Only votes from the newest
// observed configuration epoch can establish a majority.
func ObserveSentinels(ctx context.Context, client redis.Client, voters *SentinelVoters) (SentinelObservation, error) {
	var obs SentinelObservation
	obs.Incomplete = len(voters.Pods) < voters.ExpectedSize
	probeable := 0
	var maxEpoch uint64
	votes := make(map[string]int)
	for _, pod := range voters.Pods {
		if !k8sutils.IsRedisPodProbeable(&pod) {
			obs.Incomplete = true
			continue
		}
		probeable++
		fields, err := voters.query(ctx, client, pod)
		if err != nil {
			if ctx.Err() != nil {
				return obs, ctx.Err()
			}
			log.FromContext(ctx).V(1).Info("could not read sentinel master", "pod", pod.Name, "error", err)
			obs.Incomplete = true
			obs.UnreachablePods = append(obs.UnreachablePods, pod.Name)
			continue
		}
		maxEpoch = obs.countVote(fields, maxEpoch, votes)
	}
	quorum := max(1, voters.ExpectedSize, probeable)/2 + 1
	for host, count := range votes {
		if count >= quorum {
			obs.ElectedHost = host
			break
		}
	}
	return obs, ctx.Err()
}

func (v *SentinelVoters) query(ctx context.Context, client redis.Client, pod corev1.Pod) (map[string]string, error) {
	host := pod.Status.PodIP
	if v.usePodDNS {
		host = podHostname(pod.Namespace, pod.Name)
	}
	conn := &redis.ConnectionInfo{Host: host, Port: "26379", Password: v.Password, TLSConfig: v.TLS}
	return client.Connect(conn).SentinelMaster(ctx, v.Group)
}

func (obs *SentinelObservation) countVote(fields map[string]string, maxEpoch uint64, votes map[string]int) uint64 {
	if fields == nil {
		obs.Uninitialized++
		return maxEpoch
	}
	obs.Monitored++
	obs.Reports = append(obs.Reports, fields)
	if redis.SentinelFailoverInProgress(fields) {
		obs.FailoverInProgress = true
	}
	epoch, err := strconv.ParseUint(fields["config-epoch"], 10, 64)
	if err != nil {
		obs.Incomplete = true
		return maxEpoch
	}
	if epoch < maxEpoch {
		return maxEpoch
	}
	if epoch > maxEpoch {
		clear(votes)
	}
	if host := addressHost(fields["ip"]); host != "" {
		votes[host]++
	}
	return epoch
}

func addressHost(raw string) string {
	if addr, err := netip.ParseAddrPort(raw); err == nil {
		return addr.Addr().String()
	}
	if addr, err := netip.ParseAddr(strings.Trim(raw, "[]")); err == nil {
		return addr.String()
	}
	if strings.Contains(raw, ":") {
		if host, _, err := net.SplitHostPort(raw); err == nil {
			return host
		}
	}
	return raw
}

// SentinelHostMatchesPod compares a reported master address with the pod IP and DNS name.
func SentinelHostMatchesPod(host, namespace string, pod *corev1.Pod) bool {
	host = addressHost(host)
	return host != "" && (host == addressHost(pod.Status.PodIP) || host == podHostname(namespace, pod.Name))
}

// GetSentinelElectedMaster returns an empty pod when the group is uninitialized
// or its elected pod answers that it is a replica.
func (c *checker) GetSentinelElectedMaster(ctx context.Context, rs *rsvb2.RedisSentinel, rr *rrvb2.RedisReplication) (corev1.Pod, error) {
	if rs.Spec.RedisSentinelConfig == nil {
		return corev1.Pod{}, nil
	}
	voters, err := StandaloneSentinelVoters(ctx, c.k8s, rs)
	if err != nil {
		return corev1.Pod{}, fmt.Errorf("%w: %w", ErrSentinelLookup, err)
	}
	obs, err := ObserveSentinels(ctx, c.redis, voters)
	if err != nil {
		return corev1.Pod{}, fmt.Errorf("%w: %w", ErrSentinelLookup, err)
	}
	if obs.Pending() || (obs.Incomplete && (obs.Monitored > 0 || obs.Uninitialized == 0)) {
		return corev1.Pod{}, ErrSentinelUnconverged
	}
	if obs.ElectedHost == "" {
		return corev1.Pod{}, nil
	}
	pod, err := c.verifyElectedMaster(ctx, rr, obs.ElectedHost)
	if err != nil {
		return corev1.Pod{}, fmt.Errorf("%w (%s): %w", ErrElectedMasterUnverified, obs.ElectedHost, err)
	}
	return pod, nil
}

func (c *checker) verifyElectedMaster(ctx context.Context, rr *rrvb2.RedisReplication, host string) (corev1.Pod, error) {
	pods, err := PodsOfStatefulSet(ctx, c.k8s, rr.Namespace, rr.GetStatefulSetName())
	if err != nil {
		return corev1.Pod{}, err
	}
	for _, pod := range pods {
		if !SentinelHostMatchesPod(host, rr.Namespace, &pod) {
			continue
		}
		if !k8sutils.IsRedisPodProbeable(&pod) {
			return corev1.Pod{}, fmt.Errorf("pod %s is not ready", pod.Name)
		}
		password, err := c.GetPassword(ctx, rr.Namespace, rr.Spec.KubernetesConfig.ExistingPasswordSecret)
		if err != nil {
			return corev1.Pod{}, err
		}
		conn, err := createConnectionInfo(ctx, pod, password, rr.Spec.TLS, c.k8s, rr.Namespace, "6379")
		if err != nil {
			return corev1.Pod{}, err
		}
		master, err := c.redis.Connect(conn).IsMaster(ctx)
		if err != nil {
			return corev1.Pod{}, err
		}
		if !master {
			log.FromContext(ctx).Info("Sentinel quorum names a pod that does not report role:master, not trusting it", "pod", pod.Name)
			return corev1.Pod{}, nil
		}
		return pod, nil
	}
	return corev1.Pod{}, fmt.Errorf("no replication pod matches %s", host)
}
