package redisreplication

import (
	"context"
	"crypto/tls"
	"fmt"
	"strconv"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	rsvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redissentinel/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/poddisruptionbudget"
	redishealer "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/redis"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/service"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/statefulset"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/envs"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/features"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/util/maps"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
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

	// The Sentinel Service is headless, so both the generic service annotations
	// and the headless-specific ones apply; the latter win on conflicts.
	var annotations map[string]string
	if merged := maps.Merge(
		rr.Spec.Sentinel.GetServiceAnnotations(),
		rr.Spec.Sentinel.GetHeadlessServiceAnnotations(),
	); len(merged) > 0 {
		annotations = merged
	}

	return corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        rr.SentinelHLService(),
			Namespace:   rr.Namespace,
			Labels:      labels,
			Annotations: annotations,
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
	// sentinelExporterContainerName is the name the exporter container has
	// in the pods of the other kinds.
	sentinelExporterContainerName = "redis-exporter"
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

func embeddedSentinelPassword(rr *rrvb2.RedisReplication) *commonapi.ExistingPasswordSecret {
	if !rr.EnableSentinel() {
		return nil
	}
	return rr.Spec.Sentinel.ExistingPasswordSecret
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
		SelectorLabels:  common.GetRedisStableLabels(rr.SentinelStatefulSet(), common.SetupTypeSentinel, "sentinel"),
		PodTemplateSpec: buildSentinelPodTemplate(rr, labels),
		UpdateStrategy:  rr.Spec.Sentinel.UpdateStrategy,
	})
}

func (r *Reconciler) isSentinelStatefulSetReady(ctx context.Context, inst *rrvb2.RedisReplication) bool {
	name := inst.SentinelStatefulSet()
	if r.IsStatefulSetReady(ctx, inst.Namespace, name) {
		return true
	}
	if inst.Spec.Sentinel.UpdateStrategy.Type != appsv1.OnDeleteStatefulSetStrategyType || r.K8sClient == nil {
		return false
	}
	sts, err := r.K8sClient.AppsV1().StatefulSets(inst.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false
	}
	return statefulset.IsReady(sts)
}

// sentinelAnnotations returns the annotations of the Sentinel StatefulSet and
// its pod template. Like the Redis StatefulSet, they carry the annotations of
// the RedisReplication, without spec.sentinel.ignoreAnnotations, so that a
// tool keyed on them, such as Reloader restarting the pods when the TLS
// secret is reissued, covers the Sentinel pods as well.
func sentinelAnnotations(rr *rrvb2.RedisReplication) map[string]string {
	return k8sutils.GenerateStatefulSetAnnotations(rr.ObjectMeta, rr.Spec.Sentinel.IgnoreAnnotations)
}

// newSentinelPodDisruptionBudget returns the budget for the Sentinel pods,
// named after their StatefulSet. With neither maxUnavailable nor minAvailable
// set it keeps a majority of the Sentinels, the quorum failover needs.
func newSentinelPodDisruptionBudget(rr *rrvb2.RedisReplication) policyv1.PodDisruptionBudget {
	labels := common.GetRedisLabels(
		rr.SentinelStatefulSet(),
		common.SetupTypeSentinel,
		"sentinel",
		rr.GetLabels(),
	)
	pdb := policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{
			Name:      rr.SentinelStatefulSet(),
			Namespace: rr.Namespace,
			Labels:    labels,
		},
		Spec: policyv1.PodDisruptionBudgetSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app":  rr.SentinelStatefulSet(),
					"role": "sentinel",
				},
			},
		},
	}
	params := rr.Spec.Sentinel.PodDisruptionBudget
	switch {
	case params.MaxUnavailable != nil:
		pdb.Spec.MaxUnavailable = ptr.To(intstr.FromInt32(*params.MaxUnavailable))
	case params.MinAvailable != nil:
		pdb.Spec.MinAvailable = ptr.To(intstr.FromInt32(*params.MinAvailable))
	default:
		pdb.Spec.MinAvailable = ptr.To(intstr.FromInt32(rr.Spec.Sentinel.Size/2 + 1))
	}
	return pdb
}

// reconcileSentinelPodDisruptionBudget creates the Sentinel budget when it is
// enabled and removes it once it is disabled or Sentinel is turned off.
func (r *Reconciler) reconcileSentinelPodDisruptionBudget(ctx context.Context, rr *rrvb2.RedisReplication) error {
	if rr.EnableSentinel() {
		if params := rr.Spec.Sentinel.PodDisruptionBudget; params != nil && params.Enabled {
			_, err := poddisruptionbudget.Reconcile(ctx, r.Client, newSentinelPodDisruptionBudget(rr), rr)
			return err
		}
	}
	return poddisruptionbudget.Delete(ctx, r.Client, rr.Namespace, rr.SentinelStatefulSet(), rr)
}

func sentinelMetricsServiceName(rr *rrvb2.RedisReplication) string {
	return rr.SentinelStatefulSet() + "-metrics"
}

// sentinelExporter returns spec.sentinel.redisExporter while it is enabled.
// It is only called for a RedisReplication with Sentinel enabled.
func sentinelExporter(rr *rrvb2.RedisReplication) *commonapi.RedisExporter {
	if exporter := rr.Spec.Sentinel.RedisExporter; exporter != nil && exporter.Enabled {
		return exporter
	}
	return nil
}

func sentinelExporterPort(exporter *commonapi.RedisExporter) int {
	return ptr.Deref(exporter.Port, common.RedisExporterPort)
}

// newSentinelMetricsService returns the Service for the exporter port of the
// Sentinel pods. It uses the selector of the Sentinel StatefulSet, so it never
// selects the Redis pods.
func newSentinelMetricsService(rr *rrvb2.RedisReplication, exporter *commonapi.RedisExporter) corev1.Service {
	return *k8sutils.GenerateMetricsService(
		rr.Namespace,
		sentinelMetricsServiceName(rr),
		common.GetRedisStableLabels(rr.SentinelStatefulSet(), common.SetupTypeSentinel, "sentinel"),
		sentinelExporterPort(exporter),
	)
}

// reconcileSentinelMetricsService creates the Sentinel metrics Service while
// the exporter is enabled and deletes it otherwise. A Service of that name
// that the RedisReplication does not control is left alone.
func (r *Reconciler) reconcileSentinelMetricsService(ctx context.Context, rr *rrvb2.RedisReplication) error {
	if rr.EnableSentinel() {
		if exporter := sentinelExporter(rr); exporter != nil {
			_, err := service.ReconcileControlled(ctx, r.Client, newSentinelMetricsService(rr, exporter), rr)
			return err
		}
	}
	return service.Delete(ctx, r.Client, rr.Namespace, sentinelMetricsServiceName(rr), rr)
}

// reconcileSentinelMetricsServiceBestEffort logs a failure instead of
// returning it: the Service only serves scrapes and must not block Sentinel
// and replication management. It is retried on the next reconcile.
func (r *Reconciler) reconcileSentinelMetricsServiceBestEffort(ctx context.Context, rr *rrvb2.RedisReplication) {
	if err := r.reconcileSentinelMetricsService(ctx, rr); err != nil {
		log.FromContext(ctx).Error(err, "Could not reconcile the Sentinel metrics Service, continuing without it",
			"service", sentinelMetricsServiceName(rr))
	}
}

func buildSentinelPodTemplate(rr *rrvb2.RedisReplication, labels map[string]string) corev1.PodTemplateSpec {
	sentinel := rr.Spec.Sentinel
	spec := corev1.PodSpec{
		Containers:                    []corev1.Container{buildSentinelContainer(rr)},
		Affinity:                      sentinel.Affinity,
		Tolerations:                   ptr.Deref(sentinel.Tolerations, nil),
		NodeSelector:                  sentinel.NodeSelector,
		TopologySpreadConstraints:     sentinel.TopologySpreadConstraints,
		SecurityContext:               sentinel.PodSecurityContext,
		PriorityClassName:             sentinel.PriorityClassName,
		TerminationGracePeriodSeconds: sentinel.TerminationGracePeriodSeconds,
		ImagePullSecrets:              ptr.Deref(sentinel.ImagePullSecrets, nil),
		ServiceAccountName:            ptr.Deref(sentinel.ServiceAccountName, ""),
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
	if exporter := sentinelExporter(rr); exporter != nil {
		spec.Containers = append(spec.Containers, buildSentinelExporterContainer(rr, exporter))
	}
	if features.Enabled(features.GenerateConfigInInitContainer) {
		spec.InitContainers = []corev1.Container{buildSentinelConfigInitContainer(rr)}
		spec.Volumes = append(spec.Volumes, k8sutils.SentinelInitConfig().Volume)
	}

	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels:      labels,
			Annotations: sentinelAnnotations(rr),
		},
		Spec: spec,
	}
}

// buildSentinelConfigInitContainer returns the init container that renders
// sentinel.conf into the config volume. It writes no "sentinel monitor" line:
// the controller registers the master. It reuses the security context and
// resources of the Sentinel container.
func buildSentinelConfigInitContainer(rr *rrvb2.RedisReplication) corev1.Container {
	container := k8sutils.SentinelInitConfig().InitContainer
	container.Env = buildSentinelEnv(rr)
	container.SecurityContext = rr.Spec.Sentinel.SecurityContext
	if rr.Spec.Sentinel.Resources != nil {
		container.Resources = *rr.Spec.Sentinel.Resources
	}
	if rr.Spec.TLS != nil {
		// Only a file that exists is included in sentinel.conf.
		container.VolumeMounts = append(container.VolumeMounts,
			corev1.VolumeMount{Name: sentinelTLSConfigVolume, MountPath: sentinelExternalConfigPath, ReadOnly: true},
		)
	}
	return container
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
	if features.Enabled(features.GenerateConfigInInitContainer) {
		// Start from the sentinel.conf the init container rendered. The image
		// entrypoint must not run: on a container restart it would append a
		// second "sentinel monitor" line and Sentinel would exit with
		// "Duplicate master name".
		cfg := k8sutils.SentinelInitConfig()
		container.Command, container.Args = cfg.Command, cfg.Args
		container.VolumeMounts = append(container.VolumeMounts, cfg.VolumeMount)
	}
	return container
}

// buildSentinelExporterContainer returns the redis-exporter sidecar. It
// scrapes the Sentinel of its own pod, with the Sentinel password and, under
// TLS, a client certificate. It has no probes; the pod is still not Ready
// while the container cannot start.
func buildSentinelExporterContainer(rr *rrvb2.RedisReplication, exporter *commonapi.RedisExporter) corev1.Container {
	container := corev1.Container{
		Name:            sentinelExporterContainerName,
		Image:           exporter.Image,
		ImagePullPolicy: exporter.ImagePullPolicy,
		Env: k8sutils.GenerateExporterEnvironmentVariables(
			exporter, common.SentinelPort, rr.Spec.TLS, rr.Spec.Sentinel.ExistingPasswordSecret,
		),
		Ports: []corev1.ContainerPort{
			{
				Name:          common.RedisExporterPortName,
				ContainerPort: int32(sentinelExporterPort(exporter)),
				Protocol:      corev1.ProtocolTCP,
			},
		},
		SecurityContext: exporter.SecurityContext,
	}
	if exporter.Resources != nil {
		container.Resources = *exporter.Resources
	}
	if rr.Spec.TLS != nil {
		container.VolumeMounts = []corev1.VolumeMount{
			{Name: sentinelTLSVolumeName, MountPath: sentinelTLSMountPath, ReadOnly: true},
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
					Name: ptr.Deref(secret.Name, ""),
				},
				Key: ptr.Deref(secret.Key, ""),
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

func (r *Reconciler) observeSentinels(ctx context.Context, inst *rrvb2.RedisReplication, readReplicas bool) (*redishealer.SentinelObservation, error) {
	voters, err := r.linkedSentinelVoters(ctx, inst)
	if err != nil || voters == nil {
		return nil, err
	}
	pods, err := redishealer.PodsOfStatefulSet(ctx, r.K8sClient, inst.Namespace, inst.RedisStatefulSet())
	if err != nil {
		return nil, err
	}
	obs, err := redishealer.ObserveSentinels(ctx, r.sentinelRedisClient(), voters, pods, readReplicas)
	return &obs, err
}

func (r *Reconciler) sentinelRedisClient() redis.Client {
	if r.sentinelClient != nil {
		return r.sentinelClient
	}
	return redis.NewClient()
}

func (r *Reconciler) linkedSentinelVoters(ctx context.Context, inst *rrvb2.RedisReplication) (*redishealer.SentinelVoters, error) {
	if !inst.EnableSentinel() {
		rs, err := r.linkedStandaloneSentinel(ctx, inst)
		if err != nil || rs == nil {
			return nil, err
		}
		return redishealer.StandaloneSentinelVoters(ctx, r.K8sClient, rs)
	}
	password, err := r.sentinelPassword(ctx, inst)
	if err != nil {
		return nil, fmt.Errorf("get sentinel password: %w", err)
	}
	cfg, err := r.sentinelTLSConfig(ctx, inst)
	if err != nil {
		return nil, err
	}
	pods, err := redishealer.PodsOfStatefulSet(ctx, r.K8sClient, inst.Namespace, inst.SentinelStatefulSet())
	if err != nil {
		return nil, err
	}
	return &redishealer.SentinelVoters{
		Pods:         pods,
		ExpectedSize: int(inst.Spec.Sentinel.Size),
		Group:        masterGroupName,
		Password:     password,
		TLS:          cfg,
	}, nil
}

// linkedStandaloneSentinel returns the RedisSentinel that monitors inst, or nil.
func (r *Reconciler) linkedStandaloneSentinel(ctx context.Context, inst *rrvb2.RedisReplication) (*rsvb2.RedisSentinel, error) {
	if r.Client == nil {
		return nil, fmt.Errorf("cannot look up RedisSentinels without a Kubernetes client")
	}
	var sentinels rsvb2.RedisSentinelList
	if err := r.List(ctx, &sentinels, client.InNamespace(inst.Namespace)); err != nil {
		return nil, fmt.Errorf("list redis sentinels: %w", err)
	}
	var linked *rsvb2.RedisSentinel
	for i := range sentinels.Items {
		rs := &sentinels.Items[i]
		if !rs.DeletionTimestamp.IsZero() || rs.Spec.RedisSentinelConfig == nil || rs.Spec.RedisSentinelConfig.RedisReplicationName != inst.Name {
			continue
		}
		if linked != nil {
			return nil, fmt.Errorf("multiple active RedisSentinels (%s and %s) reference replication %s", linked.Name, rs.Name, inst.Name)
		}
		linked = rs
	}
	return linked, nil
}

func (r *Reconciler) electedCandidate(ctx context.Context, inst *rrvb2.RedisReplication, candidates []string, host string) (string, error) {
	for _, name := range candidates {
		pod, err := r.K8sClient.CoreV1().Pods(inst.Namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return "", fmt.Errorf("get pod %s: %w", name, err)
		}
		if redishealer.SentinelHostMatchesPod(host, inst.Namespace, pod) {
			return name, nil
		}
	}
	return "", fmt.Errorf("%w: no observed master matches %s", redishealer.ErrElectedMasterUnverified, host)
}

func (r *Reconciler) sentinelPassword(ctx context.Context, inst *rrvb2.RedisReplication) (string, error) {
	return redishealer.GetRawPassword(ctx, r.K8sClient, inst.Namespace, inst.Spec.Sentinel.ExistingPasswordSecret)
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
	return redishealer.GetPassword(ctx, r.K8sClient, inst.Namespace, inst.Spec.KubernetesConfig.ExistingPasswordSecret)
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
