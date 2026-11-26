package k8sutils

import (
	"context"
	"fmt"
	"testing"

	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/podtemplate"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/features"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sClientFake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

func setDeferPodTemplateUpdates(t *testing.T, enabled bool) {
	t.Helper()
	original := features.Enabled(features.DeferPodTemplateUpdates)
	require.NoError(t, features.MutableFeatureGate.Set(fmt.Sprintf("DeferPodTemplateUpdates=%t", enabled)))
	t.Cleanup(func() {
		require.NoError(t, features.MutableFeatureGate.Set(fmt.Sprintf("DeferPodTemplateUpdates=%t", original)))
	})
}

func countStatefulSetUpdates(client *k8sClientFake.Clientset) int {
	n := 0
	for _, a := range client.Actions() {
		if a.GetVerb() == "update" && a.GetResource().Resource == "statefulsets" {
			n++
		}
	}
	return n
}

// deferFixture simulates an operator upgrade by rendering a different init
// container image for an unchanged custom resource (same PodTemplateInputs).
type deferFixture struct {
	t      *testing.T
	client *k8sClientFake.Clientset
}

var deferTestMeta = metav1.ObjectMeta{Name: "redis", Namespace: "ns"}

func newDeferFixture(t *testing.T, objects ...runtime.Object) *deferFixture {
	t.Helper()
	return &deferFixture{t: t, client: k8sClientFake.NewSimpleClientset(objects...)}
}

func deferParams(inputs string, replicas int32) statefulSetParameters {
	return statefulSetParameters{Replicas: ptr.To(replicas), PodTemplateInputs: inputs}
}

func (f *deferFixture) apply(p statefulSetParameters, initImage string) *appsv1.StatefulSet {
	f.t.Helper()
	ownerDef := metav1.OwnerReference{Name: "redis", Kind: "Redis", APIVersion: "redis.redis.opstreelabs.in/v1beta2", UID: "1"}
	initParams := initContainerParameters{Enabled: ptr.To(true), Image: initImage}
	require.NoError(f.t, CreateOrUpdateStateFul(context.TODO(), f.client, deferTestMeta.Namespace, deferTestMeta, p, ownerDef,
		initParams, containerParameters{Image: "redis:7"}, nil))
	sts, err := f.client.AppsV1().StatefulSets(deferTestMeta.Namespace).Get(context.TODO(), deferTestMeta.Name, metav1.GetOptions{})
	require.NoError(f.t, err)
	return sts
}

func initImage(sts *appsv1.StatefulSet) string {
	return sts.Spec.Template.Spec.InitContainers[0].Image
}

func TestCreateOrUpdateStateFulDeferPodTemplateUpdates(t *testing.T) {
	setDeferPodTemplateUpdates(t, true)
	f := newDeferFixture(t)

	sts := f.apply(deferParams("gen1", 1), "operator:v1")
	assert.Equal(t, "gen1", sts.Annotations[podtemplate.AnnotationInputs])
	assert.Equal(t, "false", sts.Annotations[podtemplate.AnnotationPending])

	// New operator version, same resource: the template is kept.
	sts = f.apply(deferParams("gen1", 1), "operator:v2")
	assert.Equal(t, "operator:v1", initImage(sts))
	assert.Equal(t, "true", sts.Annotations[podtemplate.AnnotationPending])

	// Further reconciles do not update the StatefulSet again.
	updates := countStatefulSetUpdates(f.client)
	sts = f.apply(deferParams("gen1", 1), "operator:v2")
	assert.Equal(t, updates, countStatefulSetUpdates(f.client), "a deferred template must not cause an update on every reconcile")
	assert.Equal(t, "operator:v1", initImage(sts))

	// The resource changed: the generated template is applied.
	sts = f.apply(deferParams("gen2", 2), "operator:v2")
	assert.Equal(t, "operator:v2", initImage(sts))
	assert.Equal(t, int32(2), *sts.Spec.Replicas)
	assert.Equal(t, "gen2", sts.Annotations[podtemplate.AnnotationInputs])
	assert.Equal(t, "false", sts.Annotations[podtemplate.AnnotationPending])
}

func TestCreateOrUpdateStateFulDeferUpdatesOtherFields(t *testing.T) {
	setDeferPodTemplateUpdates(t, true)
	f := newDeferFixture(t)

	f.apply(deferParams("gen1", 1), "operator:v1")
	p := deferParams("gen1", 1)
	p.MinReadySeconds = 10
	sts := f.apply(p, "operator:v2")
	assert.Equal(t, "operator:v1", initImage(sts))
	assert.Equal(t, int32(10), sts.Spec.MinReadySeconds)
}

func TestCreateOrUpdateStateFulDeferAdoption(t *testing.T) {
	setDeferPodTemplateUpdates(t, false)
	f := newDeferFixture(t)
	sts := f.apply(deferParams("gen1", 1), "operator:v1")
	assert.NotContains(t, sts.Annotations, podtemplate.AnnotationInputs)

	setDeferPodTemplateUpdates(t, true)
	sts = f.apply(deferParams("gen1", 1), "operator:v2")
	assert.Equal(t, "operator:v1", initImage(sts))
	assert.Equal(t, "gen1", sts.Annotations[podtemplate.AnnotationInputs])
	assert.Equal(t, "true", sts.Annotations[podtemplate.AnnotationPending])
}

// The checksum of the external config is stamped on the template, so a change
// of the ConfigMap content applies the generated template.
func TestCreateOrUpdateStateFulDeferExternalConfigChange(t *testing.T) {
	setDeferPodTemplateUpdates(t, true)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: deferTestMeta.Namespace}, Data: map[string]string{"redis.conf": "a"}}
	f := newDeferFixture(t, cm)
	p := deferParams("gen1", 1)
	p.ExternalConfig = ptr.To("cfg")

	f.apply(p, "operator:v1")
	assert.Equal(t, "operator:v1", initImage(f.apply(p, "operator:v2")), "same ConfigMap content: deferred")

	cm.Data["redis.conf"] = "b"
	_, err := f.client.CoreV1().ConfigMaps(deferTestMeta.Namespace).Update(context.TODO(), cm, metav1.UpdateOptions{})
	require.NoError(t, err)
	sts := f.apply(p, "operator:v2")
	assert.Equal(t, "operator:v2", initImage(sts), "new ConfigMap content: applied")
	assert.Equal(t, "false", sts.Annotations[podtemplate.AnnotationPending])
}

func TestCreateOrUpdateStateFulDeferGateDisabled(t *testing.T) {
	setDeferPodTemplateUpdates(t, false)
	f := newDeferFixture(t)
	f.apply(deferParams("gen1", 1), "operator:v1")
	assert.Equal(t, "operator:v2", initImage(f.apply(deferParams("gen1", 1), "operator:v2")))
}

func TestApplyPodTemplateAnnotationIsNotPropagated(t *testing.T) {
	meta := metav1.ObjectMeta{Name: "redis", Annotations: map[string]string{
		podtemplate.AnnotationApply: "2026-11-26",
		"other":                     "value",
	}}
	anots := generateStatefulSetsAnots(meta, nil)
	assert.NotContains(t, anots, podtemplate.AnnotationApply)
	assert.Equal(t, "value", anots["other"])
}
