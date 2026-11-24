package redisreplication

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"strconv"
	"strings"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	rsvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redissentinel/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	redishealer "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/redis"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/statefulset"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/envs"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func newSentinelService(rr *rrvb2.RedisReplication) corev1.Service {
	labels := common.GetRedisLabels(
		rr.SentinelStatefulSet(),
		common.SetupTypeSentinel,
		"sentinel",
		rr.GetLabels(),
	)

	return corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      rr.SentinelHLService(),
			Namespace: rr.Namespace,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			ClusterIP: "None",
			Selector:  labels,
			Ports: []corev1.ServicePort{
				{
					Name:       "sentinel",
					Port:       26379,
					TargetPort: intstr.FromInt(26379),
					Protocol:   corev1.ProtocolTCP,
				},
			},
		},
	}
}

const (
	// sentinelExternalConfigKey is the file the sentinel image's entrypoint
	// includes as the last line of sentinel.conf when it exists, so its lines
	// override everything the entrypoint rendered before it.
	sentinelExternalConfigKey  = "redis-sentinel-additional.conf"
	sentinelExternalConfigPath = "/etc/redis/external.conf.d"
	sentinelTLSVolumeName      = "tls-certs"
	sentinelTLSMountPath       = "/tls"
	sentinelTLSConfigVolume    = "external-config"
)

// sentinelTLSConfigLines completes the TLS listener the entrypoint configures.
// Without tls-replication Sentinel talks to Redis and to the other Sentinels in
// plain text, so a TLS-only master shows up as disconnected; and the
// entrypoint's "tls-auth-clients optional" would let any TLS client without a
// certificate run SENTINEL FAILOVER, SET or REMOVE.
const sentinelTLSConfigLines = "tls-replication yes\ntls-auth-clients yes\n"

func sentinelTLSConfigMapName(rr *rrvb2.RedisReplication) string {
	return rr.SentinelStatefulSet() + "-tls"
}

// newSentinelTLSConfigMap returns the ConfigMap the Sentinel pods include as
// their external config when the replication runs with TLS.
func newSentinelTLSConfigMap(rr *rrvb2.RedisReplication) corev1.ConfigMap {
	return corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sentinelTLSConfigMapName(rr),
			Namespace: rr.Namespace,
			Labels: common.GetRedisLabels(
				rr.SentinelStatefulSet(),
				common.SetupTypeSentinel,
				"sentinel",
				rr.GetLabels(),
			),
		},
		Data: map[string]string{
			sentinelExternalConfigKey: sentinelTLSConfigLines,
		},
	}
}

func newSentinelStatefulSet(rr *rrvb2.RedisReplication, svcName string) appsv1.StatefulSet {
	labels := common.GetRedisLabels(
		rr.SentinelStatefulSet(),
		common.SetupTypeSentinel,
		"sentinel",
		rr.GetLabels(),
	)
	return statefulset.New(statefulset.Params{
		Name:            rr.SentinelStatefulSet(),
		Namespace:       rr.Namespace,
		Annotations:     sentinelAnnotations(rr),
		Replicas:        rr.Spec.Sentinel.Size,
		MinReadySeconds: ptr.Deref(rr.Spec.Sentinel.MinReadySeconds, 0),
		ServiceName:     svcName,
		PodTemplateSpec: buildSentinelPodTemplate(rr, labels),
	})
}

// sentinelAnnotations returns the annotations of the Sentinel StatefulSet and
// its pod template. Like the Redis StatefulSet, they carry the annotations of
// the RedisReplication, without spec.sentinel.ignoreAnnotations, so that a
// tool keyed on them, such as Reloader restarting the pods when the TLS
// secret is reissued, covers the Sentinel pods as well.
func sentinelAnnotations(rr *rrvb2.RedisReplication) map[string]string {
	return k8sutils.GenerateStatefulSetAnnotations(rr.ObjectMeta, rr.Spec.Sentinel.IgnoreAnnotations)
}

func buildSentinelPodTemplate(rr *rrvb2.RedisReplication, labels map[string]string) corev1.PodTemplateSpec {
	spec := corev1.PodSpec{
		Containers: []corev1.Container{
			buildSentinelContainer(rr),
		},
	}

	sentinel := rr.Spec.Sentinel
	if sentinel.Affinity != nil {
		spec.Affinity = sentinel.Affinity
	}
	if sentinel.Tolerations != nil {
		spec.Tolerations = *sentinel.Tolerations
	}
	if sentinel.NodeSelector != nil {
		spec.NodeSelector = sentinel.NodeSelector
	}
	if len(sentinel.TopologySpreadConstraints) > 0 {
		spec.TopologySpreadConstraints = sentinel.TopologySpreadConstraints
	}
	if sentinel.PodSecurityContext != nil {
		spec.SecurityContext = sentinel.PodSecurityContext
	}
	if sentinel.PriorityClassName != "" {
		spec.PriorityClassName = sentinel.PriorityClassName
	}
	if sentinel.TerminationGracePeriodSeconds != nil {
		spec.TerminationGracePeriodSeconds = sentinel.TerminationGracePeriodSeconds
	}
	if sentinel.ImagePullSecrets != nil {
		spec.ImagePullSecrets = *sentinel.ImagePullSecrets
	}
	if sentinel.ServiceAccountName != nil {
		spec.ServiceAccountName = *sentinel.ServiceAccountName
	}
	if tlsConfig := rr.Spec.TLS; tlsConfig != nil {
		spec.Volumes = append(spec.Volumes,
			corev1.Volume{
				Name: sentinelTLSVolumeName,
				VolumeSource: corev1.VolumeSource{
					Secret: tlsConfig.Secret.DeepCopy(),
				},
			},
			corev1.Volume{
				Name: sentinelTLSConfigVolume,
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: sentinelTLSConfigMapName(rr)},
					},
				},
			},
		)
	}

	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels:      labels,
			Annotations: sentinelAnnotations(rr),
		},
		Spec: spec,
	}
}

func buildSentinelContainer(rr *rrvb2.RedisReplication) corev1.Container {
	container := corev1.Container{
		Name:            "sentinel",
		Image:           rr.Spec.Sentinel.Image,
		ImagePullPolicy: rr.Spec.Sentinel.ImagePullPolicy,
		Ports: []corev1.ContainerPort{
			{
				Name:          "sentinel",
				ContainerPort: 26379,
				Protocol:      corev1.ProtocolTCP,
			},
		},
		Env: buildSentinelEnv(rr),
		// The same redis-cli PING probe the operator renders for its other
		// pods. Readiness gates the operator: it waits for the Sentinel
		// StatefulSet to be ready and only asks ready Sentinels for the master.
		ReadinessProbe: k8sutils.GetProbeInfo(nil, true, rr.Spec.TLS != nil),
		LivenessProbe:  k8sutils.GetProbeInfo(nil, true, rr.Spec.TLS != nil),
	}
	if rr.Spec.Sentinel.Resources != nil {
		container.Resources = *rr.Spec.Sentinel.Resources
	}
	if rr.Spec.Sentinel.SecurityContext != nil {
		container.SecurityContext = rr.Spec.Sentinel.SecurityContext
	}
	if rr.Spec.TLS != nil {
		// Whole-directory mounts, not subPath, so the files follow a reissued
		// certificate. The probes and the next Sentinel start pick it up; a
		// running Sentinel keeps the certificate it loaded at startup.
		container.VolumeMounts = []corev1.VolumeMount{
			{Name: sentinelTLSVolumeName, MountPath: sentinelTLSMountPath, ReadOnly: true},
			{Name: sentinelTLSConfigVolume, MountPath: sentinelExternalConfigPath, ReadOnly: true},
		}
	}
	return container
}

func buildSentinelEnv(rr *rrvb2.RedisReplication) []corev1.EnvVar {
	envs := []corev1.EnvVar{
		{Name: "QUORUM", Value: fmt.Sprintf("%d", rr.Spec.Sentinel.Size/2+1)},
		{Name: "RESOLVE_HOSTNAMES", Value: resolveHostnamesOrDefault(rr.Spec.Sentinel.ResolveHostnames)},
		{Name: "ANNOUNCE_HOSTNAMES", Value: resolveHostnamesOrDefault(rr.Spec.Sentinel.AnnounceHostnames)},
		// Read by the probes. The image defaults to the same port; setting it
		// keeps the probes correct with images that do not.
		{Name: "SENTINEL_PORT", Value: strconv.Itoa(common.SentinelPort)},
	}
	if secret := rr.Spec.KubernetesConfig.ExistingPasswordSecret; secret != nil {
		envs = append(envs, secretEnvVar("MASTER_PASSWORD", secret))
	}
	if secret := rr.Spec.Sentinel.ExistingPasswordSecret; secret != nil {
		// REDISCLI_AUTH lets the probes authenticate without a password on
		// the command line, as on the Redis pods.
		envs = append(envs, secretEnvVar("REDIS_PASSWORD", secret), secretEnvVar("REDISCLI_AUTH", secret))
	}
	if rr.Spec.TLS != nil {
		envs = append(envs, k8sutils.GenerateSentinelTLSEnvironmentVariables(rr.Spec.TLS)...)
	}

	return envs
}

func secretEnvVar(name string, secret *commonapi.ExistingPasswordSecret) corev1.EnvVar {
	return corev1.EnvVar{
		Name: name,
		ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: *secret.Name,
				},
				Key: *secret.Key,
			},
		},
	}
}

func resolveHostnamesOrDefault(v string) string {
	if v == "" {
		return "no"
	}
	return v
}

func (r *Reconciler) sentinelMonitoredMaster(ctx context.Context, inst *rrvb2.RedisReplication, candidates []string) (string, error) {
	if r.SentinelMonitoredMaster != nil {
		return r.SentinelMonitoredMaster(ctx, inst, candidates)
	}
	return r.querySentinelMonitoredMaster(ctx, redis.NewClient(), inst, candidates)
}

func (r *Reconciler) sentinelFailoverInProgress(ctx context.Context, inst *rrvb2.RedisReplication) (bool, error) {
	if r.SentinelFailoverInProgress != nil {
		return r.SentinelFailoverInProgress(ctx, inst)
	}
	return r.querySentinelFailoverInProgress(ctx, redis.NewClient(), inst)
}

// querySentinelFailoverInProgress reports whether a Sentinel monitoring inst
// runs a failover. Only the leader of a failover reports it, so one Sentinel
// is enough; unreachable Sentinels are skipped.
func (r *Reconciler) querySentinelFailoverInProgress(ctx context.Context, redisClient redis.Client, inst *rrvb2.RedisReplication) (bool, error) {
	voters, err := r.linkedSentinelVoters(ctx, inst)
	if err != nil || voters == nil {
		return false, err
	}
	for _, sentinelPod := range voters.pods {
		if !k8sutils.IsRedisPodProbeable(&sentinelPod) {
			continue
		}
		fields, err := redisClient.Connect(r.sentinelConnectionInfo(ctx, inst, voters, sentinelPod)).SentinelMaster(ctx, voters.masterName)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, ctxErr
			}
			log.FromContext(ctx).V(1).Info("Failed to read sentinel master, skipping sentinel pod", "pod", sentinelPod.Name, "error", err)
			continue
		}
		if redis.SentinelFailoverInProgress(fields) {
			return true, nil
		}
	}
	return false, nil
}

func (r *Reconciler) sentinelCanDecide(ctx context.Context, inst *rrvb2.RedisReplication) (bool, error) {
	if r.SentinelCanDecide != nil {
		return r.SentinelCanDecide(ctx, inst)
	}
	return r.querySentinelCanDecide(ctx, redis.NewClient(), inst)
}

// querySentinelCanDecide reports whether a quorum of the Sentinels monitoring
// inst is configured: they monitor a real address, neither the 0.0.0.0
// bootstrap placeholder nor their own IP (#1774). Sentinels without state
// cannot fail over, so the operator has to elect the master in their place.
func (r *Reconciler) querySentinelCanDecide(ctx context.Context, redisClient redis.Client, inst *rrvb2.RedisReplication) (bool, error) {
	voters, err := r.linkedSentinelVoters(ctx, inst)
	if err != nil || voters == nil {
		return false, err
	}
	configured := 0
	for _, sentinelPod := range voters.pods {
		if sentinelPod.Status.Phase != corev1.PodRunning || sentinelPod.Status.PodIP == "" {
			continue
		}
		fields, err := redisClient.Connect(&redis.ConnectionInfo{
			Host:     sentinelPod.Status.PodIP,
			Port:     "26379",
			Password: voters.password,
		}).SentinelMaster(ctx, voters.masterName)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, ctxErr
			}
			continue
		}
		if ip := fields["ip"]; ip != "" && ip != "0.0.0.0" && ip != sentinelPod.Status.PodIP {
			configured++
		}
	}
	return configured >= voters.quorum, nil
}

// sentinelVoters are the Sentinels that monitor a RedisReplication: the
// embedded spec.sentinel, or a standalone RedisSentinel that references it.
type sentinelVoters struct {
	pods       []corev1.Pod
	password   string
	masterName string
	quorum     int
	// tlsConfig is the client TLS config of the embedded Sentinel, built
	// from the replication's spec.TLS.
	tlsConfig *tls.Config
	// tls is the TLS configuration of a standalone RedisSentinel.
	tls *commonapi.TLSConfig
}

// sentinelConnectionInfo connects to a Sentinel pod the way its own
// controller does: the embedded Sentinel by pod IP with the replication's TLS
// config, a TLS standalone RedisSentinel by pod DNS name with its spec.TLS.
func (r *Reconciler) sentinelConnectionInfo(ctx context.Context, inst *rrvb2.RedisReplication, voters *sentinelVoters, sentinelPod corev1.Pod) *redis.ConnectionInfo {
	if voters.tls == nil {
		return &redis.ConnectionInfo{
			Host:      sentinelPod.Status.PodIP,
			Port:      "26379",
			Password:  voters.password,
			TLSConfig: voters.tlsConfig,
		}
	}
	return redishealer.SentinelConnectionInfo(ctx, r.K8sClient, sentinelPod, voters.password, voters.tls, inst.Namespace)
}

func (r *Reconciler) linkedSentinelVoters(ctx context.Context, inst *rrvb2.RedisReplication) (*sentinelVoters, error) {
	if inst.EnableSentinel() {
		password, err := r.sentinelPassword(ctx, inst)
		if err != nil {
			return nil, fmt.Errorf("get sentinel password secret: %w", err)
		}
		tlsConfig, err := r.sentinelTLSConfig(ctx, inst)
		if err != nil {
			return nil, err
		}
		pods, err := r.getSentinelPods(ctx, inst)
		if err != nil {
			return nil, fmt.Errorf("get sentinel pods: %w", err)
		}
		return &sentinelVoters{
			pods:       pods.Items,
			password:   password,
			tlsConfig:  tlsConfig,
			masterName: masterGroupName,
			quorum:     int(inst.Spec.Sentinel.Size/2) + 1,
		}, nil
	}

	rs, err := r.linkedStandaloneSentinel(ctx, inst)
	if err != nil || rs == nil {
		return nil, err
	}
	password, err := r.secretPassword(ctx, inst.Namespace, rs.Spec.KubernetesConfig.ExistingPasswordSecret)
	if err != nil {
		return nil, fmt.Errorf("get sentinel password secret of %s: %w", rs.Name, err)
	}
	sts, err := r.K8sClient.AppsV1().StatefulSets(rs.Namespace).Get(ctx, rs.GetStatefulSetName(), metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get sentinel statefulset of %s: %w", rs.Name, err)
	}
	selector, err := metav1.LabelSelectorAsSelector(sts.Spec.Selector)
	if err != nil {
		return nil, fmt.Errorf("parse sentinel selector of %s: %w", rs.Name, err)
	}
	pods, err := r.K8sClient.CoreV1().Pods(rs.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return nil, fmt.Errorf("get sentinel pods of %s: %w", rs.Name, err)
	}
	size := int32(1)
	if rs.Spec.Size != nil {
		size = *rs.Spec.Size
	}
	return &sentinelVoters{
		pods:       pods.Items,
		password:   password,
		masterName: rs.Spec.RedisSentinelConfig.MasterGroupName,
		tls:        rs.Spec.TLS,
		quorum:     int(size/2) + 1,
	}, nil
}

// linkedStandaloneSentinel returns the RedisSentinel that monitors inst, or nil.
func (r *Reconciler) linkedStandaloneSentinel(ctx context.Context, inst *rrvb2.RedisReplication) (*rsvb2.RedisSentinel, error) {
	var sentinels rsvb2.RedisSentinelList
	if err := r.List(ctx, &sentinels, client.InNamespace(inst.Namespace)); err != nil {
		return nil, fmt.Errorf("list redis sentinels: %w", err)
	}
	for i := range sentinels.Items {
		rs := &sentinels.Items[i]
		if rs.Spec.RedisSentinelConfig != nil && rs.Spec.RedisSentinelConfig.RedisReplicationName == inst.Name {
			return rs, nil
		}
	}
	return nil, nil
}

// querySentinelMonitoredMaster returns the candidate that a quorum of the
// Sentinels monitoring inst reports as master, or "" if there is none or no
// Sentinel monitors inst.
func (r *Reconciler) querySentinelMonitoredMaster(ctx context.Context, redisClient redis.Client, inst *rrvb2.RedisReplication, candidates []string) (string, error) {
	voters, err := r.linkedSentinelVoters(ctx, inst)
	if err != nil {
		return "", err
	}
	if voters == nil {
		return "", nil
	}

	// Sentinel reports the master by IP, or by hostname when hostnames are announced.
	podByAddress := make(map[string]string, 2*len(candidates))
	for _, podName := range candidates {
		pod, err := r.K8sClient.CoreV1().Pods(inst.Namespace).Get(ctx, podName, metav1.GetOptions{})
		if err != nil {
			return "", fmt.Errorf("get pod %s: %w", podName, err)
		}
		podByAddress[replicationPodHostname(inst, podName)] = podName
		if pod.Status.PodIP != "" {
			podByAddress[pod.Status.PodIP] = podName
		}
	}

	votes := make(map[string]int, len(candidates))
	for _, sentinelPod := range voters.pods {
		if !k8sutils.IsRedisPodProbeable(&sentinelPod) {
			continue
		}
		info, err := redisClient.Connect(r.sentinelConnectionInfo(ctx, inst, voters, sentinelPod)).GetInfoSentinel(ctx)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return "", ctxErr
			}
			log.FromContext(ctx).V(1).Info("Failed to read sentinel info, skipping sentinel pod", "pod", sentinelPod.Name, "error", err)
			continue
		}
		if podName := podByAddress[sentinelReportedMasterHost(info, voters.masterName)]; podName != "" {
			votes[podName]++
		}
	}

	for _, podName := range candidates {
		if votes[podName] >= voters.quorum {
			return podName, nil
		}
	}
	return "", nil
}

func sentinelReportedMasterHost(info *redis.InfoSentinelResult, masterName string) string {
	if info == nil {
		return ""
	}
	for _, master := range info.Masters {
		if master.Name == masterName {
			return sentinelAddressHost(master.Address)
		}
	}
	return ""
}

func sentinelAddressHost(address string) string {
	if host, _, err := net.SplitHostPort(address); err == nil {
		return host
	}
	if i := strings.LastIndex(address, ":"); i >= 0 {
		return strings.Trim(address[:i], "[]")
	}
	return address
}

func (r *Reconciler) sentinelPassword(ctx context.Context, inst *rrvb2.RedisReplication) (string, error) {
	return r.secretPassword(ctx, inst.Namespace, inst.Spec.Sentinel.ExistingPasswordSecret)
}

// sentinelTLSConfig returns the client TLS config for operator connections to
// the embedded Sentinel, or nil when the replication does not use TLS. With
// spec.TLS the Sentinel pods only listen on TLS and require a client
// certificate, so a config that cannot be built is an error, not a reason to
// fall back to plain TCP. The peer must chain to the secret's CA: a secret
// without one is an error, never a fallback to the system trust store. The
// secret is read on every call, so a reissued certificate is used from the
// next reconcile on.
func (r *Reconciler) sentinelTLSConfig(ctx context.Context, inst *rrvb2.RedisReplication) (*tls.Config, error) {
	tlsConfig, err := k8sutils.GetSentinelTLSConfig(ctx, r.K8sClient, inst.Namespace, inst.Spec.TLS)
	if err != nil {
		return nil, fmt.Errorf("build sentinel TLS config: %w", err)
	}
	return tlsConfig, nil
}

func (r *Reconciler) masterPassword(ctx context.Context, inst *rrvb2.RedisReplication) (string, error) {
	return r.secretPassword(ctx, inst.Namespace, inst.Spec.KubernetesConfig.ExistingPasswordSecret)
}

func (r *Reconciler) secretPassword(ctx context.Context, namespace string, ref *commonapi.ExistingPasswordSecret) (string, error) {
	if ref == nil {
		return "", nil
	}
	secret, err := r.K8sClient.CoreV1().Secrets(namespace).Get(ctx, *ref.Name, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	return string(secret.Data[*ref.Key]), nil
}

func replicationPodHostname(inst *rrvb2.RedisReplication, podName string) string {
	return fmt.Sprintf(
		"%s.%s.%s.svc.%s",
		podName,
		common.GetHeadlessServiceNameFromPodName(podName),
		inst.Namespace,
		envs.GetServiceDNSDomain(),
	)
}
