package statefulset

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestIsReady(t *testing.T) {
	base := func(strategy appsv1.StatefulSetUpdateStrategy) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Generation: 2},
			Spec: appsv1.StatefulSetSpec{
				Replicas:       ptr.To[int32](3),
				UpdateStrategy: strategy,
			},
			Status: appsv1.StatefulSetStatus{
				ObservedGeneration: 2,
				ReadyReplicas:      3,
				UpdatedReplicas:    3,
				CurrentRevision:    "rev-1",
				UpdateRevision:     "rev-2",
			},
		}
	}

	onDelete := appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	rolling := appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType}

	t.Run("nil or stale generation is not ready", func(t *testing.T) {
		assert.False(t, IsReady(nil))
		sts := base(onDelete)
		sts.Status.ObservedGeneration = 1
		assert.False(t, IsReady(sts))
	})

	t.Run("OnDelete partial manual replacement is not ready", func(t *testing.T) {
		sts := base(onDelete)
		sts.Status.UpdatedReplicas = 2
		assert.False(t, IsReady(sts))
	})

	t.Run("OnDelete completed manual replacement passes despite differing CurrentRevision", func(t *testing.T) {
		assert.True(t, IsReady(base(onDelete)))
	})

	t.Run("RollingUpdate waits for CurrentRevision to match UpdateRevision", func(t *testing.T) {
		sts := base(rolling)
		assert.False(t, IsReady(sts))
		sts.Status.CurrentRevision = "rev-2"
		assert.True(t, IsReady(sts))
	})
}

func TestStrategyOnlyUpdatePreservesReloaderTemplate(t *testing.T) {
	ctx := context.Background()
	owner := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "redis-replication", Namespace: "default", UID: "owner-uid"}}
	cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
	key := types.NamespacedName{Namespace: "default", Name: "redis-replication-s"}

	sts := newTestStatefulSet("redis-sentinel:v7")
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
		Type:          appsv1.RollingUpdateStatefulSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To[int32](2)},
	}
	_, err := Reconcile(ctx, cl, sts, owner, true)
	require.NoError(t, err)

	var live appsv1.StatefulSet
	require.NoError(t, cl.Get(ctx, key, &live))
	live.Spec.Template.Annotations = map[string]string{reloaderAnnotation: "secret-v1"}
	live.Spec.Template.Spec.Containers[0].Env = append(
		live.Spec.Template.Spec.Containers[0].Env,
		corev1.EnvVar{Name: "STAKATER_TLS_SECRET", Value: "abc"},
	)
	require.NoError(t, cl.Update(ctx, &live))

	// Change only UpdateStrategy.RollingUpdate.Partition: Reloader markers must survive.
	sts.Spec.UpdateStrategy.RollingUpdate.Partition = ptr.To[int32](0)
	_, err = Reconcile(ctx, cl, sts, owner, true)
	require.NoError(t, err)
	require.NoError(t, cl.Get(ctx, key, &live))
	assert.Equal(t, ptr.To[int32](0), live.Spec.UpdateStrategy.RollingUpdate.Partition)
	assert.Equal(t, "secret-v1", live.Spec.Template.Annotations[reloaderAnnotation])
	assert.Contains(t, live.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "STAKATER_TLS_SECRET", Value: "abc"})

	// Changing the Pod template still replaces the spec as a whole.
	sts.Spec.Template.Spec.Containers[0].Image = "redis-sentinel:v8"
	_, err = Reconcile(ctx, cl, sts, owner, true)
	require.NoError(t, err)
	require.NoError(t, cl.Get(ctx, key, &live))
	assert.Equal(t, "redis-sentinel:v8", live.Spec.Template.Spec.Containers[0].Image)
	assert.NotContains(t, live.Spec.Template.Annotations, reloaderAnnotation)
}

func TestDroppedMaxUnavailableDoesNotRetryLoop(t *testing.T) {
	ctx := context.Background()
	owner := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "redis-replication", Namespace: "default", UID: "owner-uid"}}
	updates := 0
	dropMaxUnavailable := func(obj client.Object) {
		if s, ok := obj.(*appsv1.StatefulSet); ok && s.Spec.UpdateStrategy.RollingUpdate != nil {
			s.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable = nil
		}
	}
	cl := fake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				dropMaxUnavailable(obj)
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				updates++
				dropMaxUnavailable(obj)
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()

	sts := newTestStatefulSet("redis-sentinel:v7")
	sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{
		Type: appsv1.RollingUpdateStatefulSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{
			Partition:      ptr.To[int32](1),
			MaxUnavailable: ptr.To(intstr.FromInt32(1)),
		},
	}

	_, err := Reconcile(ctx, cl, sts, owner, true)
	require.NoError(t, err)
	assert.Equal(t, 0, updates)

	// Reconciling again when the API server pruned MaxUnavailable must not loop.
	_, err = Reconcile(ctx, cl, sts, owner, true)
	require.NoError(t, err)
	assert.Equal(t, 0, updates)

	// An actual image change still applies.
	sts.Spec.Template.Spec.Containers[0].Image = "redis-sentinel:v8"
	_, err = Reconcile(ctx, cl, sts, owner, true)
	require.NoError(t, err)
	assert.Equal(t, 1, updates)
}
