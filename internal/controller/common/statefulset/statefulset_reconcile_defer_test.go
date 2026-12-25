package statefulset

import (
	"context"
	"fmt"
	"testing"

	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/podtemplate"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/features"
	"github.com/banzaicloud/k8s-objectmatcher/patch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func setDeferPodTemplateUpdates(t *testing.T, enabled bool) {
	t.Helper()
	original := features.Enabled(features.DeferPodTemplateUpdates)
	require.NoError(t, features.MutableFeatureGate.Set(fmt.Sprintf("DeferPodTemplateUpdates=%t", enabled)))
	t.Cleanup(func() {
		require.NoError(t, features.MutableFeatureGate.Set(fmt.Sprintf("DeferPodTemplateUpdates=%t", original)))
	})
}

// deferFixture reconciles the StatefulSet of an embedded Sentinel. Any object
// works as the owner; only its metadata feeds the inputs key.
type deferFixture struct {
	t     *testing.T
	cl    client.Client
	owner *corev1.ConfigMap
}

func newDeferFixture(t *testing.T) *deferFixture {
	t.Helper()
	return &deferFixture{
		t:     t,
		cl:    fake.NewClientBuilder().WithScheme(scheme.Scheme).Build(),
		owner: &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "rr", Namespace: "ns", UID: "1", Generation: 1}},
	}
}

func sentinelStatefulSet(image string, replicas int32, secretVersion string) appsv1.StatefulSet {
	sts := New(Params{
		Name:      "rr-sentinel",
		Namespace: "ns",
		Replicas:  replicas,
		PodTemplateSpec: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "rr-sentinel"}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "sentinel", Image: image}}},
		},
	})
	if secretVersion != "" {
		sts.Spec.Template.Annotations = map[string]string{common.AnnotationKeySecretVersions: `{"pw":"` + secretVersion + `"}`}
	}
	return sts
}

func (f *deferFixture) reconcile(expected appsv1.StatefulSet) appsv1.StatefulSet {
	f.t.Helper()
	_, err := Reconcile(context.Background(), f.cl, expected, f.owner, true)
	require.NoError(f.t, err)
	var sts appsv1.StatefulSet
	require.NoError(f.t, f.cl.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "rr-sentinel"}, &sts))
	return sts
}

func image(sts appsv1.StatefulSet) string {
	return sts.Spec.Template.Spec.Containers[0].Image
}

func TestReconcileDeferPodTemplateUpdates(t *testing.T) {
	setDeferPodTemplateUpdates(t, true)
	f := newDeferFixture(t)

	sts := f.reconcile(sentinelStatefulSet("sentinel:v1", 3, ""))
	assert.Equal(t, "false", sts.Annotations[podtemplate.AnnotationPending])

	// New operator version renders a different template for the same owner.
	sts = f.reconcile(sentinelStatefulSet("sentinel:v2", 3, ""))
	assert.Equal(t, "sentinel:v1", image(sts))
	assert.Equal(t, "true", sts.Annotations[podtemplate.AnnotationPending])

	// Further reconciles with the same inputs do not update the StatefulSet.
	assert.Equal(t, sts.ResourceVersion, f.reconcile(sentinelStatefulSet("sentinel:v2", 3, "")).ResourceVersion)

	// The owner changed: the generated template is applied.
	f.owner.Generation = 2
	sts = f.reconcile(sentinelStatefulSet("sentinel:v2", 5, ""))
	assert.Equal(t, "sentinel:v2", image(sts))
	assert.Equal(t, int32(5), *sts.Spec.Replicas)
	assert.Equal(t, "false", sts.Annotations[podtemplate.AnnotationPending])
}

// A stamped Secret version is an input: a new one applies the generated template.
func TestReconcileDeferPodTemplateUpdatesSecretVersion(t *testing.T) {
	setDeferPodTemplateUpdates(t, true)
	f := newDeferFixture(t)

	f.reconcile(sentinelStatefulSet("sentinel:v1", 3, "1"))
	assert.Equal(t, "sentinel:v1", image(f.reconcile(sentinelStatefulSet("sentinel:v2", 3, "1"))), "same Secret version: deferred")
	assert.Equal(t, "sentinel:v2", image(f.reconcile(sentinelStatefulSet("sentinel:v2", 3, "2"))), "new Secret version: applied")
}

func TestReconcileDeferPodTemplateUpdatesAdoption(t *testing.T) {
	f := newDeferFixture(t)

	setDeferPodTemplateUpdates(t, false)
	f.reconcile(sentinelStatefulSet("sentinel:v1", 3, ""))

	// The gate is enabled together with an operator upgrade.
	setDeferPodTemplateUpdates(t, true)
	sts := f.reconcile(sentinelStatefulSet("sentinel:v2", 3, ""))
	assert.Equal(t, "sentinel:v1", image(sts))
	assert.Equal(t, "true", sts.Annotations[podtemplate.AnnotationPending], "the last applied spec tells the template differs")
}

// An embedded Sentinel StatefulSet written by an operator version that did not
// record the applied spec has only the defaulted template to adopt; it must
// not be reported as pending afterwards.
func TestReconcileDeferPodTemplateUpdatesAdoptionWithoutLastApplied(t *testing.T) {
	setDeferPodTemplateUpdates(t, true)
	f := newDeferFixture(t)
	old := sentinelStatefulSet("sentinel:v1", 3, "")
	delete(old.Annotations, patch.LastAppliedConfig)
	old.Spec.Template.Spec.RestartPolicy = corev1.RestartPolicyAlways // an API server default
	require.NoError(t, f.cl.Create(context.Background(), &old))

	for i := 0; i < 3; i++ {
		sts := f.reconcile(sentinelStatefulSet("sentinel:v1", 3, ""))
		assert.NotEqual(t, "true", sts.Annotations[podtemplate.AnnotationPending], "reconcile %d", i+1)
	}
}
