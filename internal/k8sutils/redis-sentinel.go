package k8sutils

import (
	"context"
	"errors"

	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	rsvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redissentinel/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// RedisSentinelSTS is a interface to call Redis Statefulset function
type RedisSentinelSTS struct {
	RedisStateFulType             string
	ExternalConfig                *string
	Affinity                      *corev1.Affinity `json:"affinity,omitempty"`
	TerminationGracePeriodSeconds *int64           `json:"terminationGracePeriodSeconds,omitempty" protobuf:"varint,4,opt,name=terminationGracePeriodSeconds"`
	ReadinessProbe                *corev1.Probe
	LivenessProbe                 *corev1.Probe
}

// RedisSentinelService is a interface to call Redis Service function
type RedisSentinelService struct {
	RedisServiceRole string
}

// Redis Sentinel Create the Redis Sentinel Setup
func CreateRedisSentinel(ctx context.Context, client kubernetes.Interface, cr *rsvb2.RedisSentinel, cl kubernetes.Interface, ctrlClient client.Client) error {
	prop := RedisSentinelSTS{
		RedisStateFulType:             "sentinel",
		Affinity:                      cr.Spec.Affinity,
		ReadinessProbe:                cr.Spec.ReadinessProbe,
		LivenessProbe:                 cr.Spec.LivenessProbe,
		TerminationGracePeriodSeconds: cr.Spec.TerminationGracePeriodSeconds,
	}

	if cr.Spec.RedisSentinelConfig != nil && cr.Spec.RedisSentinelConfig.AdditionalSentinelConfig != nil {
		prop.ExternalConfig = cr.Spec.RedisSentinelConfig.AdditionalSentinelConfig
	}

	return prop.CreateRedisSentinelSetup(ctx, client, cr, cl, ctrlClient)
}

// Create RedisSentinel Service
func CreateRedisSentinelService(ctx context.Context, cr *rsvb2.RedisSentinel, cl kubernetes.Interface) error {
	prop := RedisSentinelService{
		RedisServiceRole: "sentinel",
	}
	return prop.CreateRedisSentinelService(ctx, cr, cl)
}

// Create Redis Sentinel Cluster Setup
func (service RedisSentinelSTS) CreateRedisSentinelSetup(ctx context.Context, client kubernetes.Interface, cr *rsvb2.RedisSentinel, cl kubernetes.Interface, ctrlClient client.Client) error {
	stateFulName := cr.Name + "-" + service.RedisStateFulType
	labels := getRedisLabels(stateFulName, sentinel, service.RedisStateFulType, cr.Labels)
	annotations := generateStatefulSetsAnots(cr.ObjectMeta, cr.Spec.KubernetesConfig.IgnoreAnnotations)
	objectMetaInfo := generateObjectMetaInformation(stateFulName, cr.Namespace, labels, annotations)
	podManagementPolicy, err := sentinelPodManagementPolicy(ctx, cl, cr, stateFulName)
	if err != nil {
		return err
	}
	parallelPods := podManagementPolicy == appsv1.ParallelPodManagement
	containerParams, err := generateRedisSentinelContainerParams(ctx, client, cr, service.ReadinessProbe, service.LivenessProbe, ctrlClient, parallelPods)
	if err != nil {
		return err
	}
	params := generateRedisSentinelParams(ctx, cr, service.getSentinelCount(cr), service.ExternalConfig, service.Affinity)
	params.PodManagementPolicy = ptr.To(string(podManagementPolicy))

	err = CreateOrUpdateStateFul(
		ctx,
		cl,
		cr.GetNamespace(),
		objectMetaInfo,
		params,
		redisSentinelAsOwner(cr),
		generateRedisSentinelInitContainerParams(cr),
		containerParams,
		cr.Spec.Sidecars,
	)
	if err != nil {
		log.FromContext(ctx).Error(err, "Cannot create Sentinel statefulset for Redis")
		return err
	}
	return nil
}

// Create Redis Sentile Params for the statefulset
func generateRedisSentinelParams(ctx context.Context, cr *rsvb2.RedisSentinel, replicas int32, externalConfig *string, affinity *corev1.Affinity) statefulSetParameters {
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
		Affinity:                             affinity,
		TerminationGracePeriodSeconds:        cr.Spec.TerminationGracePeriodSeconds,
		Tolerations:                          cr.Spec.Tolerations,
		TopologySpreadConstraints:            cr.Spec.TopologySpreadConstrains,
		ServiceAccountName:                   cr.Spec.ServiceAccountName,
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
	if externalConfig != nil {
		res.ExternalConfig = externalConfig
	}
	if cr.Spec.RedisExporter != nil {
		res.EnableMetrics = cr.Spec.RedisExporter.Enabled
	}
	if value, found := cr.GetAnnotations()[common.AnnotationKeyRecreateStatefulset]; found && value == "true" {
		res.RecreateStatefulSet = true
		res.RecreateStatefulsetStrategy = getDeletionPropagationStrategy(cr.GetAnnotations())
	}
	return res
}

// generateRedisSentinelInitContainerParams generates Redis sentinel initcontainer information
func generateRedisSentinelInitContainerParams(cr *rsvb2.RedisSentinel) initContainerParameters {
	initcontainerProp := initContainerParameters{}

	if cr.Spec.InitContainer != nil {
		initContainer := cr.Spec.InitContainer

		initcontainerProp = initContainerParameters{
			Enabled:               initContainer.Enabled,
			Role:                  "sentinel",
			Image:                 initContainer.Image,
			ImagePullPolicy:       initContainer.ImagePullPolicy,
			Resources:             initContainer.Resources,
			AdditionalEnvVariable: initContainer.EnvVars,
			Command:               initContainer.Command,
			Arguments:             initContainer.Args,
			SecurityContext:       initContainer.SecurityContext,
		}
		if cr.Spec.VolumeMount != nil {
			initcontainerProp.AdditionalVolume = cr.Spec.VolumeMount.Volume
			initcontainerProp.AdditionalMountPath = cr.Spec.VolumeMount.MountPath
		}
	}
	return initcontainerProp
}

// Create Redis Sentinel Statefulset Container Params
func generateRedisSentinelContainerParams(ctx context.Context, client kubernetes.Interface, cr *rsvb2.RedisSentinel, readinessProbeDef *corev1.Probe, livenessProbeDef *corev1.Probe, ctrlClient client.Client, parallelPods bool) (containerParameters, error) {
	trueProperty := true
	falseProperty := false
	containerProp := containerParameters{
		Role:                  "sentinel",
		Image:                 cr.Spec.KubernetesConfig.Image,
		ImagePullPolicy:       cr.Spec.KubernetesConfig.ImagePullPolicy,
		Resources:             cr.Spec.KubernetesConfig.Resources,
		SecurityContext:       cr.Spec.SecurityContext,
		Port:                  ptr.To(common.SentinelPort),
		HostPort:              cr.Spec.HostPort,
		AdditionalEnvVariable: getSentinelEnvVariable(cr),
	}
	if cr.Spec.EnvVars != nil {
		containerProp.EnvVars = cr.Spec.EnvVars
	}
	if cr.Spec.VolumeMount != nil {
		containerProp.AdditionalVolume = cr.Spec.VolumeMount.Volume
		containerProp.AdditionalMountPath = cr.Spec.VolumeMount.MountPath
	}
	if cr.Spec.KubernetesConfig.ExistingPasswordSecret != nil {
		containerProp.EnabledPassword = &trueProperty
		containerProp.SecretName = cr.Spec.KubernetesConfig.ExistingPasswordSecret.Name
		containerProp.SecretKey = cr.Spec.KubernetesConfig.ExistingPasswordSecret.Key
	} else {
		containerProp.EnabledPassword = &falseProperty
	}
	if cr.Spec.RedisExporter != nil {
		containerProp.RedisExporterImage = cr.Spec.RedisExporter.Image
		containerProp.RedisExporterImagePullPolicy = cr.Spec.RedisExporter.ImagePullPolicy
		containerProp.RedisExporterSecurityContext = cr.Spec.RedisExporter.SecurityContext

		if cr.Spec.RedisExporter.Resources != nil {
			containerProp.RedisExporterResources = cr.Spec.RedisExporter.Resources
		}

		if cr.Spec.RedisExporter.EnvVars != nil {
			containerProp.RedisExporterEnv = cr.Spec.RedisExporter.EnvVars
		}
	}
	containerProp.ReadinessProbe = sentinelReadinessProbe(cr, readinessProbeDef, parallelPods)
	if livenessProbeDef != nil {
		containerProp.LivenessProbe = livenessProbeDef
	}
	if cr.Spec.TLS != nil {
		containerProp.TLSConfig = cr.Spec.TLS
	}

	return containerProp, nil
}

// sentinelReadinessProbe returns the readiness probe of a standalone Sentinel.
// When the Sentinel monitors a RedisReplication, its pods start in parallel and
// the CR sets no probe handler, the default probe also requires the master
// group to resolve to a real address, so a Sentinel still at the 0.0.0.0
// bootstrap address stays out of the Service and the PodDisruptionBudget.
// Liveness keeps the PING probe: an unconfigured Sentinel is not restarted.
//
// A StatefulSet that starts its pods in order creates the next Sentinel only
// once the previous one is Ready. With this probe that needs a master the
// operator can verify, and when the Sentinel pods and the master pod are
// replaced together it has none until every Sentinel exists: the group would
// stay incomplete and the replication without a master. Such a StatefulSet
// keeps the PING probe.
func sentinelReadinessProbe(cr *rsvb2.RedisSentinel, probe *corev1.Probe, parallelPods bool) *corev1.Probe {
	if !parallelPods || cr.Spec.RedisSentinelConfig == nil || (probe != nil && probeHasHandler(probe)) {
		return probe
	}
	readiness := &corev1.Probe{}
	if probe != nil {
		readiness = probe.DeepCopy()
	}
	readiness.Exec = &corev1.ExecAction{Command: []string{"sh", "-ec", sentinelMasterReadinessScript(cr.Spec.TLS != nil)}}
	return readiness
}

// sentinelPodManagementPolicy returns the pod management policy of the
// Sentinel StatefulSet: the one it has, or the one it is created with.
//
// Sentinels need no start order, so a new StatefulSet starts its pods in
// parallel unless the spec asks otherwise. The policy of a StatefulSet that
// exists cannot be changed, so that one's policy counts, except when the spec
// sets another and the recreate annotation lets the operator replace it.
func sentinelPodManagementPolicy(ctx context.Context, cl kubernetes.Interface, cr *rsvb2.RedisSentinel, statefulSetName string) (appsv1.PodManagementPolicyType, error) {
	desired := appsv1.PodManagementPolicyType(ptr.Deref(cr.Spec.PodManagementPolicy, ""))
	if desired != "" && cr.GetAnnotations()[common.AnnotationKeyRecreateStatefulset] == "true" {
		return desired, nil
	}
	stored, err := GetStatefulSet(ctx, cl, cr.GetNamespace(), statefulSetName)
	if apierrors.IsNotFound(err) {
		if desired != "" {
			return desired, nil
		}
		return appsv1.ParallelPodManagement, nil
	}
	if err != nil {
		return "", err
	}
	current := stored.Spec.PodManagementPolicy
	if current == "" {
		current = appsv1.OrderedReadyPodManagement
	}
	if desired != "" && desired != current {
		log.FromContext(ctx).V(1).Info("PodManagementPolicy change is being ignored because the field is immutable. Consider enabling recreating the statefulset option.",
			"current", current, "desired", desired)
	}
	return current, nil
}

// Get the Count of the Sentinel
func (service RedisSentinelSTS) getSentinelCount(cr *rsvb2.RedisSentinel) int32 {
	return cr.Spec.GetSentinelCounts(service.RedisStateFulType)
}

// Create the Service for redis sentinel
func (service RedisSentinelService) CreateRedisSentinelService(ctx context.Context, cr *rsvb2.RedisSentinel, cl kubernetes.Interface) error {
	serviceName := cr.Name + "-" + service.RedisServiceRole
	labels := getRedisLabels(serviceName, sentinel, service.RedisServiceRole, cr.Labels)
	epp := metricsPortProvider(cr.Spec.RedisExporter)
	annotations := generateServiceAnots(cr.ObjectMeta, nil, epp)
	objectMetaInfo := generateObjectMetaInformation(serviceName, cr.Namespace, labels, annotations)
	headlessObjectMetaInfo := generateObjectMetaInformation(serviceName+"-headless", cr.Namespace, labels, generateServiceAnots(cr.ObjectMeta, cr.Spec.KubernetesConfig.GetHeadlessServiceAnnotations(), epp))
	additionalObjectMetaInfo := generateObjectMetaInformation(serviceName+"-additional", cr.Namespace, labels, generateServiceAnots(cr.ObjectMeta, cr.Spec.KubernetesConfig.GetServiceAnnotations(), epp))

	err := CreateOrUpdateService(ctx, cr.Namespace, headlessObjectMetaInfo, redisSentinelAsOwner(cr), disableMetrics, true, "ClusterIP", common.SentinelPort, cl)
	if err != nil {
		log.FromContext(ctx).Error(err, "Cannot create headless service for Redis", "Setup.Type", service.RedisServiceRole)
		return err
	}
	err = CreateOrUpdateService(ctx, cr.Namespace, objectMetaInfo, redisSentinelAsOwner(cr), epp, false, "ClusterIP", common.SentinelPort, cl)
	if err != nil {
		log.FromContext(ctx).Error(err, "Cannot create service for Redis", "Setup.Type", service.RedisServiceRole)
		return err
	}

	err = CreateOrUpdateService(
		ctx,
		cr.Namespace,
		additionalObjectMetaInfo,
		redisSentinelAsOwner(cr),
		disableMetrics,
		false,
		cr.Spec.KubernetesConfig.GetServiceType(),
		common.SentinelPort,
		cl,
	)
	if err != nil {
		log.FromContext(ctx).Error(err, "Cannot create additional service for Redis", "Setup.Type", service.RedisServiceRole)
		return err
	}
	exporterPort, exporterEnabled := epp()
	selectorLabels := getRedisStableLabels(serviceName, string(sentinel), service.RedisServiceRole)
	if err = ReconcileMetricsService(ctx, cr.Namespace, serviceName+"-metrics", selectorLabels, redisSentinelAsOwner(cr), exporterPort, exporterEnabled, cl); err != nil {
		log.FromContext(ctx).Error(err, "Cannot reconcile metrics service for Redis", "Setup.Type", service.RedisServiceRole)
		return err
	}
	return nil
}

func getSentinelEnvVariable(cr *rsvb2.RedisSentinel) *[]corev1.EnvVar {
	if cr.Spec.RedisSentinelConfig == nil {
		return &[]corev1.EnvVar{}
	}

	envVar := &[]corev1.EnvVar{
		{
			Name:  "MASTER_GROUP_NAME",
			Value: cr.Spec.RedisSentinelConfig.MasterGroupName,
		},
		{
			Name:  "PORT",
			Value: cr.Spec.RedisSentinelConfig.RedisPort,
		},
		{
			Name:  "QUORUM",
			Value: cr.Spec.RedisSentinelConfig.Quorum,
		},
		{
			Name:  "DOWN_AFTER_MILLISECONDS",
			Value: cr.Spec.RedisSentinelConfig.DownAfterMilliseconds,
		},
		{
			Name:  "PARALLEL_SYNCS",
			Value: cr.Spec.RedisSentinelConfig.ParallelSyncs,
		},
		{
			Name:  "FAILOVER_TIMEOUT",
			Value: cr.Spec.RedisSentinelConfig.FailoverTimeout,
		},
		{
			Name:  "RESOLVE_HOSTNAMES",
			Value: cr.Spec.RedisSentinelConfig.ResolveHostnames,
		},
		{
			Name:  "ANNOUNCE_HOSTNAMES",
			Value: cr.Spec.RedisSentinelConfig.AnnounceHostnames,
		},
	}

	if cr.Spec.RedisSentinelConfig != nil && cr.Spec.RedisSentinelConfig.RedisReplicationPassword != nil {
		*envVar = append(*envVar, corev1.EnvVar{
			Name:      "MASTER_PASSWORD",
			ValueFrom: cr.Spec.RedisSentinelConfig.RedisReplicationPassword,
		})
	}
	return envVar
}

func getRedisReplicationMasterPod(ctx context.Context, client kubernetes.Interface, cr *rsvb2.RedisSentinel, ctrlClient client.Client) RedisDetails {
	return findReplicationMasterPod(ctx, client, cr, ctrlClient, GetRedisNodesByRole, GetRedisReplicationRealMaster)
}

func findReplicationMasterPod(ctx context.Context, k8sClient kubernetes.Interface, cr *rsvb2.RedisSentinel, ctrlClient client.Client,
	nodesByRole func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, string) ([]string, error),
	masterWithReplicas func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string,
) RedisDetails {
	key := types.NamespacedName{Namespace: cr.Namespace, Name: cr.Spec.RedisSentinelConfig.RedisReplicationName}
	var replicationInstance rrvb2.RedisReplication
	if err := ctrlClient.Get(ctx, key, &replicationInstance); err != nil {
		log.FromContext(ctx).Error(err, "Failed to get RedisReplication", "redisReplication", key)
		return RedisDetails{}
	}

	masterPods, err := nodesByRole(ctx, k8sClient, &replicationInstance, "master")
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to get RedisReplication master pods", "redisReplication", key)
		return RedisDetails{}
	}
	if len(masterPods) == 0 {
		log.FromContext(ctx).Error(errors.New("no master pods found"), "")
		return RedisDetails{}
	}
	replicasNum := replicationInstance.Spec.GetReplicationCounts("replication")
	master := masterPods[0]
	if replicasNum != 1 {
		master = masterWithReplicas(ctx, k8sClient, &replicationInstance, masterPods)
		if master == "" {
			master = fallbackReplicationMaster(ctx, k8sClient, &replicationInstance, masterPods)
		}
	}
	return RedisDetails{PodName: master, Namespace: cr.Namespace}
}

func fallbackReplicationMaster(ctx context.Context, k8sClient kubernetes.Interface, rr *rrvb2.RedisReplication, masterPods []string) string {
	if master := rr.Status.MasterNode; master != "" && IsPodRunning(ctx, k8sClient, rr.Namespace, master) {
		log.FromContext(ctx).Info("No master with attached slaves found, falling back to RedisReplication Status.MasterNode", "statusMasterNode", master)
		return master
	}
	if master := GetRedisReplicationBestMaster(ctx, k8sClient, rr, masterPods); master != "" {
		log.FromContext(ctx).Info("No valid Status.MasterNode, falling back to best master based on Redis offset", "bestMaster", master)
		return master
	}
	log.FromContext(ctx).Info("No valid Status.MasterNode, falling back to first master pod", "masterPod", masterPods[0])
	return masterPods[0]
}

func getRedisReplicationMasterIP(ctx context.Context, client kubernetes.Interface, cr *rsvb2.RedisSentinel, ctrlClient client.Client) string {
	RedisDetails := getRedisReplicationMasterPod(ctx, client, cr, ctrlClient)
	if RedisDetails.PodName == "" || RedisDetails.Namespace == "" {
		return ""
	} else {
		return getRedisServerIP(ctx, client, RedisDetails)
	}
}
