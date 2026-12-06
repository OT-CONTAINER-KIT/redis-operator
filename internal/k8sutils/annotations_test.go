package k8sutils

import (
	"encoding/json"
	"maps"
	"strconv"
	"testing"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redis/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	"github.com/banzaicloud/k8s-objectmatcher/patch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var (
	statefulSetResource = appsv1.SchemeGroupVersion.WithResource("statefulsets")
	serviceResource     = corev1.SchemeGroupVersion.WithResource("services")
	pdbResource         = policyv1.SchemeGroupVersion.WithResource("poddisruptionbudgets")
)

// getLive reads an object from the fake API server without recording an action.
func getLive(t *testing.T, cl *fake.Clientset, gvr schema.GroupVersionResource, name string) client.Object {
	t.Helper()
	obj, err := cl.Tracker().Get(gvr, "test-ns", name)
	require.NoError(t, err)
	return obj.(client.Object)
}

// annotateLive annotates the live object the way another controller would. With
// recorded set it also adds the annotation to the last-applied configuration,
// which is what earlier operator versions left behind.
func annotateLive(t *testing.T, cl *fake.Clientset, gvr schema.GroupVersionResource, name, key string, recorded bool) {
	t.Helper()
	obj := getLive(t, cl, gvr, name)
	annotations := maps.Clone(obj.GetAnnotations())
	annotations[key] = "live"
	obj.SetAnnotations(annotations)
	if recorded {
		require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(obj))
	}
	require.NoError(t, cl.Tracker().Update(gvr, obj, "test-ns"))
}

// lastAppliedAnnotations returns the annotations in the last-applied configuration.
func lastAppliedAnnotations(t *testing.T, obj client.Object) map[string]string {
	t.Helper()
	original, err := patch.DefaultAnnotator.GetOriginalConfiguration(obj)
	require.NoError(t, err)
	var recorded metav1.PartialObjectMetadata
	require.NoError(t, json.Unmarshal(original, &recorded))
	return recorded.Annotations
}

// updatesDuring runs a reconcile and returns the names of the objects it
// updated. Any other kind of write fails the test.
func updatesDuring(t *testing.T, cl *fake.Clientset, reconcile func() error) []string {
	t.Helper()
	cl.ClearActions()
	require.NoError(t, reconcile())
	updated := []string{}
	for _, action := range cl.Actions() {
		switch action.GetVerb() {
		case "get", "list":
		case "update":
			updated = append(updated, action.(k8stesting.UpdateAction).GetObject().(client.Object).GetName())
		default:
			t.Fatalf("unexpected %s of %s", action.GetVerb(), action.GetResource().Resource)
		}
	}
	return updated
}

type liveAnnotationReconcileFunc func(t *testing.T, cl kubernetes.Interface, annotations map[string]string, size int32) error

func liveAnnotationObjectMeta(annotations map[string]string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name:        "test",
		Namespace:   "test-ns",
		Labels:      map[string]string{"app": "test"},
		Annotations: maps.Clone(annotations),
	}
}

func setupLiveAnnotationTest(t *testing.T, reconcile liveAnnotationReconcileFunc, annotations map[string]string) *fake.Clientset {
	t.Helper()
	cl := fake.NewSimpleClientset()
	fn := func() error { return reconcile(t, cl, annotations, 3) }
	require.NoError(t, fn())
	require.Empty(t, updatesDuring(t, cl, fn))
	return cl
}

func requireLiveAnnotationSettles(t *testing.T, cl *fake.Clientset, reconcile liveAnnotationReconcileFunc, annotations map[string]string, size int32) {
	t.Helper()
	fn := func() error { return reconcile(t, cl, annotations, size) }
	require.Equal(t, []string{"test"}, updatesDuring(t, cl, fn))
	assert.Empty(t, updatesDuring(t, cl, fn), "a second identical reconcile must not write")
}

func runLiveAnnotationSettleCases(t *testing.T, resource schema.GroupVersionResource, reconcile liveAnnotationReconcileFunc) {
	t.Helper()
	base := map[string]string{"operator": "v1"}
	t.Run("annotation removed from the desired object", func(t *testing.T) {
		cl := setupLiveAnnotationTest(t, reconcile, map[string]string{"operator": "v1", "removed": "live"})
		requireLiveAnnotationSettles(t, cl, reconcile, base, 3)
		live := getLive(t, cl, resource, "test")
		assert.Equal(t, "live", live.GetAnnotations()["removed"])
		assert.Equal(t, base, lastAppliedAnnotations(t, live))
	})
	t.Run("third-party annotation followed by a spec change", func(t *testing.T) {
		cl := setupLiveAnnotationTest(t, reconcile, base)
		annotateLive(t, cl, resource, "test", "third-party", false)
		requireLiveAnnotationSettles(t, cl, reconcile, base, 5)
		live := getLive(t, cl, resource, "test")
		assert.Equal(t, "live", live.GetAnnotations()["third-party"])
		assert.Equal(t, base, lastAppliedAnnotations(t, live))
	})
	t.Run("third-party annotation already recorded as last-applied", func(t *testing.T) {
		cl := setupLiveAnnotationTest(t, reconcile, base)
		annotateLive(t, cl, resource, "test", "third-party", true)
		requireLiveAnnotationSettles(t, cl, reconcile, base, 3)
		live := getLive(t, cl, resource, "test")
		assert.Equal(t, "live", live.GetAnnotations()["third-party"])
		assert.Equal(t, base, lastAppliedAnnotations(t, live))
	})
	t.Run("no desired annotations", func(t *testing.T) {
		cl := setupLiveAnnotationTest(t, reconcile, nil)
		annotateLive(t, cl, resource, "test", "third-party", false)
		requireLiveAnnotationSettles(t, cl, reconcile, nil, 5)
		live := getLive(t, cl, resource, "test")
		assert.Equal(t, "live", live.GetAnnotations()["third-party"])
		assert.Empty(t, lastAppliedAnnotations(t, live))
	})
	t.Run("changed annotation value is still applied", func(t *testing.T) {
		cl := setupLiveAnnotationTest(t, reconcile, base)
		changed := map[string]string{"operator": "v2"}
		requireLiveAnnotationSettles(t, cl, reconcile, changed, 3)
		live := getLive(t, cl, resource, "test")
		assert.Equal(t, "v2", live.GetAnnotations()["operator"])
		assert.Equal(t, changed, lastAppliedAnnotations(t, live))
	})
}

func TestReconcileSettlesWithLiveAnnotations(t *testing.T) {
	ownerDef := metav1.OwnerReference{APIVersion: "v1", Kind: "Owner", Name: "owner", UID: "12345"}
	tests := []struct {
		name      string
		resource  schema.GroupVersionResource
		reconcile liveAnnotationReconcileFunc
	}{
		{
			name:     "StatefulSet",
			resource: statefulSetResource,
			reconcile: func(t *testing.T, cl kubernetes.Interface, annotations map[string]string, size int32) error {
				t.Helper()
				return CreateOrUpdateStateFul(t.Context(), cl, "test-ns", liveAnnotationObjectMeta(annotations),
					statefulSetParameters{Replicas: ptr.To(size)}, ownerDef,
					initContainerParameters{Image: "redis-init:latest"}, containerParameters{Image: "redis:latest"}, nil)
			},
		},
		{
			name:     "Service",
			resource: serviceResource,
			reconcile: func(t *testing.T, cl kubernetes.Interface, annotations map[string]string, size int32) error {
				t.Helper()
				return CreateOrUpdateService(t.Context(), "test-ns", liveAnnotationObjectMeta(annotations), ownerDef,
					disableMetrics, false, "ClusterIP", int(size), cl)
			},
		},
		{
			name:     "PodDisruptionBudget",
			resource: pdbResource,
			reconcile: func(t *testing.T, cl kubernetes.Interface, annotations map[string]string, size int32) error {
				t.Helper()
				pdb := &policyv1.PodDisruptionBudget{
					TypeMeta:   generateMetaInformation("PodDisruptionBudget", "policy/v1"),
					ObjectMeta: liveAnnotationObjectMeta(annotations),
					Spec: policyv1.PodDisruptionBudgetSpec{
						Selector:     LabelSelectors(map[string]string{"app": "test"}),
						MinAvailable: ptr.To(intstr.FromInt32(size)),
					},
				}
				AddOwnerRefToObject(pdb, ownerDef)
				return CreateOrUpdatePodDisruptionBudget(t.Context(), pdb, cl)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runLiveAnnotationSettleCases(t, tt.resource, tt.reconcile)
		})
	}
}

func TestReplicationServicesDoNotShareAnnotations(t *testing.T) {
	// The main, master and replica Services are built from one annotations map.
	services := []string{"redis", "redis-master", "redis-replica"}
	reconcileWith := func(t *testing.T, cl kubernetes.Interface, value string) func() error {
		t.Helper()
		return func() error {
			return CreateReplicationService(t.Context(), &rrvb2.RedisReplication{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "redis",
					Namespace:   "test-ns",
					UID:         "12345",
					Annotations: map[string]string{"operator": value},
				},
			}, cl)
		}
	}

	t.Run("third-party annotation stays on its own Service", func(t *testing.T) {
		cl := fake.NewSimpleClientset()
		require.NoError(t, reconcileWith(t, cl, "v1")())
		annotateLive(t, cl, serviceResource, "redis", "third-party", false)

		assert.Subset(t, updatesDuring(t, cl, reconcileWith(t, cl, "v2")), services)
		assert.Empty(t, updatesDuring(t, cl, reconcileWith(t, cl, "v2")), "a second identical reconcile must not write")

		for _, name := range services {
			live := getLive(t, cl, serviceResource, name)
			assert.Equal(t, "v2", live.GetAnnotations()["operator"], name)
			assert.NotContains(t, lastAppliedAnnotations(t, live), "third-party", name)
			if name == "redis" {
				assert.Equal(t, "live", live.GetAnnotations()["third-party"], name)
			} else {
				assert.NotContains(t, live.GetAnnotations(), "third-party", name)
			}
		}
	})

	t.Run("recorded live annotation settles in one reconcile", func(t *testing.T) {
		cl := fake.NewSimpleClientset()
		require.NoError(t, reconcileWith(t, cl, "v1")())
		for _, name := range services {
			annotateLive(t, cl, serviceResource, name, "stale", true)
		}

		assert.ElementsMatch(t, services, updatesDuring(t, cl, reconcileWith(t, cl, "v1")))
		assert.Empty(t, updatesDuring(t, cl, reconcileWith(t, cl, "v1")), "a second identical reconcile must not write")

		for _, name := range services {
			live := getLive(t, cl, serviceResource, name)
			assert.Equal(t, "live", live.GetAnnotations()["stale"], name)
			assert.NotContains(t, lastAppliedAnnotations(t, live), "stale", name)
		}
	})
}

func TestStatefulSetSettlesAfterPVCResize(t *testing.T) {
	cl := fake.NewSimpleClientset()
	reconcileWith := func(size string, recreate bool) func() error {
		return func() error {
			cr := &rvb2.Redis{
				ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "test-ns", UID: "12345"},
				Spec: rvb2.RedisSpec{
					KubernetesConfig: commonapi.KubernetesConfig{
						Image: "redis:latest",
						// Otherwise the recreate annotation is also copied into the
						// volume claim templates. Turning recreation on would then
						// change them, and a real API server rejects that update.
						IgnoreAnnotations: []string{common.AnnotationKeyRecreateStatefulset},
					},
					Storage: &commonapi.Storage{
						VolumeClaimTemplate: corev1.PersistentVolumeClaim{
							Spec: corev1.PersistentVolumeClaimSpec{
								Resources: corev1.VolumeResourceRequirements{
									Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
								},
							},
						},
					},
				},
			}
			if recreate {
				cr.Annotations = map[string]string{common.AnnotationKeyRecreateStatefulset: "true"}
			}
			return CreateStandaloneRedis(t.Context(), cr, cl)
		}
	}
	require.NoError(t, reconcileWith("2Gi", false)())
	templates := getLive(t, cl, statefulSetResource, "test").(*appsv1.StatefulSet).Spec.VolumeClaimTemplates
	require.Len(t, templates, 1)

	resized := resource.MustParse("3Gi")
	// The volume claim templates must not change in either step: they are
	// immutable, so the API server would reject the update.
	requireSettles := func(size string, recreate bool) {
		t.Helper()
		require.Equal(t, []string{"test"}, updatesDuring(t, cl, reconcileWith(size, recreate)))
		require.Empty(t, updatesDuring(t, cl, reconcileWith(size, recreate)), "a second identical reconcile must not write")

		live := getLive(t, cl, statefulSetResource, "test").(*appsv1.StatefulSet)
		require.Equal(t, templates, live.Spec.VolumeClaimTemplates)
		require.Equal(t, strconv.FormatInt(resized.Value(), 10), live.Annotations["storageCapacity"])
	}

	// Without recreation, storageCapacity is part of the desired object.
	requireSettles("3Gi", false)
	// With recreation and the original size, it is only on the live object.
	requireSettles("2Gi", true)
}
