package redis

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rcvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/rediscluster/v1beta2"
	rr "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	rsvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redissentinel/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type Checker interface {
	SentinelsMonitoring(ctx context.Context, rs *rsvb2.RedisSentinel, master corev1.Pod) (configured, expected int, err error)
	GetMasterFromReplication(ctx context.Context, rr *rr.RedisReplication) (corev1.Pod, error)
	GetReplicationKeyCounts(ctx context.Context, rr *rr.RedisReplication, podNames []string) (map[string]int64, error)
	GetPassword(ctx context.Context, ns string, secret *commonapi.ExistingPasswordSecret) (string, error)
	GetClusterSlotsAssigned(ctx context.Context, cr *rcvb2.RedisCluster) (int, error)
	GetSentinelElectedMaster(ctx context.Context, rs *rsvb2.RedisSentinel, rr *rr.RedisReplication) (corev1.Pod, error)
}

type checker struct {
	redis redis.Client
	k8s   kubernetes.Interface
}

func NewChecker(clientset kubernetes.Interface) Checker {
	return NewCheckerWithRedisClient(clientset, redis.NewClient())
}

// NewCheckerWithRedisClient uses the supplied client for Redis and Sentinel probes.
func NewCheckerWithRedisClient(k8s kubernetes.Interface, client redis.Client) Checker {
	return &checker{k8s: k8s, redis: client}
}

func (c *checker) GetPassword(ctx context.Context, ns string, secret *commonapi.ExistingPasswordSecret) (string, error) {
	return GetPassword(ctx, c.k8s, ns, secret)
}

// GetPassword reads the trimmed password used by standalone Redis and Sentinel clients.
func GetPassword(ctx context.Context, k8s kubernetes.Interface, ns string, secret *commonapi.ExistingPasswordSecret) (string, error) {
	password, err := GetRawPassword(ctx, k8s, ns, secret)
	return strings.TrimSpace(password), err
}

// GetRawPassword preserves the bytes supplied to the container through a SecretKeyRef.
func GetRawPassword(ctx context.Context, k8s kubernetes.Interface, ns string, secret *commonapi.ExistingPasswordSecret) (string, error) {
	if secret == nil {
		return "", nil
	}
	if ptr.Deref(secret.Name, "") == "" || ptr.Deref(secret.Key, "") == "" {
		return "", errors.New("password secret name and key must both be set")
	}
	data, err := k8s.CoreV1().Secrets(ns).Get(ctx, *secret.Name, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	password, ok := data.Data[*secret.Key]
	if !ok {
		return "", errors.New("secret key not found")
	}
	return string(password), nil
}

func (c *checker) GetMasterFromReplication(ctx context.Context, rr *rr.RedisReplication) (corev1.Pod, error) {
	master, _, err := c.replicationMaster(ctx, rr)
	return master, err
}

// replicationMaster returns the master of the replication and whether it was
// chosen only for being the single pod that reports role:master.
func (c *checker) replicationMaster(ctx context.Context, rr *rr.RedisReplication) (corev1.Pod, bool, error) {
	sts, err := c.k8s.AppsV1().StatefulSets(rr.Namespace).Get(ctx, rr.GetStatefulSetName(), metav1.GetOptions{})
	if err != nil {
		return corev1.Pod{}, false, err
	}
	pods, err := ownedPods(ctx, c.k8s, sts)
	if err != nil {
		return corev1.Pod{}, false, err
	}
	password, err := c.GetPassword(ctx, rr.Namespace, rr.Spec.KubernetesConfig.ExistingPasswordSecret)
	if err != nil {
		return corev1.Pod{}, false, err
	}
	return c.selectMasterPod(ctx, rr, pods, password, int(ptr.Deref(sts.Spec.Replicas, 1)))
}

func (c *checker) selectMasterPod(ctx context.Context, rr *rr.RedisReplication, pods []corev1.Pod, password string, expectedReplicas int) (corev1.Pod, bool, error) {
	allProbed := len(pods) == expectedReplicas
	var soleMaster corev1.Pod
	masterCount := 0
	for _, pod := range pods {
		master, attached, probed, err := c.probePodMasterStatus(ctx, rr, pod, password)
		if err != nil {
			return corev1.Pod{}, false, err
		}
		if !probed {
			allProbed = false
			continue
		}
		if !master {
			continue
		}
		if attached > 0 || expectedReplicas == 1 {
			return pod, false, nil
		}
		masterCount++
		soleMaster = pod
	}
	if allProbed && masterCount == 1 {
		return soleMaster, true, nil
	}
	return corev1.Pod{}, false, nil
}

// lostItsData reports whether master holds no keys while another pod holds
// data or cannot be read: it restarted without the dataset its replicas keep.
func (c *checker) lostItsData(ctx context.Context, rr *rr.RedisReplication, pods []corev1.Pod, master corev1.Pod) (bool, error) {
	names := make([]string, 0, len(pods))
	for _, pod := range pods {
		names = append(names, pod.Name)
	}
	keyCounts, err := c.GetReplicationKeyCounts(ctx, rr, names)
	if err != nil {
		return false, err
	}
	if keys, ok := keyCounts[master.Name]; !ok || keys > 0 {
		return false, nil
	}
	return slices.ContainsFunc(names, func(name string) bool {
		keys, ok := keyCounts[name]
		return !ok || keys > 0
	}), nil
}

func (c *checker) probePodMasterStatus(ctx context.Context, rr *rr.RedisReplication, pod corev1.Pod, password string) (bool, int, bool, error) {
	if !k8sutils.IsRedisPodProbeable(&pod) {
		return false, 0, false, nil
	}
	conn, err := createConnectionInfo(ctx, pod, password, rr.Spec.TLS, c.k8s, rr.Namespace, "6379")
	if err != nil {
		return false, 0, false, err
	}
	master, attached, err := probeMasterStatus(ctx, c.redis.Connect(conn))
	if err != nil {
		if ctx.Err() != nil {
			return false, 0, false, ctx.Err()
		}
		log.FromContext(ctx).Error(err, "failed to probe redis master", "pod", pod.Name)
		return false, 0, false, nil
	}
	return master, attached, true, nil
}

func probeMasterStatus(ctx context.Context, svc redis.Service) (bool, int, error) {
	master, err := svc.IsMaster(ctx)
	if err != nil || !master {
		return false, 0, err
	}
	count, err := svc.GetAttachedReplicaCount(ctx)
	return true, count, err
}

func (c *checker) GetReplicationKeyCounts(ctx context.Context, rr *rr.RedisReplication, podNames []string) (map[string]int64, error) {
	keyCounts := make(map[string]int64, len(podNames))
	password, err := c.GetPassword(ctx, rr.Namespace, rr.Spec.KubernetesConfig.ExistingPasswordSecret)
	if err != nil {
		return nil, err
	}
	pods, err := PodsOfStatefulSet(ctx, c.k8s, rr.Namespace, rr.GetStatefulSetName())
	if err != nil {
		return nil, err
	}
	requested := sets.New(podNames...)
	for _, pod := range pods {
		if !requested.Has(pod.Name) || !k8sutils.IsRedisPodProbeable(&pod) {
			continue
		}
		connInfo, err := createConnectionInfo(ctx, pod, password, rr.Spec.TLS, c.k8s, rr.Namespace, "6379")
		if err != nil {
			return nil, err
		}
		keys, err := c.redis.Connect(connInfo).GetKeyCount(ctx)
		if err != nil {
			log.FromContext(ctx).Error(err, "failed to get key count, skipping pod", "pod", pod.Name)
			continue
		}
		keyCounts[pod.Name] = keys
	}
	return keyCounts, ctx.Err()
}

// GetClusterSlotsAssigned returns the slot coverage reported by leader-0.
func (c *checker) GetClusterSlotsAssigned(ctx context.Context, cr *rcvb2.RedisCluster) (int, error) {
	leaderPodName := cr.Name + "-leader-0"
	pod, err := c.k8s.CoreV1().Pods(cr.Namespace).Get(ctx, leaderPodName, metav1.GetOptions{})
	if err != nil {
		return 0, err
	}

	password, err := c.GetPassword(ctx, cr.Namespace, cr.Spec.KubernetesConfig.ExistingPasswordSecret)
	if err != nil {
		return 0, err
	}

	connInfo, err := createConnectionInfo(ctx, *pod, password, cr.Spec.TLS, c.k8s, cr.Namespace, strconv.Itoa(ptr.Deref(cr.Spec.Port, 6379)))
	if err != nil {
		return 0, err
	}
	clusterStatus, err := c.redis.Connect(connInfo).GetClusterInfo(ctx)
	if err != nil {
		return 0, err
	}

	if clusterStatus == nil {
		return 0, errors.New("missing Redis cluster slot information")
	}
	return clusterStatus.SlotsAssigned, nil
}
