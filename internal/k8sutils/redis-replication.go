package k8sutils

import (
	"context"
	"fmt"
	"slices"

	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	rsvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redissentinel/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/util/maps"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// CreateReplicationService method will create replication service for Redis
func CreateReplicationService(ctx context.Context, cr *rrvb2.RedisReplication, cl kubernetes.Interface) error {
	labels := getRedisLabels(cr.Name, replication, "replication", cr.Labels)

	epp := metricsPortProvider(cr.Spec.RedisExporter)
	annotations := generateServiceAnots(cr.ObjectMeta, nil, epp)
	objectMetaInfo := generateObjectMetaInformation(cr.Name, cr.Namespace, labels, annotations)
	headlessObjectMetaInfo := generateObjectMetaInformation(
		cr.Name+"-headless",
		cr.Namespace,
		labels,
		generateServiceAnots(cr.ObjectMeta, cr.Spec.KubernetesConfig.GetHeadlessServiceAnnotations(), epp),
	)
	additionalObjectMetaInfo := generateObjectMetaInformation(cr.Name+"-additional", cr.Namespace, labels, generateServiceAnots(cr.ObjectMeta, cr.Spec.KubernetesConfig.GetServiceAnnotations(), epp))
	masterLabels := maps.Merge(
		labels, map[string]string{common.RedisRoleLabelKey: common.RedisRoleLabelMaster},
	)
	replicaLabels := maps.Merge(
		labels, map[string]string{common.RedisRoleLabelKey: common.RedisRoleLabelSlave},
	)
	masterObjectMetaInfo := generateObjectMetaInformation(cr.MasterService(), cr.Namespace, masterLabels, annotations)
	replicaObjectMetaInfo := generateObjectMetaInformation(cr.Name+"-replica", cr.Namespace, replicaLabels, annotations)

	if err := CreateOrUpdateService(ctx, cr.Namespace, headlessObjectMetaInfo, redisReplicationAsOwner(cr), disableMetrics, true, "ClusterIP", common.RedisPort, cl); err != nil {
		log.FromContext(ctx).Error(err, "Cannot create replication headless service for Redis")
		return err
	}
	if err := CreateOrUpdateService(ctx, cr.Namespace, objectMetaInfo, redisReplicationAsOwner(cr), epp, false, "ClusterIP", common.RedisPort, cl); err != nil {
		log.FromContext(ctx).Error(err, "Cannot create replication service for Redis")
		return err
	}
	if err := CreateOrUpdateService(ctx, cr.Namespace, additionalObjectMetaInfo, redisReplicationAsOwner(cr), disableMetrics, false, cr.Spec.KubernetesConfig.GetServiceType(), common.RedisPort, cl); err != nil {
		log.FromContext(ctx).Error(err, "Cannot create additional service for Redis Replication")
		return err
	}
	if err := CreateOrUpdateService(ctx, cr.Namespace, masterObjectMetaInfo, redisReplicationAsOwner(cr), disableMetrics, false, "ClusterIP", common.RedisPort, cl); err != nil {
		log.FromContext(ctx).Error(err, "Cannot create master service for Redis")
		return err
	}
	if err := CreateOrUpdateService(ctx, cr.Namespace, replicaObjectMetaInfo, redisReplicationAsOwner(cr), disableMetrics, false, "ClusterIP", common.RedisPort, cl); err != nil {
		log.FromContext(ctx).Error(err, "Cannot create replica service for Redis")
		return err
	}
	exporterPort, exporterEnabled := epp()
	selectorLabels := getRedisStableLabels(cr.Name, string(replication), "replication")
	if err := ReconcileMetricsService(ctx, cr.Namespace, cr.Name+"-metrics", selectorLabels, redisReplicationAsOwner(cr), exporterPort, exporterEnabled, cl); err != nil {
		log.FromContext(ctx).Error(err, "Cannot reconcile metrics service for Redis Replication")
		return err
	}

	return nil
}

// CreateReplicationRedis will create a replication redis setup
func CreateReplicationRedis(ctx context.Context, cr *rrvb2.RedisReplication, cl kubernetes.Interface, ctrlClient client.Client) error {
	stateFulName := cr.Name
	labels := getRedisLabels(cr.Name, replication, "replication", cr.Labels)
	annotations := generateStatefulSetsAnots(cr.ObjectMeta, cr.Spec.KubernetesConfig.IgnoreAnnotations)
	objectMetaInfo := generateObjectMetaInformation(stateFulName, cr.Namespace, labels, annotations)

	err := CreateOrUpdateStateFul(
		ctx,
		cl,
		cr.GetNamespace(),
		objectMetaInfo,
		generateRedisReplicationParams(cr),
		redisReplicationAsOwner(cr),
		generateRedisReplicationInitContainerParams(cr),
		generateRedisReplicationContainerParams(ctx, cr, ctrlClient),
		cr.Spec.Sidecars,
	)
	if err != nil {
		log.FromContext(ctx).Error(err, "Cannot create replication statefulset for Redis")
		return err
	}
	return nil
}

func generateRedisReplicationParams(cr *rrvb2.RedisReplication) statefulSetParameters {
	replicas := cr.Spec.GetReplicationCounts("Replication")
	var minreadyseconds int32 = 0
	if cr.Spec.KubernetesConfig.MinReadySeconds != nil {
		minreadyseconds = *cr.Spec.KubernetesConfig.MinReadySeconds
	}
	res := statefulSetParameters{
		Replicas:                             &replicas,
		ClusterMode:                          false,
		NodeConfVolume:                       false,
		NodeSelector:                         cr.Spec.NodeSelector,
		PodSecurityContext:                   cr.Spec.PodSecurityContext,
		PriorityClassName:                    cr.Spec.PriorityClassName,
		Affinity:                             cr.Spec.Affinity,
		Tolerations:                          cr.Spec.Tolerations,
		TopologySpreadConstraints:            cr.Spec.TopologySpreadConstrains,
		TerminationGracePeriodSeconds:        cr.Spec.TerminationGracePeriodSeconds,
		UpdateStrategy:                       cr.Spec.KubernetesConfig.UpdateStrategy,
		PersistentVolumeClaimRetentionPolicy: cr.Spec.KubernetesConfig.PersistentVolumeClaimRetentionPolicy,
		IgnoreAnnotations:                    cr.Spec.KubernetesConfig.IgnoreAnnotations,
		MinReadySeconds:                      minreadyseconds,
	}

	if cr.Spec.PodManagementPolicy != nil {
		res.PodManagementPolicy = cr.Spec.PodManagementPolicy
	}

	if cr.Spec.KubernetesConfig.ImagePullSecrets != nil {
		res.ImagePullSecrets = cr.Spec.KubernetesConfig.ImagePullSecrets
	}
	if cr.Spec.Storage != nil {
		res.PersistentVolumeClaim = cr.Spec.Storage.VolumeClaimTemplate
	}
	if cr.Spec.RedisConfig != nil {
		res.ExternalConfig = cr.Spec.RedisConfig.AdditionalRedisConfig
	}
	if cr.Spec.RedisExporter != nil {
		res.EnableMetrics = cr.Spec.RedisExporter.Enabled
	}
	if cr.Spec.ServiceAccountName != nil {
		res.ServiceAccountName = cr.Spec.ServiceAccountName
	}
	if value, found := cr.GetAnnotations()[common.AnnotationKeyRecreateStatefulset]; found && value == "true" {
		res.RecreateStatefulSet = true
		res.RecreateStatefulsetStrategy = getDeletionPropagationStrategy(cr.GetAnnotations())
	}
	return res
}

func generateRedisReplicationContainerParams(ctx context.Context, cr *rrvb2.RedisReplication, ctrlClient client.Client) containerParameters {
	trueProperty := true
	falseProperty := false
	containerProp := containerParameters{
		Role:            "replication",
		Image:           cr.Spec.KubernetesConfig.Image,
		ImagePullPolicy: cr.Spec.KubernetesConfig.ImagePullPolicy,
		Resources:       cr.Spec.KubernetesConfig.Resources,
		SecurityContext: cr.Spec.SecurityContext,
		Port:            ptr.To(common.RedisPort),
		HostPort:        cr.Spec.HostPort,
		ReadinessProbe:  cr.Spec.ReadinessProbe,
		LivenessProbe:   cr.Spec.LivenessProbe,
		TLSConfig:       cr.Spec.TLS,
		ACLConfig:       cr.Spec.ACL,
	}
	if cr.Spec.RedisConfig != nil {
		containerProp.MaxMemoryPercentOfLimit = cr.Spec.RedisConfig.MaxMemoryPercentOfLimit
	}
	if cr.Spec.Storage != nil {
		containerProp.AdditionalVolume = cr.Spec.Storage.VolumeMount.Volume
		containerProp.AdditionalMountPath = cr.Spec.Storage.VolumeMount.MountPath
	}

	if cr.Spec.KubernetesConfig.ExistingPasswordSecret != nil {
		containerProp.EnabledPassword = &trueProperty
		containerProp.SecretName = cr.Spec.KubernetesConfig.ExistingPasswordSecret.Name
		containerProp.SecretKey = cr.Spec.KubernetesConfig.ExistingPasswordSecret.Key
	} else {
		containerProp.EnabledPassword = &falseProperty
	}
	if exporter := cr.Spec.RedisExporter; exporter != nil {
		containerProp.RedisExporterImage = exporter.Image
		containerProp.RedisExporterImagePullPolicy = exporter.ImagePullPolicy
		containerProp.RedisExporterSecurityContext = exporter.SecurityContext
		containerProp.RedisExporterResources = exporter.Resources
		containerProp.RedisExporterEnv = exporter.EnvVars
	}
	if storageHasVolumeClaimTemplate(cr.Spec.Storage) {
		containerProp.PersistenceEnabled = &trueProperty
	}
	if cr.EnableSentinel() {
		containerProp.SentinelService = cr.SentinelHLService()
		containerProp.SentinelMasterName = cr.SentinelMasterName()
		containerProp.SentinelPort = 26379
		containerProp.SentinelHosts = sentinelPodHosts(cr)
		containerProp.SentinelPasswordSecret = cr.Spec.Sentinel.ExistingPasswordSecret
		containerProp.PreStopWaitSeconds = preStopWaitSeconds(cr.Spec.TerminationGracePeriodSeconds)
	}
	containerProp.EnvVars = replicationContainerEnvVars(ctx, ctrlClient, cr)
	return containerProp
}

func replicationContainerEnvVars(ctx context.Context, ctrlClient client.Client, cr *rrvb2.RedisReplication) *[]corev1.EnvVar {
	resolve, announce := sentinelHostnameSettings(ctx, ctrlClient, cr)
	env := slices.Clone(ptr.Deref(cr.Spec.EnvVars, nil))
	env = append(env,
		corev1.EnvVar{Name: "RESOLVE_HOSTNAMES", Value: resolve},
		corev1.EnvVar{Name: "ANNOUNCE_HOSTNAMES", Value: announce},
	)
	return &env
}

func sentinelHostnameSettings(ctx context.Context, ctrlClient client.Client, cr *rrvb2.RedisReplication) (string, string) {
	if cr.EnableSentinel() {
		return sentinelHostnameFlag(cr.Spec.Sentinel.ResolveHostnames), sentinelHostnameFlag(cr.Spec.Sentinel.AnnounceHostnames)
	}
	if ctrlClient == nil {
		return "no", "no"
	}
	var sentinels rsvb2.RedisSentinelList
	if err := ctrlClient.List(ctx, &sentinels, client.InNamespace(cr.Namespace)); err != nil {
		log.FromContext(ctx).Error(err, "failed to list RedisSentinel, assuming hostnames are disabled")
		return "no", "no"
	}
	for i := range sentinels.Items {
		cfg := sentinels.Items[i].Spec.RedisSentinelConfig
		if cfg == nil || cfg.RedisReplicationName != cr.Name {
			continue
		}
		return sentinelHostnameFlag(cfg.ResolveHostnames), sentinelHostnameFlag(cfg.AnnounceHostnames)
	}
	return "no", "no"
}

// generateRedisReplicationInitContainerParams generates Redis Replication initcontainer information
func generateRedisReplicationInitContainerParams(cr *rrvb2.RedisReplication) initContainerParameters {
	trueProperty := true
	initcontainerProp := initContainerParameters{}

	if cr.Spec.InitContainer != nil {
		initContainer := cr.Spec.InitContainer

		initcontainerProp = initContainerParameters{
			Enabled:               initContainer.Enabled,
			Role:                  "replication",
			Image:                 initContainer.Image,
			ImagePullPolicy:       initContainer.ImagePullPolicy,
			Resources:             initContainer.Resources,
			AdditionalEnvVariable: initContainer.EnvVars,
			Command:               initContainer.Command,
			Arguments:             initContainer.Args,
			SecurityContext:       initContainer.SecurityContext,
		}

		if cr.Spec.Storage != nil {
			initcontainerProp.AdditionalVolume = cr.Spec.Storage.VolumeMount.Volume
			initcontainerProp.AdditionalMountPath = cr.Spec.Storage.VolumeMount.MountPath
		}
		if storageHasVolumeClaimTemplate(cr.Spec.Storage) {
			initcontainerProp.PersistenceEnabled = &trueProperty
		}
	}
	return initcontainerProp
}

func IsRedisReplicationReady(ctx context.Context, client kubernetes.Interface, ctrlClient client.Client, rs *rsvb2.RedisSentinel) bool {
	if _, err := GetStatefulSet(ctx, client, rs.GetNamespace(), rs.Spec.RedisSentinelConfig.RedisReplicationName); err != nil {
		return false
	}
	return getRedisReplicationMasterIP(ctx, client, rs, ctrlClient) != ""
}

func sentinelHostnameFlag(v string) string {
	if v == "" {
		return "no"
	}
	return v
}

// sentinelPodHosts returns the stable DNS name of each embedded Sentinel pod,
// <sentinel-sts>-<ordinal>.<sentinel-headless-svc>, for the preStop hook.
func sentinelPodHosts(cr *rrvb2.RedisReplication) []string {
	hosts := make([]string, 0, cr.Spec.Sentinel.Size)
	for i := range cr.Spec.Sentinel.Size {
		hosts = append(hosts, fmt.Sprintf("%s-%d.%s", cr.SentinelStatefulSet(), i, cr.SentinelHLService()))
	}
	return hosts
}
