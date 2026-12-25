package k8sutils

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/consts"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/podtemplate"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/envs"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/features"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/util"
	"github.com/banzaicloud/k8s-objectmatcher/patch"
	"github.com/pkg/errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type StatefulSet interface {
	IsStatefulSetReady(ctx context.Context, namespace, name string) bool
	GetStatefulSetReplicas(ctx context.Context, namespace, name string) int32
}

type StatefulSetService struct {
	kubeClient kubernetes.Interface
}

func NewStatefulSetService(kubeClient kubernetes.Interface) *StatefulSetService {
	return &StatefulSetService{
		kubeClient: kubeClient,
	}
}

// IsStatefulSetReady reports whether the desired replicas are ready and their rollout is complete.
// With OnDelete, CurrentRevision can stay behind even after every pod has been replaced.
func (s *StatefulSetService) IsStatefulSetReady(ctx context.Context, namespace, name string) bool {
	sts, err := s.kubeClient.AppsV1().StatefulSets(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to get statefulset")
		return false
	}

	replicas := ptr.Deref(sts.Spec.Replicas, 1)
	var partition int32
	if rolling := sts.Spec.UpdateStrategy.RollingUpdate; rolling != nil {
		partition = ptr.Deref(rolling.Partition, 0)
	}

	if expectedUpdateReplicas := replicas - partition; sts.Status.UpdatedReplicas < expectedUpdateReplicas {
		log.FromContext(ctx).V(1).Info("StatefulSet is not ready", "Status.UpdatedReplicas", sts.Status.UpdatedReplicas, "ExpectedUpdateReplicas", expectedUpdateReplicas)
		return false
	}
	if sts.Status.ObservedGeneration != sts.Generation {
		log.FromContext(ctx).V(1).Info("StatefulSet is not ready", "Status.ObservedGeneration", sts.Status.ObservedGeneration, "Generation", sts.Generation)
		return false
	}
	if sts.Status.ReadyReplicas != replicas {
		log.FromContext(ctx).V(1).Info("StatefulSet is not ready", "Status.ReadyReplicas", sts.Status.ReadyReplicas, "Replicas", replicas)
		return false
	}
	if sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		if sts.Status.Replicas != replicas {
			log.FromContext(ctx).V(1).Info("StatefulSet is not ready", "Status.Replicas", sts.Status.Replicas, "Replicas", replicas)
			return false
		}
	} else if partition == 0 && sts.Status.CurrentRevision != sts.Status.UpdateRevision {
		log.FromContext(ctx).V(1).Info("StatefulSet is not ready", "Status.CurrentRevision", sts.Status.CurrentRevision, "Status.UpdateRevision", sts.Status.UpdateRevision)
		return false
	}
	return true
}

func statefulSetReplicas(ctx context.Context, client kubernetes.Interface, namespace, name string) (int32, error) {
	sts, err := client.AppsV1().StatefulSets(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return ptr.Deref(sts.Spec.Replicas, 1), nil
}

// GetStatefulSetReplicas returns zero for a missing workload and -1 when its size could not be read.
func (s *StatefulSetService) GetStatefulSetReplicas(ctx context.Context, namespace, name string) int32 {
	count, err := statefulSetReplicas(ctx, s.kubeClient, namespace, name)
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to read StatefulSet replicas", "name", name)
		return -1
	}
	return count
}

const (
	redisExporterContainer = "redis-exporter"
)

// statefulSetParameters will define statefulsets input params
type statefulSetParameters struct {
	Replicas                             *int32
	ClusterMode                          bool
	ClusterVersion                       *string
	NodeConfVolume                       bool
	NodeSelector                         map[string]string
	TopologySpreadConstraints            []corev1.TopologySpreadConstraint
	PodSecurityContext                   *corev1.PodSecurityContext
	PriorityClassName                    string
	Affinity                             *corev1.Affinity
	Tolerations                          *[]corev1.Toleration
	EnableMetrics                        bool
	PersistentVolumeClaim                corev1.PersistentVolumeClaim
	NodeConfPersistentVolumeClaim        corev1.PersistentVolumeClaim
	ImagePullSecrets                     *[]corev1.LocalObjectReference
	ExternalConfig                       *string
	ServiceAccountName                   *string
	UpdateStrategy                       appsv1.StatefulSetUpdateStrategy
	PersistentVolumeClaimRetentionPolicy *appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy
	RecreateStatefulSet                  bool
	RecreateStatefulsetStrategy          *metav1.DeletionPropagation
	TerminationGracePeriodSeconds        *int64
	IgnoreAnnotations                    []string
	HostNetwork                          bool
	MinReadySeconds                      int32
	PodManagementPolicy                  *string
	// PodTemplateInputs is podtemplate.InputsKey of the owning custom resource.
	// It is used only when the DeferPodTemplateUpdates feature gate is enabled.
	PodTemplateInputs string
}

// containerParameters will define container input params
type containerParameters struct {
	Image                        string
	ImagePullPolicy              corev1.PullPolicy
	Resources                    *corev1.ResourceRequirements
	MaxMemoryPercentOfLimit      *int
	SecurityContext              *corev1.SecurityContext
	RedisExporterImage           string
	RedisExporterImagePullPolicy corev1.PullPolicy
	RedisExporterResources       *corev1.ResourceRequirements
	RedisExporterEnv             *[]corev1.EnvVar
	RedisExporterPort            *int
	RedisExporterSecurityContext *corev1.SecurityContext
	Role                         string
	EnabledPassword              *bool
	SecretName                   *string
	SecretKey                    *string
	PersistenceEnabled           *bool
	TLSConfig                    *commonapi.TLSConfig
	ACLConfig                    *commonapi.ACLConfig
	ReadinessProbe               *corev1.Probe
	LivenessProbe                *corev1.Probe
	AdditionalEnvVariable        *[]corev1.EnvVar
	AdditionalVolume             []corev1.Volume
	AdditionalMountPath          []corev1.VolumeMount
	EnvVars                      *[]corev1.EnvVar
	Port                         *int
	HostPort                     *int
	// Sentinel-driven preStop settings. These are only populated for the
	// "replication" role when an embedded Sentinel is enabled. When
	// SentinelService is empty the replication preStop hook is not installed.
	SentinelService    string
	SentinelMasterName string
	SentinelPort       int
	// SentinelPasswordSecret is the embedded Sentinel's own password
	// (spec.sentinel.redisSecret). The preStop hook authenticates its
	// SENTINEL FAILOVER call with it, not with the Redis password.
	SentinelPasswordSecret *commonapi.ExistingPasswordSecret
	// PreStopWaitSeconds is not Sentinel-specific: it is populated for the
	// "replication" role and for every RedisCluster leader and follower, and
	// bounds the demotion wait in whichever preStop hook is installed.
	PreStopWaitSeconds int
}

type initContainerParameters struct {
	Enabled               *bool
	Image                 string
	ImagePullPolicy       corev1.PullPolicy
	Resources             *corev1.ResourceRequirements
	Role                  string
	Command               []string
	Arguments             []string
	PersistenceEnabled    *bool
	AdditionalEnvVariable *[]corev1.EnvVar
	AdditionalVolume      []corev1.Volume
	AdditionalMountPath   []corev1.VolumeMount
	SecurityContext       *corev1.SecurityContext
}

// CreateOrUpdateStateFul creates or updates the Redis StatefulSet. Missing required configuration
// can delay pod startup but must not trigger replacement of existing pods.
func CreateOrUpdateStateFul(ctx context.Context, cl kubernetes.Interface, namespace string, stsMeta metav1.ObjectMeta, params statefulSetParameters, ownerDef metav1.OwnerReference, initcontainerParams initContainerParameters, containerParams containerParameters, sidecars *[]commonapi.Sidecar) error {
	stored, err := GetStatefulSet(ctx, cl, namespace, stsMeta.Name)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	desired := generateStatefulSetsDef(stsMeta, params, ownerDef, initcontainerParams, containerParams, getSidecars(sidecars))
	sourceErr := stampConfigSources(ctx, cl, namespace, desired.Spec.Template.Annotations, params, containerParams)
	deferTemplate := features.Enabled(features.DeferPodTemplateUpdates) && params.PodTemplateInputs != ""
	// The ConfigMap and Secret versions stamped on the template are inputs
	// that are not part of the resource.
	inputsKey := podtemplate.WithSources(params.PodTemplateInputs, &desired.Spec.Template)
	if stored != nil {
		if sourceErr != nil {
			return client.IgnoreNotFound(sourceErr)
		}
		if deferTemplate {
			deferPodTemplateUpdate(ctx, stored, desired, inputsKey)
		}
		return patchStatefulSet(ctx, stored, desired, namespace, params.RecreateStatefulSet, params.RecreateStatefulsetStrategy, cl)
	}
	if deferTemplate {
		podtemplate.SetCreated(desired, inputsKey)
	}
	if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(desired); err != nil {
		return err
	}
	if err := createStatefulSet(ctx, cl, namespace, desired); err != nil {
		return err
	}
	return client.IgnoreNotFound(sourceErr)
}

// deferPodTemplateUpdate keeps the pod template of the stored StatefulSet when
// the owning custom resource did not change since that template was written,
// so that a new operator version does not re-create the pods by itself. See
// podtemplate.Reconcile.
func deferPodTemplateUpdate(ctx context.Context, stored, desired *appsv1.StatefulSet, inputsKey string) {
	res := podtemplate.Reconcile(desired, stored, lastAppliedPodTemplate(stored), inputsKey)
	if res.Pending && stored.Annotations[podtemplate.AnnotationPending] != "true" {
		log.FromContext(ctx).Info("Pod template update is pending: this operator version generates a different pod template. "+
			"The current template is kept until the resource changes or its "+podtemplate.AnnotationApply+" annotation is set to a new value",
			"statefulset", stored.Name)
	}
}

// envValues returns "name=value" for each of the named variables in envVars.
func envValues(envVars *[]corev1.EnvVar, names ...string) []string {
	if envVars == nil {
		return nil
	}
	var res []string
	for _, name := range names {
		for _, e := range *envVars {
			if e.Name == name {
				res = append(res, e.Name+"="+e.Value)
			}
		}
	}
	return res
}

// nodePortAnnounceValues returns "name=value" for each NodePort announce
// variable in envVars.
func nodePortAnnounceValues(envVars *[]corev1.EnvVar) []string {
	if envVars == nil {
		return nil
	}
	var res []string
	for _, e := range *envVars {
		if strings.HasPrefix(e.Name, "announce_port_") || strings.HasPrefix(e.Name, "announce_bus_port_") {
			res = append(res, e.Name+"="+e.Value)
		}
	}
	return res
}

// lastAppliedPodTemplate returns the pod template the operator last wrote to
// the StatefulSet, without API server defaults, from the last applied
// annotation, or nil if it is not available.
func lastAppliedPodTemplate(sts *appsv1.StatefulSet) *corev1.PodTemplateSpec {
	original, err := patch.DefaultAnnotator.GetOriginalConfiguration(sts)
	if err != nil || len(original) == 0 {
		return nil
	}
	var applied appsv1.StatefulSet
	if err := json.Unmarshal(original, &applied); err != nil {
		return nil
	}
	return &applied.Spec.Template
}

// patchStatefulSet patches the Redis StatefulSet by applying changes while maintaining atomicity.
func patchStatefulSet(ctx context.Context, storedStateful, newStateful *appsv1.StatefulSet, namespace string, recreateStatefulSet bool, deletePropagation *metav1.DeletionPropagation, cl kubernetes.Interface) error {
	// Sync system-managed fields to ensure atomic update.
	syncManagedFields(storedStateful, newStateful)

	vctModified, err := reconcileVolumeClaimTemplates(ctx, cl, storedStateful, newStateful, recreateStatefulSet)
	if err != nil {
		return err
	}

	preserveImmutableStatefulSetFields(ctx, storedStateful, newStateful, recreateStatefulSet)

	// Calculate the patch between the stored and new objects, ignoring immutable or unnecessary fields.
	patchResult, err := patch.DefaultPatchMaker.Calculate(storedStateful, newStateful,
		patch.IgnoreStatusFields(),
		patch.IgnoreVolumeClaimTemplateTypeMetaAndStatus(),
		patch.IgnoreField("kind"),
		patch.IgnoreField("apiVersion"),
	)
	if err != nil {
		log.FromContext(ctx).Error(err, "Unable to calculate patch for redis statefulset")
		return err
	}

	if patchResult.IsEmpty() && !vctModified {
		log.FromContext(ctx).V(1).Info("Reconciliation complete, no changes required.")
		return nil
	}

	log.FromContext(ctx).V(1).Info("Changes detected in statefulset, updating...", "patch", string(patchResult.Patch), "VCT modified", vctModified)

	// Set the last applied annotation for future patch comparisons and keep the stored annotations.
	if err := setLastAppliedAndMergeAnnotations(storedStateful, newStateful); err != nil {
		log.FromContext(ctx).Error(err, "Failed to set last applied annotation for redis statefulset")
		return err
	}

	return updateStatefulSet(ctx, cl, namespace, newStateful, recreateStatefulSet, deletePropagation)
}

func preserveImmutableStatefulSetFields(ctx context.Context, stored, desired *appsv1.StatefulSet, recreate bool) {
	if desired.Spec.RevisionHistoryLimit == nil && stored.Spec.RevisionHistoryLimit != nil {
		desired.Spec.RevisionHistoryLimit = ptr.To(*stored.Spec.RevisionHistoryLimit)
	}
	if recreate {
		return
	}
	logger := log.FromContext(ctx).V(1)
	if stored.Spec.Selector != nil && !equality.Semantic.DeepEqual(desired.Spec.Selector, stored.Spec.Selector) {
		logger.Info("Preserving the immutable StatefulSet selector")
		desired.Spec.Selector = stored.Spec.Selector.DeepCopy()
	}
	if stored.Spec.ServiceName != "" && desired.Spec.ServiceName != stored.Spec.ServiceName {
		logger.Info("Preserving the immutable StatefulSet service name")
		desired.Spec.ServiceName = stored.Spec.ServiceName
	}
	if desired.Spec.PodManagementPolicy != stored.Spec.PodManagementPolicy {
		if desired.Spec.PodManagementPolicy != "" {
			logger.Info("PodManagementPolicy change is being ignored because the field is immutable. Consider enabling recreating the statefulset option.")
		}
		desired.Spec.PodManagementPolicy = stored.Spec.PodManagementPolicy
	}
}

func reconcileVolumeClaimTemplates(ctx context.Context, cl kubernetes.Interface, stored, desired *appsv1.StatefulSet, recreate bool) (bool, error) {
	if !hasVolumeClaimTemplates(desired, stored) {
		return false, nil
	}
	before := stored.Annotations["storageCapacity"]
	if err := HandlePVCResizing(ctx, stored, desired, cl); err != nil {
		return false, err
	}
	capacity := stored.Annotations["storageCapacity"]
	changed := capacity != before
	if !recreate {
		if desired.Annotations == nil {
			desired.Annotations = make(map[string]string)
		}
		desired.Annotations["storageCapacity"] = capacity
		desired.Spec.VolumeClaimTemplates = stored.Spec.VolumeClaimTemplates
		if changed {
			log.FromContext(ctx).V(1).Info("VolumeClaimTemplate change is being ignored because the field is immutable. Consider enabling recreating the statefulset option.")
		}
		return changed, nil
	}
	for i, claim := range desired.Spec.VolumeClaimTemplates {
		for _, storedClaim := range stored.Spec.VolumeClaimTemplates {
			if claim.Name == storedClaim.Name && equality.Semantic.DeepEqual(claim.Spec, storedClaim.Spec) {
				desired.Spec.VolumeClaimTemplates[i] = *storedClaim.DeepCopy()
				break
			}
		}
	}
	return changed, nil
}

// syncManagedFields syncs system-managed fields from the stored object to the new object.
func syncManagedFields(stored, new *appsv1.StatefulSet) {
	new.ResourceVersion = stored.ResourceVersion
	new.CreationTimestamp = stored.CreationTimestamp
	new.ManagedFields = stored.ManagedFields
}

// storageHasVolumeClaimTemplate checks if the Storage has a meaningful VolumeClaimTemplate defined
// (i.e., not just the zero value). This distinguishes between storage configured with only
// volumeMount (e.g. emptyDir) vs. storage that actually requests a PersistentVolumeClaim.
func storageHasVolumeClaimTemplate(storage *commonapi.Storage) bool {
	if storage == nil {
		return false
	}
	vct := storage.VolumeClaimTemplate
	return len(vct.Spec.AccessModes) > 0 || vct.Spec.Resources.Requests != nil || vct.Spec.StorageClassName != nil || vct.Spec.VolumeName != ""
}

// hasVolumeClaimTemplates checks if the StatefulSet has VolumeClaimTemplates and if their counts match.
func hasVolumeClaimTemplates(new, stored *appsv1.StatefulSet) bool {
	return len(new.Spec.VolumeClaimTemplates) >= 1 && len(new.Spec.VolumeClaimTemplates) == len(stored.Spec.VolumeClaimTemplates)
}

// generateStatefulSetsDef generates the statefulsets definition of Redis
func generateStatefulSetsDef(stsMeta metav1.ObjectMeta, params statefulSetParameters, ownerDef metav1.OwnerReference, initcontainerParams initContainerParameters, containerParams containerParameters, sidecars []commonapi.Sidecar) *appsv1.StatefulSet {
	// Generate stable selector labels (only core labels that won't change)
	selectorLabels := extractStatefulSetSelectorLabels(stsMeta.GetLabels())

	statefulset := &appsv1.StatefulSet{
		TypeMeta:   generateMetaInformation("StatefulSet", "apps/v1"),
		ObjectMeta: stsMeta,
		Spec: appsv1.StatefulSetSpec{
			Selector:                             LabelSelectors(selectorLabels),
			ServiceName:                          fmt.Sprintf("%s-headless", stsMeta.Name),
			Replicas:                             params.Replicas,
			PodManagementPolicy:                  appsv1.PodManagementPolicyType(ptr.Deref(params.PodManagementPolicy, "")),
			VolumeClaimTemplates:                 statefulSetClaimTemplates(stsMeta, params, containerParams.PersistenceEnabled),
			UpdateStrategy:                       params.UpdateStrategy,
			PersistentVolumeClaimRetentionPolicy: params.PersistentVolumeClaimRetentionPolicy,
			MinReadySeconds:                      params.MinReadySeconds,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      stsMeta.GetLabels(),
					Annotations: generateStatefulSetsAnots(stsMeta, params.IgnoreAnnotations),
				},
				Spec: corev1.PodSpec{
					Containers: generateContainerDef(
						stsMeta.GetName(),
						containerParams,
						params.ClusterMode,
						params.NodeConfVolume,
						params.EnableMetrics,
						params.ExternalConfig,
						params.ClusterVersion,
						containerParams.AdditionalMountPath,
						sidecars,
					),
					InitContainers: generateInitContainerDef(
						containerParams.Role, stsMeta.Name, initcontainerParams, params.ExternalConfig,
						initcontainerParams.AdditionalMountPath, containerParams, params.ClusterVersion,
					),
					Tolerations:                   ptr.Deref(params.Tolerations, nil),
					ImagePullSecrets:              ptr.Deref(params.ImagePullSecrets, nil),
					ServiceAccountName:            ptr.Deref(params.ServiceAccountName, ""),
					NodeSelector:                  params.NodeSelector,
					TopologySpreadConstraints:     params.TopologySpreadConstraints,
					SecurityContext:               params.PodSecurityContext,
					PriorityClassName:             params.PriorityClassName,
					Affinity:                      params.Affinity,
					TerminationGracePeriodSeconds: params.TerminationGracePeriodSeconds,
					HostNetwork:                   params.HostNetwork,
					Volumes:                       statefulSetVolumes(params.ExternalConfig, containerParams),
				},
			},
		},
	}

	AddOwnerRefToObject(statefulset, ownerDef)
	return statefulset
}

func statefulSetClaimTemplates(stsMeta metav1.ObjectMeta, params statefulSetParameters, persistence *bool) []corev1.PersistentVolumeClaim {
	var templates []corev1.PersistentVolumeClaim
	if persistence != nil && params.ClusterMode && params.NodeConfVolume {
		templates = append(templates, createPVCTemplate("node-conf", stsMeta, params.NodeConfPersistentVolumeClaim, params.IgnoreAnnotations))
	}
	if ptr.Deref(persistence, false) {
		pvcTplName := util.CoalesceEnv1(common.EnvOperatorSTSPVCTemplateName, stsMeta.GetName())
		templates = append(templates, createPVCTemplate(pvcTplName, stsMeta, params.PersistentVolumeClaim, params.IgnoreAnnotations))
	}
	return templates
}

func statefulSetVolumes(externalConfig *string, params containerParameters) []corev1.Volume {
	volumes := []corev1.Volume{generateConfigVolume(common.VolumeNameConfig)}
	if externalConfig != nil {
		volumes = append(volumes, getExternalConfig(*externalConfig)...)
	}
	volumes = append(volumes, params.AdditionalVolume...)

	if params.TLSConfig != nil {
		volumes = append(volumes, corev1.Volume{
			Name: "tls-certs", VolumeSource: corev1.VolumeSource{Secret: &params.TLSConfig.Secret},
		})
	}
	acl := params.ACLConfig
	if acl == nil {
		return volumes
	}
	if acl.Secret != nil {
		volumes = append(volumes, corev1.Volume{
			Name: "acl-secret", VolumeSource: corev1.VolumeSource{Secret: acl.Secret},
		})
	} else if acl.PersistentVolumeClaim != nil {
		volumes = append(volumes, corev1.Volume{
			Name: "acl-pvc",
			VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: *acl.PersistentVolumeClaim,
			}},
		})
	}
	return volumes
}

func generateConfigVolume(volumeName string) corev1.Volume {
	return corev1.Volume{
		Name: volumeName,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}
}

func generateConfigVolumeMount(volumeName string) corev1.VolumeMount {
	return corev1.VolumeMount{
		Name:      volumeName,
		MountPath: "/etc/redis",
	}
}

// getExternalConfig will return the redis external configuration
func getExternalConfig(configMapName string) []corev1.Volume {
	return []corev1.Volume{
		{
			Name: "external-config",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: configMapName,
					},
				},
			},
		},
	}
}

func stampConfigSources(ctx context.Context, cl kubernetes.Interface, namespace string, annotations map[string]string, params statefulSetParameters, container containerParameters) error {
	if name := ptr.Deref(params.ExternalConfig, ""); name != "" {
		cm, err := cl.CoreV1().ConfigMaps(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		annotations[common.AnnotationKeyExternalConfigChecksum] = computeConfigMapChecksum(cm)
	}
	var password *commonapi.ExistingPasswordSecret
	if ptr.Deref(container.EnabledPassword, false) {
		password = &commonapi.ExistingPasswordSecret{Name: container.SecretName}
	}
	refs := common.ReferencedSecrets(container.TLSConfig, container.ACLConfig, password, container.SentinelPasswordSecret)
	return refs.StampVersions(ctx, cl.CoreV1().Secrets(namespace), annotations)
}

func computeConfigMapChecksum(cm *corev1.ConfigMap) string {
	if cm == nil {
		return ""
	}
	payload, err := json.Marshal(struct {
		Data       map[string]string `json:"data,omitempty"`
		BinaryData map[string][]byte `json:"binaryData,omitempty"`
	}{
		Data:       cm.Data,
		BinaryData: cm.BinaryData,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// createPVCTemplate will create the persistent volume claim template
func createPVCTemplate(volumeName string, stsMeta metav1.ObjectMeta, storageSpec corev1.PersistentVolumeClaim, ignoreAnnotations []string) corev1.PersistentVolumeClaim {
	pvcTemplate := storageSpec
	pvcTemplate.CreationTimestamp = metav1.Time{}
	pvcTemplate.Name = volumeName
	pvcTemplate.Labels = stsMeta.GetLabels()
	excluded := append(slices.Clone(ignoreAnnotations), common.AnnotationKeyRecreateStatefulset, common.AnnotationKeyRecreateStatefulsetStrategy)
	pvcTemplate.Annotations = generateStatefulSetsAnots(stsMeta, excluded)
	if storageSpec.Spec.AccessModes == nil {
		pvcTemplate.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
	} else {
		pvcTemplate.Spec.AccessModes = storageSpec.Spec.AccessModes
	}
	pvcVolumeMode := corev1.PersistentVolumeFilesystem
	if storageSpec.Spec.VolumeMode != nil {
		pvcVolumeMode = *storageSpec.Spec.VolumeMode
	}
	pvcTemplate.Spec.VolumeMode = &pvcVolumeMode
	pvcTemplate.Spec.Resources = storageSpec.Spec.Resources
	pvcTemplate.Spec.Selector = storageSpec.Spec.Selector
	return pvcTemplate
}

// generateContainerDef generates container definition for Redis
func generateContainerDef(name string, containerParams containerParameters, clusterMode, nodeConfVolume, enableMetrics bool, externalConfig, clusterVersion *string, mountpath []corev1.VolumeMount, sidecars []commonapi.Sidecar) []corev1.Container {
	sentinelCntr := containerParams.Role == "sentinel"
	enableTLS := containerParams.TLSConfig != nil
	redis := corev1.Container{
		Name:            name,
		Image:           containerParams.Image,
		ImagePullPolicy: containerParams.ImagePullPolicy,
		SecurityContext: containerParams.SecurityContext,
		Env:             getEnvironmentVariables(containerParams, clusterVersion, ptr.Deref(containerParams.EnvVars, nil)),
		ReadinessProbe:  GetProbeInfo(containerParams.ReadinessProbe, sentinelCntr, enableTLS),
		LivenessProbe:   GetProbeInfo(containerParams.LivenessProbe, sentinelCntr, enableTLS),
		VolumeMounts:    getVolumeMount(name, containerParams.PersistenceEnabled, clusterMode, nodeConfVolume, externalConfig, mountpath, containerParams.TLSConfig, containerParams.ACLConfig),
	}

	if features.Enabled(features.GenerateConfigInInitContainer) {
		cfg := initConfigFor(containerParams.Role)
		redis.Command, redis.Args = cfg.Command, cfg.Args
	}

	setPreStopHook(&redis, containerParams)

	if containerParams.HostPort != nil {
		redis.Ports = []corev1.ContainerPort{
			{
				HostPort:      int32(*containerParams.HostPort),
				ContainerPort: int32(*containerParams.Port),
			},
		}
	}

	redis.Resources = ptr.Deref(containerParams.Resources, corev1.ResourceRequirements{})
	redis.Env = append(redis.Env, ptr.Deref(containerParams.AdditionalEnvVariable, nil)...)

	containers := []corev1.Container{redis}
	if enableMetrics {
		containers = append(containers, enableRedisMonitoring(containerParams))
	}
	for _, sidecar := range sidecars {
		containers = append(containers, sidecarContainer(sidecar))
	}
	return containers
}

func setPreStopHook(container *corev1.Container, containerParams containerParameters) {
	preStopCfg := PreStopConfig{
		Role:               containerParams.Role,
		EnableTLS:          containerParams.TLSConfig != nil,
		SentinelService:    containerParams.SentinelService,
		SentinelMasterName: containerParams.SentinelMasterName,
		SentinelPort:       containerParams.SentinelPort,
		WaitSeconds:        containerParams.PreStopWaitSeconds,
	}
	preStopCmd := GeneratePreStopCommand(preStopCfg)
	if preStopCmd == "" {
		return
	}
	if secret := containerParams.SentinelPasswordSecret; preStopCfg.Role == "replication" && secret != nil && secret.Name != nil && secret.Key != nil {
		container.Env = append(container.Env, secretEnvVar(sentinelCLIAuthEnv, *secret.Name, *secret.Key))
	}
	container.Lifecycle = &corev1.Lifecycle{
		PreStop: &corev1.LifecycleHandler{
			Exec: &corev1.ExecAction{Command: []string{"sh", "-c", preStopCmd}},
		},
	}
}

func sidecarContainer(sidecar commonapi.Sidecar) corev1.Container {
	return corev1.Container{
		Name:            sidecar.Name,
		Image:           sidecar.Image,
		ImagePullPolicy: sidecar.ImagePullPolicy,
		SecurityContext: sidecar.SecurityContext,
		Command:         sidecar.Command,
		Ports:           append([]corev1.ContainerPort(nil), ptr.Deref(sidecar.Ports, nil)...),
		VolumeMounts:    ptr.Deref(sidecar.Volumes, nil),
		Resources:       ptr.Deref(sidecar.Resources, corev1.ResourceRequirements{}),
		Env:             ptr.Deref(sidecar.EnvVars, nil),
	}
}

// redisCLIAuthSanitizer strips CR/LF from REDISCLI_AUTH before redis-cli reads
// it. Password secrets frequently carry a trailing newline (echo | base64,
// kubectl create secret --from-file), and every other consumer of the password
// sees it trimmed: getRedisPassword applies strings.TrimSpace and requirepass
// is read from a line-based config file. REDISCLI_AUTH is sourced raw from the
// secretKeyRef, so without this the server holds the trimmed password while
// redis-cli sends the untrimmed one and every AUTH fails with WRONGPASS.
// The -n guard keeps the variable unset on password-less deployments, where
// exporting an empty value would make redis-cli send AUTH with an empty password.
const redisCLIAuthSanitizer = `if [ -n "${REDISCLI_AUTH:-}" ]; then REDISCLI_AUTH="$(printf %s "$REDISCLI_AUTH" | tr -d '\r\n')"; export REDISCLI_AUTH; fi`

// sentinelCLIAuthEnv carries spec.sentinel.redisSecret into the Redis pods of
// a RedisReplication with an embedded Sentinel. The Sentinel's requirepass is
// that password, not the Redis one in REDISCLI_AUTH, so the preStop hook must
// switch to it for SENTINEL FAILOVER.
const sentinelCLIAuthEnv = "SENTINEL_REDISCLI_AUTH"

// sentinelCLIFunc defines sentinel_cli, which runs redis-cli against the
// Sentinel with the Sentinel password instead of the Redis one. It runs in a
// subshell so the Redis password stays in REDISCLI_AUTH for the local calls.
// Without a Sentinel password REDISCLI_AUTH is unset rather than emptied: an
// empty value still makes redis-cli send AUTH, which a password-less Sentinel
// rejects. The password is trimmed of CR/LF like REDISCLI_AUTH (see
// redisCLIAuthSanitizer). When SENTINEL_CALL_TIMEOUT is set, the invocation is
// bounded with timeout(1).
const sentinelCLIFunc = `sentinel_cli() (
    unset REDISCLI_AUTH
    if [ -n "${` + sentinelCLIAuthEnv + `:-}" ]; then
        REDISCLI_AUTH="$(printf %s "$` + sentinelCLIAuthEnv + `" | tr -d '\r\n')"
        export REDISCLI_AUTH
    fi
    if [ -n "${SENTINEL_CALL_TIMEOUT:-}" ]; then
        exec timeout "$SENTINEL_CALL_TIMEOUT" redis-cli "$@"
    fi
    exec redis-cli "$@"
)`

// sentinelCallTimeoutSeconds bounds each Sentinel discovery and probe call of
// the replication preStop hook. redis-cli has no connect timeout of its own
// before Redis 7.4, so a SYN to an address that no longer answers would
// otherwise block until the kubelet kills the hook.
const sentinelCallTimeoutSeconds = 2

// PreStopConfig holds the inputs needed to render a container preStop hook.
type PreStopConfig struct {
	Role      string
	EnableTLS bool
	// SentinelService, SentinelMasterName and SentinelPort describe the
	// Sentinel that manages failover for the "replication" role. They must be
	// sourced from the actual (embedded) Sentinel config rather than derived in
	// shell. When SentinelService is empty the replication hook is disabled, so
	// non-Sentinel replication deployments never get a hook that would block on
	// a non-existent service.
	SentinelService    string
	SentinelMasterName string
	SentinelPort       int
	// WaitSeconds bounds how long a hook waits for the local node to be demoted
	// to a slave -- both the cluster and the replication hook honour it. It is
	// kept below terminationGracePeriodSeconds so the hook returns before the
	// kubelet sends SIGKILL.
	WaitSeconds int
}

// GeneratePreStopCommand generates the preStop script based on the Redis role.
// "cluster" triggers a CLUSTER FAILOVER to the best slave; "replication"
// triggers a Sentinel failover, but only when a Sentinel service is configured.
// All other roles (and Sentinel-less replication) return an empty string.
//
// Authentication is taken from the REDISCLI_AUTH environment variable that the
// operator sets on the pod, so the password is never passed on the command line.
func GeneratePreStopCommand(cfg PreStopConfig) string {
	tlsArgs := GenerateTLSArgs(cfg.EnableTLS)

	switch cfg.Role {
	case "cluster":
		return generateClusterPreStop(tlsArgs, cfg)
	case "replication":
		// Without a Sentinel managing failover there is nothing to fail over
		// to; installing the hook would make every master termination block on
		// a redis-cli call to a service that does not exist.
		if cfg.SentinelService == "" {
			return ""
		}
		return generateReplicationPreStop(tlsArgs, cfg)
	default:
		return ""
	}
}

// preStopWaitSeconds bounds the demotion wait so the preStop hook returns with
// headroom before terminationGracePeriodSeconds elapses, leaving the kubelet
// time to deliver SIGTERM and let Redis shut down cleanly instead of being
// SIGKILLed mid-failover.
func preStopWaitSeconds(gracePeriodSeconds *int64) int {
	const (
		defaultGracePeriodSeconds = 30
		headroomSeconds           = 10
	)
	grace := int64(defaultGracePeriodSeconds)
	if gracePeriodSeconds != nil && *gracePeriodSeconds > 0 {
		grace = *gracePeriodSeconds
	}
	return int(max(grace-headroomSeconds, 1))
}

// GenerateTLSArgs constructs TLS arguments for redis-cli. Authentication is
// supplied via the REDISCLI_AUTH environment variable, never on the command line.
func GenerateTLSArgs(enableTLS bool) string {
	tlsArgs := ""

	if enableTLS {
		tlsArgs = " --tls --cert \"${REDIS_TLS_CERT}\" --key \"${REDIS_TLS_CERT_KEY}\"${REDIS_TLS_CA_CERT:+ --cacert \"${REDIS_TLS_CA_CERT}\"}"
	}
	return tlsArgs
}

// demotionWaitLoop renders the shell loop that blocks until the local node
// reports role:slave, i.e. until a failover triggered above has actually
// completed. Both the cluster and the Sentinel hook need it, so it lives in one
// place: every hardening change here applies to both.
//
// The loop is bounded by a wall-clock deadline rather than an iteration count.
// An iteration costs one redis-cli round trip plus a sleep, so counting
// iterations bounds the wait from below, not above, and a slow local Redis
// could push the hook past terminationGracePeriodSeconds. Re-checking a
// deadline bounds it from above, which is what the hook actually promises.
//
// The individual redis-cli calls deliberately carry no per-call timeout. Do not
// add `redis-cli -t`: that option only exists from Redis 7.4 onwards, and this
// hook is rendered identically for every Redis version the operator supports --
// including the default 7.0.x images. On anything older, redis-cli rejects it
// with "Unrecognized option" and exits 1, so NEW_ROLE would be empty on every
// iteration and the loop would burn the whole budget even when the demotion
// succeeded immediately: worse than the bug this hook exists to fix.
//
// The cost is that a local Redis wedged on a fork or an fsync stall can still
// overrun the deadline by one round trip. That matches the pre-existing
// behaviour, and the deadline keeps the common case honest.
//
// indent is the leading whitespace of the block the loop is spliced into, so
// the rendered script stays readable in `kubectl get sts -o yaml`.
func demotionWaitLoop(tlsArgs string, waitSeconds int, indent string) string {
	block := fmt.Sprintf("DEADLINE=$(( $(date +%%s) + %d ))\n%s", waitSeconds, demotionWaitBody(tlsArgs))
	return indentShellBlock(block, indent)
}

func demotionWaitUntilDeadline(tlsArgs, indent string) string {
	return indentShellBlock(demotionWaitBody(tlsArgs), indent)
}

func demotionWaitBody(tlsArgs string) string {
	return fmt.Sprintf(`while [ "$(date +%%s)" -lt "$DEADLINE" ]; do
    NEW_ROLE=$(redis-cli -h $(hostname) -p ${REDIS_PORT} %s info replication | awk -F: '/role:slave/ {print "slave"}')
    if [ "$NEW_ROLE" = "slave" ]; then
        break
    fi
    sleep 1
done`, tlsArgs)
}

func indentShellBlock(block, indent string) string {
	lines := strings.Split(block, "\n")
	for i, line := range lines {
		if line != "" {
			lines[i] = indent + line
		}
	}
	// The caller supplies the indentation of the first line.
	return strings.TrimPrefix(strings.Join(lines, "\n"), indent)
}

// generateClusterPreStop generates the preStop script for Redis cluster mode.
// It identifies the master node and triggers a failover to the best available
// slave before shutdown.
//
// CLUSTER FAILOVER only starts the handoff and returns before it completes, so
// the hook then polls the local node until it has been demoted to a slave. This
// keeps the kubelet from SIGKILLing the old master mid-failover, which would
// abort the coordinated handoff and fall back to slower failure detection. The
// wait is bounded by cfg.WaitSeconds so the hook still returns before the grace
// period expires.
//
// The wait is entered only when the replica accepts the failover. Redis
// declines a manual failover in routine situations -- a replica whose link to
// the master is down, a leader whose slots were already resharded away, or an
// election the replica cannot win -- and in all of them the local node is never
// demoted. Waiting anyway would burn the whole budget on every such
// termination and leave only the headroom for the SIGTERM shutdown, which is
// where a master with save points writes its final RDB.
func generateClusterPreStop(tlsArgs string, cfg PreStopConfig) string {
	waitSeconds := max(cfg.WaitSeconds, 1)
	return fmt.Sprintf(`#!/bin/sh
%s
ROLE=$(redis-cli -h $(hostname) -p ${REDIS_PORT} %s info replication | awk -F: '/role:master/ {print "master"}')

if [ "$ROLE" = "master" ]; then
    BEST_SLAVE=$(redis-cli -h $(hostname) -p ${REDIS_PORT} %s info replication | awk -F: '
        BEGIN { maxOffset = -1; bestSlave = "" }
        /slave[0-9]+:ip/ {
            split($2, a, ",");
            split(a[1], ip_arr, "=");
            split(a[4], offset_arr, "=");
            ip = ip_arr[2];
            offset = offset_arr[2] + 0;
            if (offset > maxOffset) {
                maxOffset = offset;
                bestSlave = ip;
            }
        }
        END { print bestSlave }
    ')

    if [ -n "$BEST_SLAVE" ]; then
        FAILOVER_RESULT=$(redis-cli -h "$BEST_SLAVE" -p ${REDIS_PORT} %s cluster failover 2>&1)
        case "$FAILOVER_RESULT" in
            OK*) ;;
            *)
                # Exit 0: a declined failover is routine, and a non-zero preStop
                # hook only buys a FailedPreStopHook event on every such pod.
                echo "preStop: cluster failover declined: $FAILOVER_RESULT" >&2
                exit 0
                ;;
        esac

        %s
    fi
fi`, redisCLIAuthSanitizer, tlsArgs, tlsArgs, tlsArgs, demotionWaitLoop(tlsArgs, waitSeconds, "        "))
}

// generateReplicationPreStop generates the preStop script for Redis replication mode.
// It checks if this pod is the master, and if so, asks Sentinel to fail over to a
// replica before allowing the pod to terminate, preventing unnecessary downtime.
//
// The Sentinel service, master group name and port are injected from the actual
// (embedded) Sentinel configuration rather than derived in shell, so they stay
// correct regardless of the resource name or topology. The demotion wait is
// bounded by cfg.WaitSeconds so the hook returns before the grace period expires.
//
// As in the cluster hook, the wait is entered only when Sentinel accepts the
// failover: SENTINEL FAILOVER replies -NOGOODSLAVE when no replica is eligible
// and -INPROGRESS when one is already running, and in neither case does waiting
// for this node's demotion achieve anything.
//
// With TLS the embedded Sentinel only listens on TLS and requires a client
// certificate, so the SENTINEL FAILOVER call carries the same TLS arguments as
// the local calls; without them it fails and the hook never fails over.
//
// The SENTINEL FAILOVER call authenticates with the Sentinel's own password
// (spec.sentinel.redisSecret) through sentinel_cli, not with the Redis
// password: with distinct passwords Sentinel answers WRONGPASS and the hook
// exits without failing over.
//
// When timeout(1) supports `timeout <secs> cmd` (coreutils and busybox >= 1.30),
// the hook discovers Sentinel IPs from SentinelService at runtime via getent
// ahosts, probes them one by one with a read-only SENTINEL GET-MASTER-ADDR-BY-NAME
// call, and sends SENTINEL FAILOVER once to the first Sentinel that answers.
// Probing read-only avoids triggering competing forced failovers if a write
// reply is lost or delayed, and discovering at runtime keeps spec.sentinel.size
// out of the Redis pod template. Discovery, probing, the failover call, and the
// demotion wait all share a single DEADLINE computed from cfg.WaitSeconds.
// Without a compatible timeout(1), the hook falls back to calling
// SentinelService directly without per-call timeouts.
func generateReplicationPreStop(tlsArgs string, cfg PreStopConfig) string {
	sentinelPort := cfg.SentinelPort
	if sentinelPort == 0 {
		sentinelPort = 26379
	}
	waitSeconds := max(cfg.WaitSeconds, 1)
	return fmt.Sprintf(`#!/bin/sh
%s
%s
ROLE=$(redis-cli -h $(hostname) -p ${REDIS_PORT} %s info replication | awk -F: '/role:master/ {print "master"}')

if [ "$ROLE" = "master" ]; then
    DEADLINE=$(( $(date +%%s) + %d ))
    SENTINEL_SERVICE="%s"
    %s
    %s
    %s
fi`,
		redisCLIAuthSanitizer,
		sentinelCLIFunc,
		tlsArgs,
		waitSeconds,
		cfg.SentinelService,
		sentinelProbeBlock(sentinelPort, tlsArgs, cfg.SentinelMasterName),
		sentinelFailoverBlock(sentinelPort, tlsArgs, cfg.SentinelMasterName),
		demotionWaitUntilDeadline(tlsArgs, "    "),
	)
}

func sentinelProbeBlock(sentinelPort int, tlsArgs, masterName string) string {
	block := fmt.Sprintf(`HAS_TIMEOUT=0
if timeout 1 true >/dev/null 2>&1; then
    HAS_TIMEOUT=1
fi

SENTINEL_TARGET=""
LAST_PROBE_ERR=""
if [ "$HAS_TIMEOUT" = "1" ]; then
    SENTINEL_HOSTS=""
    REMAINING=$(( DEADLINE - $(date +%%s) ))
    if [ "$REMAINING" -gt 0 ] && command -v getent >/dev/null 2>&1; then
        CALL_TIMEOUT=%d
        if [ "$REMAINING" -lt "$CALL_TIMEOUT" ]; then
            CALL_TIMEOUT="$REMAINING"
        fi
        SENTINEL_HOSTS=$(timeout "$CALL_TIMEOUT" getent ahosts "$SENTINEL_SERVICE" 2>/dev/null | awk '!seen[$1]++ {print $1}')
    fi

    for SENTINEL_HOST in $SENTINEL_HOSTS "$SENTINEL_SERVICE"; do
        REMAINING=$(( DEADLINE - $(date +%%s) ))
        if [ "$REMAINING" -le 0 ]; then
            break
        fi
        CALL_TIMEOUT=%d
        if [ "$REMAINING" -lt "$CALL_TIMEOUT" ]; then
            CALL_TIMEOUT="$REMAINING"
        fi
        SENTINEL_CALL_TIMEOUT="$CALL_TIMEOUT"
        PROBE_OUT=$(sentinel_cli -h "$SENTINEL_HOST" -p %d%s SENTINEL GET-MASTER-ADDR-BY-NAME %s 2>&1)
        PROBE_OK=$(printf '%%s\n' "$PROBE_OUT" | awk 'NR==1 { h=$0 } NR==2 { p=$0 } END { if (NR == 2 && h != "" && h != "0.0.0.0" && p ~ /^[0-9]+$/) print "ok" }')
        if [ "$PROBE_OK" = "ok" ]; then
            SENTINEL_TARGET="$SENTINEL_HOST"
            break
        fi
        if [ -n "$PROBE_OUT" ]; then
            LAST_PROBE_ERR="$PROBE_OUT"
        fi
    done
else
    SENTINEL_TARGET="$SENTINEL_SERVICE"
fi

if [ -z "$SENTINEL_TARGET" ]; then
    echo "preStop: sentinel failover declined: ${LAST_PROBE_ERR:-no reachable sentinel}" >&2
    exit 0
fi`, sentinelCallTimeoutSeconds, sentinelCallTimeoutSeconds, sentinelPort, tlsArgs, masterName)
	return indentShellBlock(block, "    ")
}

func sentinelFailoverBlock(sentinelPort int, tlsArgs, masterName string) string {
	block := fmt.Sprintf(`FAILOVER_TIMEOUT=""
if [ "$HAS_TIMEOUT" = "1" ]; then
    REMAINING=$(( DEADLINE - $(date +%%s) ))
    if [ "$REMAINING" -le 0 ]; then
        echo "preStop: sentinel failover declined: deadline exceeded" >&2
        exit 0
    fi
    FAILOVER_TIMEOUT="$REMAINING"
fi
SENTINEL_CALL_TIMEOUT="$FAILOVER_TIMEOUT"
FAILOVER_RESULT=$(sentinel_cli -h "$SENTINEL_TARGET" -p %d%s SENTINEL FAILOVER %s 2>&1)
case "$FAILOVER_RESULT" in
    OK*) ;;
    *)
        # Exit 0: see generateClusterPreStop.
        echo "preStop: sentinel failover declined: $FAILOVER_RESULT" >&2
        exit 0
        ;;
esac`, sentinelPort, tlsArgs, masterName)
	return indentShellBlock(block, "    ")
}

func generateInitContainerDef(role, name string, initcontainerParams initContainerParameters, externalConfig *string, mountpath []corev1.VolumeMount, containerParams containerParameters, clusterVersion *string) []corev1.Container {
	containers := []corev1.Container{}

	if features.Enabled(features.GenerateConfigInInitContainer) {
		containers = append(containers, configInitContainer(role, name, initcontainerParams.SecurityContext, externalConfig, containerParams, clusterVersion))
	}

	if ptr.Deref(initcontainerParams.Enabled, false) {
		containers = append(containers, corev1.Container{
			Name:            "init" + name,
			Image:           initcontainerParams.Image,
			ImagePullPolicy: initcontainerParams.ImagePullPolicy,
			Command:         initcontainerParams.Command,
			Args:            initcontainerParams.Arguments,
			VolumeMounts:    getVolumeMount(name, initcontainerParams.PersistenceEnabled, false, false, nil, mountpath, nil, nil),
			SecurityContext: initcontainerParams.SecurityContext,
			Resources:       ptr.Deref(initcontainerParams.Resources, corev1.ResourceRequirements{}),
			Env:             ptr.Deref(initcontainerParams.AdditionalEnvVariable, []corev1.EnvVar{}),
		})
	}
	return containers
}

func configInitContainer(role, name string, securityContext *corev1.SecurityContext, externalConfig *string, containerParams containerParameters, clusterVersion *string) corev1.Container {
	envVars := append(
		ptr.Deref(containerParams.EnvVars, []corev1.EnvVar{}),
		ptr.Deref(containerParams.AdditionalEnvVariable, []corev1.EnvVar{})...,
	)

	container := initConfigFor(role).InitContainer
	mounts := container.VolumeMounts
	if externalConfig != nil {
		mounts = append(mounts, externalConfigMount)
	}
	if aclMount := generateACLVolumeMount(containerParams.ACLConfig, true); aclMount != nil {
		mounts = append(mounts, *aclMount)
	}
	if ptr.Deref(containerParams.PersistenceEnabled, false) {
		const aofDataRoot = "/aof-data"
		mounts = append(mounts, corev1.VolumeMount{
			Name:      util.CoalesceEnv1(common.EnvOperatorSTSPVCTemplateName, name),
			MountPath: path.Join(aofDataRoot, "data"),
			ReadOnly:  true,
		})
		envVars = append(envVars, corev1.EnvVar{Name: consts.ENV_KEY_AOF_DATA_ROOT, Value: aofDataRoot})
	}

	container.Resources = ptr.Deref(containerParams.Resources, corev1.ResourceRequirements{})
	container.SecurityContext = securityContext
	container.Env = getEnvironmentVariables(containerParams, clusterVersion, envVars)
	container.VolumeMounts = mounts
	return container
}

// InitConfig is what a pod needs to start its server from a configuration
// file that an init container renders, instead of through the image
// entrypoint.
type InitConfig struct {
	// InitContainer renders the file into Volume. The caller adds what its
	// pod needs beyond that: the environment the file is rendered from,
	// further mounts, resources and the security context.
	InitContainer corev1.Container
	// Volume is the emptyDir that holds the file, and VolumeMount mounts it
	// in the server container.
	Volume      corev1.Volume
	VolumeMount corev1.VolumeMount
	// Command and Args start the server from the file.
	Command []string
	Args    []string
}

// SentinelInitConfig returns the InitConfig of a Sentinel pod.
func SentinelInitConfig() InitConfig {
	return newInitConfig("redis-sentinel", "sentinel.conf", "--sentinel")
}

func redisInitConfig() InitConfig {
	return newInitConfig("redis-server", "redis.conf")
}

func initConfigFor(role string) InitConfig {
	if role == "sentinel" {
		return SentinelInitConfig()
	}
	return redisInitConfig()
}

func newInitConfig(server, file string, bootstrapFlags ...string) InitConfig {
	mount := generateConfigVolumeMount(common.VolumeNameConfig)
	return InitConfig{
		InitContainer: corev1.Container{
			Name:            "init-config",
			Image:           envs.GetInitContainerImage(),
			ImagePullPolicy: corev1.PullIfNotPresent,
			Command:         []string{"/operator", "agent"},
			Args:            append([]string{"bootstrap"}, bootstrapFlags...),
			VolumeMounts:    []corev1.VolumeMount{mount},
		},
		Volume:      generateConfigVolume(common.VolumeNameConfig),
		VolumeMount: mount,
		Command:     []string{server},
		Args:        []string{path.Join(mount.MountPath, file)},
	}
}

func GenerateTLSEnvironmentVariables(tlsconfig *commonapi.TLSConfig) []corev1.EnvVar {
	var envVars []corev1.EnvVar
	root := "/tls/"
	caCert, tlsCert, tlsCertKey := getTLSSecretKeys(tlsconfig)
	hasExplicitCA := tlsconfig != nil && tlsconfig.CaCertFile != ""

	envVars = append(envVars, corev1.EnvVar{
		Name:  "TLS_MODE",
		Value: "true",
	})
	if hasExplicitCA {
		envVars = append(envVars, corev1.EnvVar{
			Name:  "REDIS_TLS_CA_CERT",
			Value: path.Join(root, caCert),
		})
	}
	envVars = append(envVars, corev1.EnvVar{
		Name:  "REDIS_TLS_CERT",
		Value: path.Join(root, tlsCert),
	})
	envVars = append(envVars, corev1.EnvVar{
		Name:  "REDIS_TLS_CERT_KEY",
		Value: path.Join(root, tlsCertKey),
	})
	return envVars
}

// GenerateSentinelTLSEnvironmentVariables returns the TLS environment of a
// Sentinel container whose config is rendered by the sentinel image's
// entrypoint (entrypoint-sentinel.sh). That entrypoint reads the CA path from
// REDIS_TLS_CA_KEY, not REDIS_TLS_CA_CERT, and always writes it to
// tls-ca-cert-file, so the CA is set even without an explicit tlsConfig.CaCertFile:
// Sentinel cannot verify Redis or its peers over TLS without one. The same
// path is also exported as REDIS_TLS_CA_CERT, which the GetProbeInfo probes read.
func GenerateSentinelTLSEnvironmentVariables(tlsconfig *commonapi.TLSConfig) []corev1.EnvVar {
	root := "/tls/"
	caCert, tlsCert, tlsCertKey := getTLSSecretKeys(tlsconfig)
	return []corev1.EnvVar{
		{Name: "TLS_MODE", Value: "true"},
		{Name: "REDIS_TLS_CA_KEY", Value: path.Join(root, caCert)},
		{Name: "REDIS_TLS_CA_CERT", Value: path.Join(root, caCert)},
		{Name: "REDIS_TLS_CERT", Value: path.Join(root, tlsCert)},
		{Name: "REDIS_TLS_CERT_KEY", Value: path.Join(root, tlsCertKey)},
	}
}

// enableRedisMonitoring will add Redis Exporter as sidecar container
func enableRedisMonitoring(params containerParameters) corev1.Container {
	exporterDefinition := corev1.Container{
		Name:            redisExporterContainer,
		Image:           params.RedisExporterImage,
		ImagePullPolicy: params.RedisExporterImagePullPolicy,
		Env:             getExporterEnvironmentVariables(params),
		VolumeMounts:    getVolumeMount("", nil, false, false, nil, params.AdditionalMountPath, params.TLSConfig, params.ACLConfig), // We need/want the tls-certs but we DON'T need the PVC (if one is available)
		Ports: []corev1.ContainerPort{
			{
				Name:          common.RedisExporterPortName,
				ContainerPort: int32(*util.Coalesce(params.RedisExporterPort, ptr.To(common.RedisExporterPort))),
				Protocol:      corev1.ProtocolTCP,
			},
		},
		SecurityContext: params.RedisExporterSecurityContext,
	}
	if params.RedisExporterResources != nil {
		exporterDefinition.Resources = *params.RedisExporterResources
	}
	return exporterDefinition
}

func getExporterEnvironmentVariables(params containerParameters) []corev1.EnvVar {
	var envVars []corev1.EnvVar
	redisHost := "redis://localhost:"
	if params.TLSConfig != nil {
		caCert, tlsCert, tlsKey := getTLSSecretKeys(params.TLSConfig)
		envVars = append(envVars, corev1.EnvVar{
			Name:  "REDIS_EXPORTER_TLS_CLIENT_KEY_FILE",
			Value: path.Join("/tls/", tlsKey),
		})
		envVars = append(envVars, corev1.EnvVar{
			Name:  "REDIS_EXPORTER_TLS_CLIENT_CERT_FILE",
			Value: path.Join("/tls/", tlsCert),
		})
		if params.TLSConfig.CaCertFile != "" {
			envVars = append(envVars, corev1.EnvVar{
				Name:  "REDIS_EXPORTER_TLS_CA_CERT_FILE",
				Value: path.Join("/tls/", caCert),
			})
		}
		envVars = append(envVars, corev1.EnvVar{
			Name:  "REDIS_EXPORTER_SKIP_TLS_VERIFICATION",
			Value: "true",
		})
		redisHost = "rediss://localhost:"
	}
	if params.RedisExporterPort != nil {
		envVars = append(envVars, corev1.EnvVar{
			Name:  "REDIS_EXPORTER_WEB_LISTEN_ADDRESS",
			Value: fmt.Sprintf(":%d", *params.RedisExporterPort),
		})
	}
	if params.Port != nil {
		envVars = append(envVars, corev1.EnvVar{
			Name:  "REDIS_ADDR",
			Value: redisHost + strconv.Itoa(*params.Port),
		})
	}
	if ptr.Deref(params.EnabledPassword, false) {
		envVars = append(envVars, secretEnvVar("REDIS_PASSWORD", *params.SecretName, *params.SecretKey))
	}
	if params.RedisExporterEnv != nil {
		envVars = append(envVars, *params.RedisExporterEnv...)
	}

	sort.SliceStable(envVars, func(i, j int) bool {
		return envVars[i].Name < envVars[j].Name
	})
	return envVars
}

var externalConfigMount = corev1.VolumeMount{
	Name:      "external-config",
	MountPath: "/etc/redis/external.conf.d",
}

// getVolumeMount gives information about persistence mount
func getVolumeMount(name string, persistenceEnabled *bool, clusterMode bool, nodeConfVolume bool, externalConfig *string, mountpath []corev1.VolumeMount, tlsConfig *commonapi.TLSConfig, aclConfig *commonapi.ACLConfig) []corev1.VolumeMount {
	var VolumeMounts []corev1.VolumeMount

	if persistenceEnabled != nil && clusterMode && nodeConfVolume {
		VolumeMounts = append(VolumeMounts, corev1.VolumeMount{
			Name:      "node-conf",
			MountPath: "/node-conf",
		})
	}

	if persistenceEnabled != nil && *persistenceEnabled {
		VolumeMounts = append(VolumeMounts, corev1.VolumeMount{
			Name:      util.CoalesceEnv1(common.EnvOperatorSTSPVCTemplateName, name),
			MountPath: "/data",
		})
	}

	if tlsConfig != nil {
		VolumeMounts = append(VolumeMounts, corev1.VolumeMount{
			Name:      "tls-certs",
			ReadOnly:  true,
			MountPath: "/tls",
		})
	}

	if aclMount := generateACLVolumeMount(aclConfig, false); aclMount != nil {
		VolumeMounts = append(VolumeMounts, *aclMount)
	}

	if externalConfig != nil {
		VolumeMounts = append(VolumeMounts, externalConfigMount)
	}

	if features.Enabled(features.GenerateConfigInInitContainer) {
		VolumeMounts = append(VolumeMounts, generateConfigVolumeMount(common.VolumeNameConfig))
	}

	VolumeMounts = append(VolumeMounts, mountpath...)

	return VolumeMounts
}

func generateACLVolumeMount(aclConfig *commonapi.ACLConfig, readOnly bool) *corev1.VolumeMount {
	switch {
	case aclConfig == nil:
		return nil
	case aclConfig.Secret != nil:
		return &corev1.VolumeMount{
			Name:      "acl-secret",
			MountPath: "/etc/redis/user.acl",
			SubPath:   "user.acl",
			ReadOnly:  readOnly,
		}
	case aclConfig.PersistentVolumeClaim != nil:
		return &corev1.VolumeMount{
			Name:      "acl-pvc",
			MountPath: "/data/redis",
			ReadOnly:  readOnly,
		}
	default:
		return nil
	}
}

// GetProbeInfo generate probe for Redis StatefulSet
// The `ping` command will exit successfully even if the node is loading,
// so we need to verify that the Redis `ping` command returns "PONG".
// The rendered command reads REDIS_PORT or SENTINEL_PORT, REDISCLI_AUTH and,
// with TLS, REDIS_TLS_CERT, REDIS_TLS_CERT_KEY and REDIS_TLS_CA_CERT from the
// container environment.
func GetProbeInfo(probe *corev1.Probe, sentinel, enableTLS bool) *corev1.Probe {
	if probe == nil {
		probe = &corev1.Probe{}
	}
	if !probeHasHandler(probe) {
		healthCheckScript := redisCLIAuthSanitizer + "\n" + "RESP=\"$(" + redisCLIProbeCommand(sentinel, enableTLS, "ping") + ")\"\n" + "[ \"$RESP\" = \"PONG\" ]"

		// `-e` causes the shell to exit immediately if a (nontested) command fails
		probe.ProbeHandler = corev1.ProbeHandler{
			Exec: &corev1.ExecAction{
				Command: []string{"sh", "-ec", healthCheckScript},
			},
		}
	}
	return probe
}

func probeHasHandler(probe *corev1.Probe) bool {
	return probe.Exec != nil || probe.HTTPGet != nil || probe.TCPSocket != nil || probe.GRPC != nil
}

// redisCLIProbeCommand renders the redis-cli invocation the default probes run
// against the local Redis or Sentinel, followed by args.
func redisCLIProbeCommand(sentinel, enableTLS bool, args ...string) string {
	command := []string{"redis-cli", "-h", "$(hostname)"}
	if sentinel {
		command = append(command, "-p", "${SENTINEL_PORT}")
	} else {
		command = append(command, "-p", "${REDIS_PORT}")
	}
	if enableTLS {
		command = append(command, "--tls", "--cert", "${REDIS_TLS_CERT}", "--key", "${REDIS_TLS_CERT_KEY}", "${REDIS_TLS_CA_CERT:+--cacert}", "${REDIS_TLS_CA_CERT}")
	}
	return strings.Join(append(command, args...), " ")
}

// sentinelMasterReadinessScript reports a Sentinel ready only once it monitors
// MASTER_GROUP_NAME at a real address. A Sentinel started from the image
// entrypoint monitors 0.0.0.0 until the operator sends SENTINEL MONITOR, and
// answers PING all along; clients that ask it for the master get 0.0.0.0.
//
// The reply must be exactly a host and a numeric port: a nil reply (unknown
// group) or an error such as NOAUTH does not split into two words.
func sentinelMasterReadinessScript(enableTLS bool) string {
	return redisCLIAuthSanitizer + "\n" +
		"set -f\n" +
		"RESP=\"$(" + redisCLIProbeCommand(true, enableTLS, "sentinel", "get-master-addr-by-name", "\"${MASTER_GROUP_NAME}\"") + ")\"\n" +
		"set -- $RESP\n" +
		"[ \"$#\" -eq 2 ]\n" +
		"case \"$1\" in 0.0.0.0|::) exit 1 ;; esac\n" +
		"case \"$2\" in *[!0-9]*) exit 1 ;; esac"
}

// getEnvironmentVariables returns all the required Environment Variables
func getEnvironmentVariables(params containerParameters, clusterVersion *string, extra []corev1.EnvVar) []corev1.EnvVar {
	envVars := []corev1.EnvVar{
		{Name: "SERVER_MODE", Value: params.Role},
		{Name: "SETUP_MODE", Value: params.Role},
	}
	if clusterVersion != nil {
		envVars = append(envVars, corev1.EnvVar{Name: "REDIS_MAJOR_VERSION", Value: *clusterVersion})
	}
	if maxMemory := maxMemoryEnv(params.Resources, params.MaxMemoryPercentOfLimit); maxMemory != nil {
		envVars = append(envVars, *maxMemory)
	}
	envVars = append(envVars, redisConnectionEnv(params.Role, params.Port)...)
	if params.TLSConfig != nil {
		envVars = append(envVars, GenerateTLSEnvironmentVariables(params.TLSConfig)...)
	}
	if acl := params.ACLConfig; acl != nil {
		aclFile := "/etc/redis/user.acl"
		if acl.PersistentVolumeClaim != nil {
			aclFile = "/data/redis/user.acl"
		}
		envVars = append(envVars, corev1.EnvVar{Name: "ACL_MODE", Value: "true"}, corev1.EnvVar{Name: "ACL_FILE_PATH", Value: aclFile})
	}
	if ptr.Deref(params.EnabledPassword, false) {
		envVars = append(envVars, secretEnvVar("REDIS_PASSWORD", *params.SecretName, *params.SecretKey),
			secretEnvVar("REDISCLI_AUTH", *params.SecretName, *params.SecretKey))
	}
	if ptr.Deref(params.PersistenceEnabled, false) {
		envVars = append(envVars, corev1.EnvVar{Name: "PERSISTENCE_ENABLED", Value: "true"})
	}
	envVars = append(envVars, extra...)
	sort.SliceStable(envVars, func(i, j int) bool {
		return envVars[i].Name < envVars[j].Name
	})
	return envVars
}

func redisConnectionEnv(role string, port *int) []corev1.EnvVar {
	defaultPort, portName := common.RedisPort, "REDIS_PORT"
	if role == "sentinel" {
		defaultPort, portName = common.SentinelPort, "SENTINEL_PORT"
	}
	env := []corev1.EnvVar{{Name: "REDIS_ADDR", Value: "redis://localhost:" + strconv.Itoa(defaultPort)}}
	if port != nil {
		env = append(env, corev1.EnvVar{Name: portName, Value: strconv.Itoa(*port)})
	}
	return env
}

func maxMemoryEnv(resources *corev1.ResourceRequirements, percent *int) *corev1.EnvVar {
	if resources == nil || ptr.Deref(percent, 0) <= 0 {
		return nil
	}
	limit := resources.Limits.Memory().Value()
	if limit <= 0 {
		return nil
	}
	maxMemory := int(float64(limit) * float64(*percent) / 100)
	return &corev1.EnvVar{Name: consts.ENV_KEY_REDIS_MAX_MEMORY, Value: strconv.FormatInt(int64(maxMemory), 10)}
}

func secretEnvVar(env, name, key string) corev1.EnvVar {
	return corev1.EnvVar{
		Name: env,
		ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: name},
			Key:                  key,
		}},
	}
}

// createStatefulSet is a method to create statefulset in Kubernetes
func createStatefulSet(ctx context.Context, cl kubernetes.Interface, namespace string, stateful *appsv1.StatefulSet) error {
	_, err := cl.AppsV1().StatefulSets(namespace).Create(ctx, stateful, metav1.CreateOptions{})
	if err != nil {
		log.FromContext(ctx).Error(err, "Redis stateful creation failed")
		return err
	}
	log.FromContext(ctx).V(1).Info("Redis stateful successfully created")
	return nil
}

// updateStatefulSet is a method to update statefulset in Kubernetes
func updateStatefulSet(ctx context.Context, cl kubernetes.Interface, namespace string, stateful *appsv1.StatefulSet, recreateStateFulSet bool, deletePropagation *metav1.DeletionPropagation) error {
	_, err := cl.AppsV1().StatefulSets(namespace).Update(ctx, stateful, metav1.UpdateOptions{})
	if recreateStateFulSet {
		sErr, ok := err.(*apierrors.StatusError)
		if ok && sErr.ErrStatus.Code == 422 && sErr.ErrStatus.Reason == metav1.StatusReasonInvalid {
			failMsg := make([]string, len(sErr.ErrStatus.Details.Causes))
			for messageCount, cause := range sErr.ErrStatus.Details.Causes {
				failMsg[messageCount] = cause.Message
			}
			log.FromContext(ctx).V(1).Info("recreating StatefulSet because the update operation wasn't possible", "reason", strings.Join(failMsg, ", "))
			if err := cl.AppsV1().StatefulSets(namespace).Delete(ctx, stateful.GetName(), metav1.DeleteOptions{PropagationPolicy: deletePropagation}); err != nil { //nolint:gocritic
				return errors.Wrap(err, "failed to delete StatefulSet to avoid forbidden action")
			}
			return nil // rely on the controller to recreate the StatefulSet
		}
	}
	if err != nil {
		log.FromContext(ctx).Error(err, "Redis statefulset update failed")
		return err
	}
	log.FromContext(ctx).V(1).Info("Redis statefulset successfully updated ")
	return nil
}

// GetStateFulSet is a method to get statefulset in Kubernetes
func GetStatefulSet(ctx context.Context, cl kubernetes.Interface, namespace string, name string) (*appsv1.StatefulSet, error) {
	getOpts := metav1.GetOptions{
		TypeMeta: generateMetaInformation("StatefulSet", "apps/v1"),
	}
	statefulInfo, err := cl.AppsV1().StatefulSets(namespace).Get(ctx, name, getOpts)
	if err != nil {
		log.FromContext(ctx).V(1).Info("Redis statefulset get action failed")
		return nil, err
	}
	log.FromContext(ctx).V(1).Info("Redis statefulset get action was successful")
	return statefulInfo, nil
}

func getSidecars(sidecars *[]commonapi.Sidecar) []commonapi.Sidecar {
	if sidecars == nil {
		return []commonapi.Sidecar{}
	}
	return *sidecars
}

// getDeletionPropagationStrategy returns the deletion propagation strategy based on the annotation
func getDeletionPropagationStrategy(annotations map[string]string) *metav1.DeletionPropagation {
	if annotations == nil {
		return nil
	}

	if strategy, exists := annotations[common.AnnotationKeyRecreateStatefulsetStrategy]; exists {
		var propagation metav1.DeletionPropagation

		switch strings.ToLower(strategy) {
		case "orphan":
			propagation = metav1.DeletePropagationOrphan
		case "background":
			propagation = metav1.DeletePropagationBackground
		default:
			propagation = metav1.DeletePropagationForeground
		}

		return &propagation
	}

	return nil
}
