package redis

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"os"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	rsvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redissentinel/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	rediscli "github.com/redis/go-redis/v9"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type Healer interface {
	SentinelMonitor(ctx context.Context, rs *rsvb2.RedisSentinel, master v1.Pod) error
	// SentinelSet sets the config for a specific master
	// See: https://redis.io/docs/latest/operate/oss_and_stack/management/sentinel/#reconfiguring-sentinel-at-runtime
	SentinelSet(ctx context.Context, rs *rsvb2.RedisSentinel, master string) error
	SentinelReset(ctx context.Context, rs *rsvb2.RedisSentinel, rr *rrvb2.RedisReplication) error

	// UpdateRedisRoleLabel checks each Running and Ready pod and updates its `redis-role`
	// label to match the pod's real role.
	//
	// If a pod can't be reached, its label is normally left as is. The one exception is a pod
	// labeled as master that is unreachable while another pod already answers as master and
	// either has replicas attached or is masterPod, the pod the caller has positively identified
	// as the master (through Sentinel, say, after a failover that left it no replica to attach).
	// In that case the old master label is removed, because keeping it could point the master
	// service at a dead pod. If that removal fails, an error is returned so the caller retries.
	// Pass an empty masterPod when no master has been identified.
	UpdateRedisRoleLabel(ctx context.Context, ns string, podLabels map[string]string, secret *commonapi.ExistingPasswordSecret, tlsConfig *commonapi.TLSConfig, masterPod string) error
}

type healer struct {
	redis redis.Client
	k8s   kubernetes.Interface
}

func NewHealer(clientset kubernetes.Interface) Healer {
	return &healer{
		k8s:   clientset,
		redis: redis.NewClient(),
	}
}

func (h *healer) UpdateRedisRoleLabel(ctx context.Context, ns string, podLabels map[string]string, secret *commonapi.ExistingPasswordSecret, tlsConfig *commonapi.TLSConfig, masterPod string) error {
	pods, err := h.k8s.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(podLabels).String()})
	if err != nil {
		return err
	}
	password, err := GetPassword(ctx, h.k8s, ns, secret)
	if err != nil {
		return err
	}
	var roles roleLabelSweep
	for _, pod := range pods.Items {
		if !k8sutils.IsRedisPodProbeable(&pod) {
			continue
		}
		conn, err := createConnectionInfo(ctx, pod, password, tlsConfig, h.k8s, ns, "6379")
		if err != nil {
			return err
		}
		if err := h.probeRoleLabel(ctx, pod, h.redis.Connect(conn), masterPod, &roles); err != nil {
			return err
		}
	}
	if roles.masterConfirmed {
		return h.removeStaleLabels(ctx, ns, roles.unreachable)
	}
	return ctx.Err()
}

type roleLabelSweep struct {
	masterConfirmed bool
	unreachable     []string
}

func (h *healer) probeRoleLabel(ctx context.Context, pod v1.Pod, svc redis.Service, masterPod string, roles *roleLabelSweep) error {
	master, err := svc.IsMaster(ctx)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to check redis role", "pod", pod.Name)
		if pod.Labels[common.RedisRoleLabelKey] == common.RedisRoleLabelMaster && isConnectivityError(err) {
			roles.unreachable = append(roles.unreachable, pod.Name)
		}
		return ctx.Err()
	}
	if master && !roles.masterConfirmed {
		roles.masterConfirmed = pod.Name == masterPod || hasAttachedReplicas(ctx, svc, pod.Name)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return h.updateRoleLabel(ctx, pod, master)
}

func hasAttachedReplicas(ctx context.Context, svc redis.Service, pod string) bool {
	replicas, err := svc.GetAttachedReplicaCount(ctx)
	if err != nil {
		log.FromContext(ctx).V(1).Info("failed to count attached replicas", "pod", pod, "error", err)
	}
	return err == nil && replicas > 0
}

func (h *healer) updateRoleLabel(ctx context.Context, pod v1.Pod, master bool) error {
	role := common.RedisRoleLabelSlave
	if master {
		role = common.RedisRoleLabelMaster
	}
	if pod.Labels[common.RedisRoleLabelKey] == role {
		return nil
	}
	patch := []byte(fmt.Sprintf(`[{"op":"add","path":"/metadata/labels/%s","value":"%s"}]`, common.RedisRoleLabelKey, role))
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		_, err := h.k8s.CoreV1().Pods(pod.Namespace).Patch(ctx, pod.Name, types.JSONPatchType, patch, metav1.PatchOptions{})
		return err
	})
	if err != nil {
		return fmt.Errorf("failed to update pod role label: %w", err)
	}
	log.FromContext(ctx).Info("updated pod role label", "pod", pod.Name, "newRole", role)
	return nil
}

func (h *healer) removeStaleLabels(ctx context.Context, ns string, stale []string) error {
	patch := []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":null}}}`, common.RedisRoleLabelKey))
	var errs []error
	for _, name := range stale {
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			_, err := h.k8s.CoreV1().Pods(ns).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
			return err
		})
		if err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("failed to remove stale master role label from pod %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// isConnectivityError reports whether err means the pod was unreachable.
// Redis server errors, TLS alerts, and cert failures prove the pod responded,
// so they return false. Unrecognized errors are treated as inconclusive.
func isConnectivityError(err error) bool {
	if err == nil {
		return false
	}
	var serverErr rediscli.Error
	if errors.As(err, &serverErr) {
		return false
	}
	if isTLSVerificationError(err) {
		return false
	}
	// TLS alerts surface as OpError with Op "remote error"/"local error" and
	// mean the pod answered; any other Op (dial, read, write) is a real failure.
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return opErr.Op != "remote error" && opErr.Op != "local error"
	}
	// Bare context errors belong to the reconcile, not the pod.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return errors.Is(err, io.EOF) ||
		errors.Is(err, os.ErrDeadlineExceeded)
}

func isTLSVerificationError(err error) bool {
	var (
		certErr             *tls.CertificateVerificationError
		recordErr           tls.RecordHeaderError
		unknownAuthorityErr x509.UnknownAuthorityError
		hostnameErr         x509.HostnameError
		certInvalidErr      x509.CertificateInvalidError
	)
	return errors.As(err, &certErr) || errors.As(err, &recordErr) ||
		errors.As(err, &unknownAuthorityErr) || errors.As(err, &hostnameErr) || errors.As(err, &certInvalidErr)
}

func forEachSentinel(ctx context.Context, k8s kubernetes.Interface, client redis.Client, rs *rsvb2.RedisSentinel, action func(redis.Service) error) error {
	pods, err := PodsOfStatefulSet(ctx, k8s, rs.Namespace, rs.GetStatefulSetName())
	if err != nil {
		return err
	}
	password, err := GetPassword(ctx, k8s, rs.Namespace, rs.Spec.KubernetesConfig.ExistingPasswordSecret)
	if err != nil {
		return err
	}
	var errs []error
	for _, pod := range pods {
		if !isSentinelReachable(&pod) {
			continue
		}
		conn, err := SentinelConnectionInfo(ctx, k8s, pod, password, rs.Spec.TLS, rs.Namespace)
		if err == nil {
			err = action(client.Connect(conn))
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			errs = append(errs, fmt.Errorf("pod %s: %w", pod.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (h *healer) SentinelSet(ctx context.Context, rs *rsvb2.RedisSentinel, master string) error {
	cfg := rs.Spec.RedisSentinelConfig
	return forEachSentinel(ctx, h.k8s, h.redis, rs, func(sentinel redis.Service) error {
		for key, value := range map[string]string{
			"down-after-milliseconds": cfg.DownAfterMilliseconds,
			"parallel-syncs":          cfg.ParallelSyncs,
			"failover-timeout":        cfg.FailoverTimeout,
		} {
			if value == "" {
				continue
			}
			if err := sentinel.SentinelSet(ctx, cfg.MasterGroupName, key, value); err != nil {
				return fmt.Errorf("sentinel set %s: %w", key, err)
			}
		}
		return nil
	})
}

func (h *healer) SentinelReset(ctx context.Context, rs *rsvb2.RedisSentinel, rr *rrvb2.RedisReplication) error {
	slaves := int(rr.Spec.GetReplicationCounts("replication")) - 1
	sentinels := int(rs.Spec.GetSentinelCounts("sentinel"))
	return forEachSentinel(ctx, h.k8s, h.redis, rs, func(sentinel redis.Service) error {
		return resetStaleSentinel(ctx, sentinel, rs.Spec.RedisSentinelConfig.MasterGroupName, slaves, sentinels)
	})
}

func resetStaleSentinel(ctx context.Context, sentinel redis.Service, group string, slaves, sentinels int) error {
	info, err := sentinel.GetInfoSentinel(ctx)
	if err != nil {
		return fmt.Errorf("sentinel info: %w", err)
	}
	master, ok := info.Master(group)
	if !ok || !master.HasStaleEntries(slaves, sentinels) {
		return nil
	}
	fields, err := sentinel.SentinelMaster(ctx, group)
	if err != nil {
		return fmt.Errorf("sentinel master: %w", err)
	}
	if redis.SentinelFailoverInProgress(fields) {
		return nil
	}
	return sentinel.SentinelReset(ctx, group)
}

func (h *healer) SentinelMonitor(ctx context.Context, rs *rsvb2.RedisSentinel, master v1.Pod) error {
	cfg := rs.Spec.RedisSentinelConfig
	conn := SentinelMasterConnection(rs.Namespace, &master, cfg.ResolveHostnames)
	if conn.Host == "" {
		return fmt.Errorf("master pod %q has no monitor address", master.Name)
	}
	if source := cfg.RedisReplicationPassword; source != nil && source.SecretKeyRef != nil {
		ref := source.SecretKeyRef
		password, err := GetPassword(ctx, h.k8s, rs.Namespace, &commonapi.ExistingPasswordSecret{Name: &ref.Name, Key: &ref.Key})
		if err != nil {
			return err
		}
		conn.Password = password
	}
	return forEachSentinel(ctx, h.k8s, h.redis, rs, func(sentinel redis.Service) error {
		return sentinel.SentinelMonitor(ctx, conn, cfg.MasterGroupName, cfg.Quorum)
	})
}

// SentinelConnectionInfo returns the dial address and credentials for a standalone Sentinel pod.
func SentinelConnectionInfo(ctx context.Context, k8sClient kubernetes.Interface, pod v1.Pod, password string, tlsConfig *commonapi.TLSConfig, namespace string) (*redis.ConnectionInfo, error) {
	conn, err := createConnectionInfo(ctx, pod, password, tlsConfig, k8sClient, namespace, "26379")
	if err == nil && conn.TLSConfig != nil {
		configureSentinelPodTLS(conn, &pod, conn.Host)
	}
	return conn, err
}

func createConnectionInfo(ctx context.Context, pod v1.Pod, password string, tlsConfig *commonapi.TLSConfig, k8sClient kubernetes.Interface, namespace, port string) (*redis.ConnectionInfo, error) {
	if namespace == "" {
		namespace = pod.Namespace
	}
	cfg, err := k8sutils.LoadRedisTLSConfig(ctx, k8sClient, namespace, tlsConfig)
	if err != nil {
		return nil, err
	}
	conn := &redis.ConnectionInfo{Host: pod.Status.PodIP, Port: port, Password: password, TLSConfig: cfg}
	if cfg != nil {
		conn.Host = podHostname(namespace, pod.Name)
	}
	return conn, nil
}

func configureSentinelPodTLS(conn *redis.ConnectionInfo, pod *v1.Pod, hostname string) {
	conn.TLSConfig = conn.TLSConfig.Clone()
	if conn.TLSConfig.ServerName == "" {
		conn.TLSConfig.ServerName = hostname
	}
	conn.Host = hostname
	if pod.Status.PodIP != "" && !k8sutils.IsRedisPodProbeable(pod) {
		conn.Host = pod.Status.PodIP
	}
}

func podHostname(namespace, name string) string {
	if name == "" {
		return ""
	}
	pod := k8sutils.RedisDetails{PodName: name, Namespace: namespace}
	return pod.FQDN()
}
