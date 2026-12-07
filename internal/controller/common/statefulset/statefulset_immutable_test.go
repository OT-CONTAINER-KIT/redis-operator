package statefulset

import (
	"testing"

	"github.com/OT-CONTAINER-KIT/redis-operator/internal/testutil"
	"github.com/banzaicloud/k8s-objectmatcher/patch"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestReconcilePreservesUnmanagedSpec(t *testing.T) {
	stored := newTestStatefulSet("redis:7")
	stored.Spec.Selector.MatchLabels["env"] = "prod"
	stored.Spec.Template.Labels["env"] = "prod"
	stored.Spec.ServiceName = "old-service"
	stored.Spec.PodManagementPolicy = appsv1.ParallelPodManagement
	stored.Spec.RevisionHistoryLimit = ptr.To[int32](5)
	stored.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}}
	stored.Spec.Ordinals = &appsv1.StatefulSetOrdinals{Start: 1}
	stored.Spec.PersistentVolumeClaimRetentionPolicy = &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{WhenScaled: appsv1.RetainPersistentVolumeClaimRetentionPolicyType}
	stored = applied(t, stored)
	cl := fake.NewClientBuilder().WithObjects(&stored).WithInterceptorFuncs(testutil.StatefulSetUpdateInterceptor()).Build()
	owner := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "redis", Namespace: stored.Namespace, UID: "owner"}}
	expected := newTestStatefulSet("redis:8")
	expected.Spec.Template.Labels["env"] = "prod"
	expected.Spec.Replicas = ptr.To[int32](4)
	expected.Spec.MinReadySeconds = 5
	updated, err := Reconcile(t.Context(), cl, expected, owner, true)
	require.NoError(t, err)
	want := stored.Spec
	want.Template = expected.Spec.Template
	want.Replicas = expected.Spec.Replicas
	want.MinReadySeconds = expected.Spec.MinReadySeconds
	require.Equal(t, want, updated.Spec)
	settled, err := Reconcile(t.Context(), cl, expected, owner, true)
	require.NoError(t, err)
	require.Equal(t, updated.ResourceVersion, settled.ResourceVersion)
}

func TestReconcileLegacyAppliedSpecKeepsReloaderAnnotation(t *testing.T) {
	for _, strategy := range []appsv1.StatefulSetUpdateStrategyType{appsv1.RollingUpdateStatefulSetStrategyType, appsv1.OnDeleteStatefulSetStrategyType} {
		t.Run(string(strategy), func(t *testing.T) {
			expected := newTestStatefulSet("redis:7")
			expected.Spec.UpdateStrategy.Type = appsv1.RollingUpdateStatefulSetStrategyType
			legacy := &appsv1.StatefulSet{Spec: expected.Spec}
			require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(legacy))
			stored := expected.DeepCopy()
			stored.Annotations[patch.LastAppliedConfig] = legacy.Annotations[patch.LastAppliedConfig]
			stored.Spec.Template.Annotations = map[string]string{reloaderAnnotation: "secret"}
			cl := fake.NewClientBuilder().WithObjects(stored).WithInterceptorFuncs(testutil.StatefulSetUpdateInterceptor()).Build()
			owner := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "redis", Namespace: stored.Namespace, UID: "owner"}}
			expected.Spec.UpdateStrategy.Type = strategy
			updated, err := Reconcile(t.Context(), cl, expected, owner, true)
			require.NoError(t, err)
			require.Equal(t, strategy, updated.Spec.UpdateStrategy.Type)
			require.Equal(t, "secret", updated.Spec.Template.Annotations[reloaderAnnotation])
			settled, err := Reconcile(t.Context(), cl, expected, owner, true)
			require.NoError(t, err)
			require.Equal(t, updated.ResourceVersion, settled.ResourceVersion)
		})
	}
}
