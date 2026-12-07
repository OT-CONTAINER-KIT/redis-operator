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

	// UpdateRedisRoleLabel publishes a confirmed masterPod exclusively and labels observed replicas.
	// With no identified master it publishes each pod's observed role and clears unreachable
	// master labels only when another master has attached replicas.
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
	connect := func(pod v1.Pod) (redis.Service, error) {
		conn, err := createConnectionInfo(ctx, pod, password, tlsConfig, h.k8s, ns, "6379")
		if err != nil {
			return nil, err
		}
		return h.redis.Connect(conn), nil
	}
	if masterPod != "" {
		return h.publishExclusiveRoles(ctx, ns, pods.Items, masterPod, connect)
	}
	return h.publishObservedRoles(ctx, ns, pods.Items, connect)
}

type podRoleConnection func(v1.Pod) (redis.Service, error)

func (h *healer) publishObservedRoles(ctx context.Context, ns string, pods []v1.Pod, connect podRoleConnection) error {
	var roles roleLabelSweep
	for _, pod := range pods {
		if !k8sutils.IsRedisPodProbeable(&pod) {
			continue
		}
		svc, err := connect(pod)
		if err != nil {
			return err
		}
		if err := h.probeRoleLabel(ctx, pod, svc, &roles); err != nil {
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

func (h *healer) probeRoleLabel(ctx context.Context, pod v1.Pod, svc redis.Service, roles *roleLabelSweep) error {
	master, err := svc.IsMaster(ctx)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to check redis role", "pod", pod.Name)
		if pod.Labels[common.RedisRoleLabelKey] == common.RedisRoleLabelMaster && isConnectivityError(err) {
			roles.unreachable = append(roles.unreachable, pod.Name)
		}
		return ctx.Err()
	}
	if master && !roles.masterConfirmed {
		roles.masterConfirmed = hasAttachedReplicas(ctx, svc, pod.Name)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return h.updateRoleLabel(ctx, pod, master)
}

type exclusiveRoles struct {
	master   *v1.Pod
	demoted  []v1.Pod
	replicas []v1.Pod
	remove   []string
	conflict error
}

func (h *healer) publishExclusiveRoles(ctx context.Context, ns string, pods []v1.Pod, masterPod string, connect podRoleConnection) error {
	var roles exclusiveRoles
	for i := range pods {
		if err := roles.observe(ctx, &pods[i], masterPod, connect); err != nil {
			return err
		}
	}
	if ctx.Err() != nil || roles.master == nil {
		return ctx.Err()
	}
	if roles.conflict != nil {
		return roles.conflict
	}
	return h.applyExclusiveRoles(ctx, ns, &roles)
}

func (h *healer) applyExclusiveRoles(ctx context.Context, ns string, roles *exclusiveRoles) error {
	for _, name := range roles.remove {
		if err := h.removeRoleLabel(ctx, ns, name); err != nil {
			return err
		}
	}
	if err := h.labelReplicas(ctx, roles.demoted); err != nil {
		return err
	}
	if err := h.updateRoleLabel(ctx, *roles.master, true); err != nil {
		return err
	}
	return h.labelReplicas(ctx, roles.replicas)
}

func (h *healer) labelReplicas(ctx context.Context, replicas []v1.Pod) error {
	for _, pod := range replicas {
		if err := h.updateRoleLabel(ctx, pod, false); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return ctx.Err()
}

func (roles *exclusiveRoles) observe(ctx context.Context, pod *v1.Pod, masterPod string, connect podRoleConnection) error {
	if !k8sutils.IsRedisPodProbeable(pod) {
		roles.removeMasterLabel(pod)
		return ctx.Err()
	}
	svc, err := connect(*pod)
	if err != nil {
		return err
	}
	master, err := svc.IsMaster(ctx)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to check redis role", "pod", pod.Name)
		if pod.Labels[common.RedisRoleLabelKey] == common.RedisRoleLabelMaster && !isConnectivityError(err) {
			roles.conflict = fmt.Errorf("cannot verify conflicting master %s: %w", pod.Name, err)
		}
		roles.removeMasterLabel(pod)
		return ctx.Err()
	}
	roles.record(pod, masterPod, master)
	return ctx.Err()
}

func (roles *exclusiveRoles) record(pod *v1.Pod, masterPod string, master bool) {
	switch {
	case master && pod.Name == masterPod:
		roles.master = pod
	case master:
		if _, labeled := pod.Labels[common.RedisRoleLabelKey]; labeled {
			roles.remove = append(roles.remove, pod.Name)
		}
	case pod.Labels[common.RedisRoleLabelKey] == common.RedisRoleLabelMaster:
		roles.demoted = append(roles.demoted, *pod)
	default:
		roles.replicas = append(roles.replicas, *pod)
	}
}

func (roles *exclusiveRoles) removeMasterLabel(pod *v1.Pod) {
	if pod.Labels[common.RedisRoleLabelKey] == common.RedisRoleLabelMaster {
		roles.remove = append(roles.remove, pod.Name)
	}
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
	var errs []error
	for _, name := range stale {
		if err := h.removeRoleLabel(ctx, ns, name); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (h *healer) removeRoleLabel(ctx context.Context, ns, name string) error {
	patch := []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":null}}}`, common.RedisRoleLabelKey))
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		_, err := h.k8s.CoreV1().Pods(ns).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
		return err
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to remove stale role label from pod %s: %w", name, err)
	}
	return nil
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
		// Each SENTINEL SET rewrites and fsyncs sentinel.conf; a slow save puts
		// Sentinel in TILT mode. Only send the values that changed. When the
		// current ones cannot be read, send them all.
		current, err := sentinel.SentinelMaster(ctx, cfg.MasterGroupName)
		if err != nil {
			current = nil
		}
		for key, value := range map[string]string{
			"down-after-milliseconds": cfg.DownAfterMilliseconds,
			"parallel-syncs":          cfg.ParallelSyncs,
			"failover-timeout":        cfg.FailoverTimeout,
		} {
			if value == "" || current[key] == value {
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
