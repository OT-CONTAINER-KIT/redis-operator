package statefulset

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/podtemplate"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/reconciler"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/features"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/util/maps"
	"github.com/banzaicloud/k8s-objectmatcher/patch"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type Params struct {
	Name            string
	Namespace       string
	Annotations     map[string]string
	Replicas        int32
	MinReadySeconds int32
	SelectorLabels  map[string]string
	ServiceName     string
	PodTemplateSpec corev1.PodTemplateSpec
	UpdateStrategy  appsv1.StatefulSetUpdateStrategy
}

type specUpdateMode uint8

const (
	specUpdateNone specUpdateMode = iota
	specUpdateStrategyOnly
	specUpdateFull
)

func New(params Params) appsv1.StatefulSet {
	selectorLabels := params.SelectorLabels
	if len(selectorLabels) == 0 {
		selectorLabels = params.PodTemplateSpec.Labels
	}
	return appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        params.Name,
			Namespace:   params.Namespace,
			Annotations: maps.Copy(params.Annotations),
		},
		Spec: appsv1.StatefulSetSpec{
			ServiceName:     params.ServiceName,
			Replicas:        ptr.To(params.Replicas),
			MinReadySeconds: params.MinReadySeconds,
			Selector: &metav1.LabelSelector{
				MatchLabels: maps.Copy(selectorLabels),
			},
			Template:       params.PodTemplateSpec,
			UpdateStrategy: params.UpdateStrategy,
		},
	}
}

// IsReady reports whether sts has finished any rollout and all desired replicas
// are ready. For OnDelete StatefulSets, Kubernetes does not advance
// Status.CurrentRevision when Pods are replaced manually, so readiness is
// determined from UpdatedReplicas and ReadyReplicas.
func IsReady(sts *appsv1.StatefulSet) bool {
	if sts == nil || sts.Status.ObservedGeneration != sts.Generation {
		return false
	}
	replicas := desiredReplicas(sts)
	if sts.Status.ReadyReplicas != replicas {
		return false
	}
	if sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return sts.Status.UpdatedReplicas >= replicas
	}
	partition := rollingUpdatePartition(sts)
	if sts.Status.UpdatedReplicas < replicas-partition {
		return false
	}
	return partition != 0 || sts.Status.CurrentRevision == sts.Status.UpdateRevision
}

func desiredReplicas(sts *appsv1.StatefulSet) int32 {
	if sts.Spec.Replicas != nil {
		return *sts.Spec.Replicas
	}
	return 1
}

func rollingUpdatePartition(sts *appsv1.StatefulSet) int32 {
	if sts.Spec.UpdateStrategy.RollingUpdate != nil && sts.Spec.UpdateStrategy.RollingUpdate.Partition != nil {
		return *sts.Spec.UpdateStrategy.RollingUpdate.Partition
	}
	return 0
}

// Reconcile creates a missing StatefulSet. Callers can hold updates to an existing workload while a required source is unavailable.
func Reconcile(ctx context.Context, k8sClient client.Client, expected appsv1.StatefulSet, owner client.Object, updateExisting bool) (appsv1.StatefulSet, error) {
	deferral := newTemplateDeferral(owner, &expected)
	if err := recordAppliedSpec(&expected); err != nil {
		return expected, fmt.Errorf("record the applied spec of statefulset %s/%s: %w", expected.Namespace, expected.Name, err)
	}
	var specMode specUpdateMode
	reconciled, err := reconciler.Reconcile(ctx, reconciler.Params{
		Client:   k8sClient,
		Owner:    owner,
		Expected: &expected,
		NeedUpdate: func(existed client.Object) bool {
			if !updateExisting {
				return false
			}
			existedSts := existed.(*appsv1.StatefulSet)
			deferral.apply(ctx, &expected, existedSts)
			var metadataChanged bool
			var cmpErr error
			metadataChanged, specMode, cmpErr = needUpdateMode(&expected, existedSts)
			if cmpErr != nil {
				log.FromContext(ctx).Error(cmpErr, "Could not compare the statefulset spec, replacing it",
					"namespace", expected.Namespace, "name", expected.Name)
				specMode = specUpdateFull
			}
			return metadataChanged || specMode != specUpdateNone
		},
		Update: func(existed client.Object) {
			applyUpdate(&expected, existed.(*appsv1.StatefulSet), specMode)
		},
	})
	// reconciler.Reconcile can return (nil, err) when the downstream
	// Create/Update failed; the previous unconditional type assertion
	// panicked the reconciler with 'interface conversion: client.Object
	// is nil, not *v1.StatefulSet' and crash-looped the operator. Fall
	// back to the expected object so the controller receives a valid
	// StatefulSet alongside the error and schedules a requeue.
	if err != nil || reconciled == nil {
		return expected, err
	}
	sts, ok := reconciled.(*appsv1.StatefulSet)
	if !ok || sts == nil {
		return expected, err
	}
	warnIfMaxUnavailableDropped(ctx, &expected, sts)
	return *sts, nil
}

// templateDeferral implements the DeferPodTemplateUpdates feature gate for
// Reconcile. The zero value does nothing.
type templateDeferral struct {
	inputsKey string
}

// newTemplateDeferral computes the inputs key of owner and sets the annotations
// of a newly created StatefulSet on expected when the feature gate is enabled.
func newTemplateDeferral(owner client.Object, expected *appsv1.StatefulSet) templateDeferral {
	if !features.Enabled(features.DeferPodTemplateUpdates) || owner == nil {
		return templateDeferral{}
	}
	// The Secret versions stamped on the template are inputs that are not part
	// of the resource.
	key := podtemplate.WithSources(podtemplate.InputsKey(owner), &expected.Spec.Template)
	podtemplate.SetCreated(expected, key)
	return templateDeferral{inputsKey: key}
}

// apply keeps the pod template of existed in expected when the owner did not
// change since it was written (see podtemplate.Reconcile), and records the
// applied spec again, as the template may have changed.
func (d templateDeferral) apply(ctx context.Context, expected, existed *appsv1.StatefulSet) {
	if d.inputsKey == "" {
		return
	}
	generated := expected.Spec.Template.DeepCopy()
	podtemplate.Reconcile(expected, existed, lastAppliedPodTemplate(existed), d.inputsKey)
	if err := recordAppliedSpec(expected); err != nil {
		expected.Spec.Template = *generated
		log.FromContext(ctx).Error(err, "Could not keep the stored pod template, applying the generated one",
			"namespace", expected.Namespace, "name", expected.Name)
	}
}

// lastAppliedPodTemplate returns the pod template recorded by recordAppliedSpec
// on sts, without API server defaults, or nil if it is not available.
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

func warnIfMaxUnavailableDropped(ctx context.Context, expected, persisted *appsv1.StatefulSet) {
	if maxUnavailableRequested(expected) && !maxUnavailableRequested(persisted) {
		log.FromContext(ctx).Info("API server did not persist StatefulSet rollingUpdate.maxUnavailable; skipping retries until spec changes",
			"namespace", expected.Namespace, "name", expected.Name)
	}
}

func cloneInt32Ptr(p *int32) *int32 {
	if p == nil {
		return nil
	}
	return ptr.To(*p)
}

func mutableSpec(spec appsv1.StatefulSetSpec) appsv1.StatefulSetSpec {
	return appsv1.StatefulSetSpec{
		Replicas:        cloneInt32Ptr(spec.Replicas),
		MinReadySeconds: spec.MinReadySeconds,
		Template:        *spec.Template.DeepCopy(),
		UpdateStrategy:  *spec.UpdateStrategy.DeepCopy(),
	}
}

// recordAppliedSpec stores the spec of expected in its last-applied
// annotation, so creating and updating the StatefulSet records it as well.
func recordAppliedSpec(expected *appsv1.StatefulSet) error {
	applied := &appsv1.StatefulSet{Spec: mutableSpec(expected.Spec)}
	if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(applied); err != nil {
		return err
	}
	annotations := maps.Copy(expected.Annotations)
	annotations[patch.LastAppliedConfig] = applied.Annotations[patch.LastAppliedConfig]
	expected.Annotations = annotations
	return nil
}

// needUpdate reports whether existed lacks a label or annotation of expected,
// and whether its spec has to be updated.
func needUpdate(expected, existed *appsv1.StatefulSet) (metadataChanged, specChanged bool, err error) {
	metadataChanged, mode, err := needUpdateMode(expected, existed)
	return metadataChanged, mode != specUpdateNone, err
}

func needUpdateMode(expected, existed *appsv1.StatefulSet) (metadataChanged bool, mode specUpdateMode, err error) {
	wantedAnnotations := maps.Copy(expected.Annotations)
	delete(wantedAnnotations, patch.LastAppliedConfig)
	metadataChanged = !maps.IsSubset(expected.Labels, existed.Labels) ||
		!maps.IsSubset(wantedAnnotations, existed.Annotations)

	mode, err = classifySpecUpdate(expected, existed)
	return metadataChanged, mode, err
}

func classifySpecUpdate(expected, existed *appsv1.StatefulSet) (specUpdateMode, error) {
	wanted, err := patch.DefaultAnnotator.GetOriginalConfiguration(expected)
	if err != nil {
		return specUpdateFull, fmt.Errorf("read the wanted spec: %w", err)
	}
	applied, err := patch.DefaultAnnotator.GetOriginalConfiguration(existed)
	if err != nil {
		return specUpdateFull, fmt.Errorf("read the last applied spec: %w", err)
	}
	if !bytes.Equal(wanted, applied) {
		return classifyChangedDesiredSpec(expected, existed, applied)
	}
	return classifyLiveSpecDrift(expected, existed)
}

func classifyChangedDesiredSpec(expected, existed *appsv1.StatefulSet, applied []byte) (specUpdateMode, error) {
	if len(applied) == 0 {
		return specUpdateFull, nil
	}
	var appliedObj appsv1.StatefulSet
	if err := json.Unmarshal(applied, &appliedObj); err != nil {
		return specUpdateFull, nil
	}
	expectedNoStrategy := &appsv1.StatefulSet{Spec: withoutUpdateStrategy(mutableSpec(expected.Spec))}
	appliedNoStrategy := &appsv1.StatefulSet{Spec: withoutUpdateStrategy(mutableSpec(appliedObj.Spec))}
	if err := recordAppliedSpec(expectedNoStrategy); err != nil {
		return specUpdateFull, nil
	}
	if err := recordAppliedSpec(appliedNoStrategy); err != nil {
		return specUpdateFull, nil
	}
	if expectedNoStrategy.Annotations[patch.LastAppliedConfig] != appliedNoStrategy.Annotations[patch.LastAppliedConfig] {
		return specUpdateFull, nil
	}
	liveNoStrategy := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{patch.LastAppliedConfig: appliedNoStrategy.Annotations[patch.LastAppliedConfig]},
		},
		Spec: withoutUpdateStrategy(mutableSpec(existed.Spec)),
	}
	result, err := calculateSpecPatch(liveNoStrategy, expectedNoStrategy.Spec)
	if err != nil || !result.IsEmpty() {
		return specUpdateFull, nil
	}
	return specUpdateStrategyOnly, nil
}

func classifyLiveSpecDrift(expected, existed *appsv1.StatefulSet) (specUpdateMode, error) {
	compareSpec := mutableSpec(expected.Spec)
	lastApplied := existed.Annotations[patch.LastAppliedConfig]
	if maxUnavailableRequested(expected) && !maxUnavailableRequested(existed) {
		compareSpec = withoutMaxUnavailable(compareSpec)
		stripped := &appsv1.StatefulSet{Spec: compareSpec}
		if err := recordAppliedSpec(stripped); err != nil {
			return specUpdateFull, fmt.Errorf("strip maxUnavailable from applied spec: %w", err)
		}
		lastApplied = stripped.Annotations[patch.LastAppliedConfig]
	}
	live := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{patch.LastAppliedConfig: lastApplied}},
		Spec:       mutableSpec(existed.Spec),
	}
	result, err := calculateSpecPatch(live, compareSpec)
	if err != nil {
		return specUpdateFull, fmt.Errorf("compare the spec: %w", err)
	}
	if result.IsEmpty() {
		return specUpdateNone, nil
	}
	return specUpdateFull, nil
}

func calculateSpecPatch(live *appsv1.StatefulSet, expectedSpec appsv1.StatefulSetSpec) (*patch.PatchResult, error) {
	return patch.DefaultPatchMaker.Calculate(live, &appsv1.StatefulSet{Spec: expectedSpec},
		patch.IgnoreStatusFields(),
		patch.IgnoreField("metadata"),
	)
}

func maxUnavailableRequested(sts *appsv1.StatefulSet) bool {
	return sts != nil &&
		sts.Spec.UpdateStrategy.RollingUpdate != nil &&
		sts.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable != nil
}

func withoutUpdateStrategy(spec appsv1.StatefulSetSpec) appsv1.StatefulSetSpec {
	spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{}
	return spec
}

func withoutMaxUnavailable(spec appsv1.StatefulSetSpec) appsv1.StatefulSetSpec {
	if spec.UpdateStrategy.RollingUpdate == nil {
		return spec
	}
	ru := *spec.UpdateStrategy.RollingUpdate.DeepCopy()
	ru.MaxUnavailable = nil
	if ru.Partition == nil {
		spec.UpdateStrategy.RollingUpdate = nil
		return spec
	}
	spec.UpdateStrategy.RollingUpdate = &ru
	return spec
}

// update merges the labels and annotations of expected into existed and, when
// replaceSpec is set, replaces its spec.
func update(expected, existed *appsv1.StatefulSet, replaceSpec bool) {
	mode := specUpdateNone
	if replaceSpec {
		mode = specUpdateFull
	}
	applyUpdate(expected, existed, mode)
}

func applyUpdate(expected, existed *appsv1.StatefulSet, mode specUpdateMode) {
	existed.Labels = maps.Merge(existed.Labels, expected.Labels)
	existed.Annotations = maps.Merge(existed.Annotations, expected.Annotations)
	switch mode {
	case specUpdateStrategyOnly:
		existed.Spec.UpdateStrategy = *expected.Spec.UpdateStrategy.DeepCopy()
	case specUpdateFull:
		existed.Spec.Replicas = cloneInt32Ptr(expected.Spec.Replicas)
		existed.Spec.MinReadySeconds = expected.Spec.MinReadySeconds
		existed.Spec.Template = *expected.Spec.Template.DeepCopy()
		existed.Spec.UpdateStrategy = *expected.Spec.UpdateStrategy.DeepCopy()
	}
}
