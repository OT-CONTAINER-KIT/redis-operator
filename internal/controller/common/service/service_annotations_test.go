package service

import (
	"context"
	"errors"
	"testing"

	"github.com/banzaicloud/k8s-objectmatcher/patch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func baseService(annotations map[string]string) corev1.Service {
	return corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "sentinel-hl",
			Namespace:   "default",
			Labels:      map[string]string{"app": "sentinel"},
			Annotations: annotations,
		},
		Spec: corev1.ServiceSpec{
			ClusterIP: "None",
			Selector:  map[string]string{"app": "sentinel"},
			Ports:     []corev1.ServicePort{{Name: "sentinel", Port: 26379}},
		},
	}
}

func TestReconcileRemovesWithdrawnAnnotationsWhilePreservingThirdParty(t *testing.T) {
	ctx := context.Background()
	cli := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
	key := types.NamespacedName{Namespace: "default", Name: "sentinel-hl"}

	// Initial create with two managed annotations.
	_, err := Reconcile(ctx, cli, baseService(map[string]string{
		"example.com/team":  "storage",
		"example.com/scope": "headless",
	}), nil)
	require.NoError(t, err)

	// Simulate an external controller adding its own annotation.
	var live corev1.Service
	require.NoError(t, cli.Get(ctx, key, &live))
	live.Annotations["external.io/kept"] = "true"
	require.NoError(t, cli.Update(ctx, &live))

	// Withdraw one managed annotation; the other and external annotation must stay.
	got, err := Reconcile(ctx, cli, baseService(map[string]string{"example.com/team": "storage"}), nil)
	require.NoError(t, err)
	assert.Equal(t, "storage", got.Annotations["example.com/team"])
	assert.NotContains(t, got.Annotations, "example.com/scope")
	assert.Equal(t, "true", got.Annotations["external.io/kept"])

	// Withdraw all managed annotations; tracking key and managed keys must disappear.
	got, err = Reconcile(ctx, cli, baseService(nil), nil)
	require.NoError(t, err)
	assert.Equal(t, "true", got.Annotations["external.io/kept"])
	assert.NotContains(t, got.Annotations, "example.com/team")
	assert.NotContains(t, got.Annotations, "example.com/scope")
	assert.NotContains(t, got.Annotations, managedAnnotationsKey)
	assert.Contains(t, got.Annotations, patch.LastAppliedConfig)
}

func TestReconcileWithoutAnnotationsDoesNotAddTrackingAnnotation(t *testing.T) {
	ctx := context.Background()
	cli := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()

	got, err := Reconcile(ctx, cli, baseService(nil), nil)
	require.NoError(t, err)
	assert.NotContains(t, got.Annotations, managedAnnotationsKey)
}

func TestReconcileUpdateRejectionReturnsErrorWithoutPanicking(t *testing.T) {
	ctx := context.Background()
	existing := baseService(nil)
	invalidErr := errors.New("Service \"sentinel-hl\" is invalid: metadata.annotations: Invalid value")
	cli := fake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(&existing).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
				return invalidErr
			},
		}).
		Build()

	got, err := Reconcile(ctx, cli, baseService(map[string]string{"invalid key": "val"}), nil)
	require.ErrorIs(t, err, invalidErr)
	assert.Equal(t, "sentinel-hl", got.Name)
}
