package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/reconciler"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/util/maps"
	"github.com/banzaicloud/k8s-objectmatcher/patch"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const managedAnnotationsKey = "redis.opstreelabs.in/managed-annotations"

func Reconcile(
	ctx context.Context,
	cli client.Client,
	expected corev1.Service,
	owner client.Object,
) (corev1.Service, error) {
	return reconcile(ctx, cli, expected, owner, false)
}

// ReconcileControlled is Reconcile for a Service whose name another workload
// can plausibly use. An existing Service of that name that owner does not
// control is never adopted or rewritten: ReconcileControlled returns an error
// wrapping reconciler.ErrNotControlledByOwner instead.
func ReconcileControlled(
	ctx context.Context,
	cli client.Client,
	expected corev1.Service,
	owner client.Object,
) (corev1.Service, error) {
	return reconcile(ctx, cli, expected, owner, true)
}

func reconcile(
	ctx context.Context,
	cli client.Client,
	expected corev1.Service,
	owner client.Object,
	requireControlledByOwner bool,
) (corev1.Service, error) {
	if err := recordManagedAnnotations(&expected); err != nil {
		return expected, err
	}
	if err := recordAppliedSpec(&expected); err != nil {
		return expected, fmt.Errorf("record the applied spec of service %s/%s: %w", expected.Namespace, expected.Name, err)
	}
	var replaceSpec bool
	reconciled, err := reconciler.Reconcile(ctx, reconciler.Params{
		Client:                   cli,
		Owner:                    owner,
		Expected:                 &expected,
		RequireControlledByOwner: requireControlledByOwner,
		NeedUpdate: func(existed client.Object) bool {
			metadataChanged, specChanged, err := needUpdate(&expected, existed.(*corev1.Service))
			if err != nil {
				log.FromContext(ctx).Error(err, "Could not compare the service spec, replacing it",
					"namespace", expected.Namespace, "name", expected.Name)
				specChanged = true
			}
			replaceSpec = specChanged
			return metadataChanged || specChanged
		},
		Update: func(existed client.Object) {
			update(&expected, existed.(*corev1.Service), replaceSpec)
		},
	})
	if err != nil || reconciled == nil {
		return expected, err
	}
	svc, ok := reconciled.(*corev1.Service)
	if !ok || svc == nil {
		return expected, err
	}
	return *svc, nil
}

// Delete removes the named Service when owner controls it. A missing Service,
// or one owner does not control, is not an error.
func Delete(ctx context.Context, cli client.Client, namespace, name string, owner client.Object) error {
	existed := &corev1.Service{}
	err := cli.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, existed)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to get Service %s/%s: %w", namespace, name, err)
	}
	if !metav1.IsControlledBy(existed, owner) {
		return nil
	}
	log.FromContext(ctx).Info("Deleting resource", "kind", "Service", "namespace", namespace, "name", name)
	if err := cli.Delete(ctx, existed); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete Service %s/%s: %w", namespace, name, err)
	}
	return nil
}

func recordManagedAnnotations(expected *corev1.Service) error {
	keys := managedAnnotationKeys(expected.Annotations)
	if len(keys) == 0 {
		return nil
	}
	encoded, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	annotations := maps.Copy(expected.Annotations)
	annotations[managedAnnotationsKey] = string(encoded)
	expected.Annotations = annotations
	return nil
}

func managedAnnotationKeys(annotations map[string]string) []string {
	var keys []string
	for k := range annotations {
		if k == managedAnnotationsKey || k == patch.LastAppliedConfig {
			continue
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func withdrawnAnnotations(expected, existed *corev1.Service) []string {
	raw, ok := existed.Annotations[managedAnnotationsKey]
	if !ok || raw == "" {
		return nil
	}
	var previous []string
	if err := json.Unmarshal([]byte(raw), &previous); err != nil {
		return nil
	}
	var withdrawn []string
	for _, k := range previous {
		if _, wanted := expected.Annotations[k]; wanted {
			continue
		}
		if _, present := existed.Annotations[k]; present {
			withdrawn = append(withdrawn, k)
		}
	}
	return withdrawn
}

func hasStaleManagedAnnotationsKey(expected, existed *corev1.Service) bool {
	if _, expectedHas := expected.Annotations[managedAnnotationsKey]; expectedHas {
		return false
	}
	_, existedHas := existed.Annotations[managedAnnotationsKey]
	return existedHas
}

// recordAppliedSpec stores expected.Spec in patch.LastAppliedConfig so
// subsequent reconciles can ignore API-server-defaulted fields.
func recordAppliedSpec(expected *corev1.Service) error {
	applied := &corev1.Service{Spec: *expected.Spec.DeepCopy()}
	if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(applied); err != nil {
		return err
	}
	annotations := maps.Copy(expected.Annotations)
	annotations[patch.LastAppliedConfig] = applied.Annotations[patch.LastAppliedConfig]
	expected.Annotations = annotations
	return nil
}

func needUpdate(expected, existed *corev1.Service) (metadataChanged, specChanged bool, err error) {
	wantedAnnotations := maps.Copy(expected.Annotations)
	delete(wantedAnnotations, patch.LastAppliedConfig)
	metadataChanged = !maps.IsSubset(expected.Labels, existed.Labels) ||
		!maps.IsSubset(wantedAnnotations, existed.Annotations) ||
		len(withdrawnAnnotations(expected, existed)) > 0 ||
		hasStaleManagedAnnotationsKey(expected, existed)

	specChanged, err = hasSpecChanged(expected, existed)
	return metadataChanged, specChanged, err
}

// hasSpecChanged reports whether expected.Spec differs from existed.Spec beyond
// API-server-defaulted fields, while ensuring full Selector and Ports membership.
func hasSpecChanged(expected, existed *corev1.Service) (bool, error) {
	if !equality.Semantic.DeepEqual(expected.Spec.Selector, existed.Spec.Selector) {
		return true, nil
	}
	if len(expected.Spec.Ports) != len(existed.Spec.Ports) {
		return true, nil
	}
	wanted, err := patch.DefaultAnnotator.GetOriginalConfiguration(expected)
	if err != nil {
		return true, fmt.Errorf("read the wanted spec: %w", err)
	}
	applied, err := patch.DefaultAnnotator.GetOriginalConfiguration(existed)
	if err != nil {
		return true, fmt.Errorf("read the last applied spec: %w", err)
	}
	if !bytes.Equal(wanted, applied) {
		return true, nil
	}
	live := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{patch.LastAppliedConfig: existed.Annotations[patch.LastAppliedConfig]},
		},
		Spec: existed.Spec,
	}
	result, err := patch.DefaultPatchMaker.Calculate(live, &corev1.Service{Spec: expected.Spec},
		patch.IgnoreStatusFields(),
		patch.IgnoreField("metadata"),
	)
	if err != nil {
		return true, fmt.Errorf("compare the spec: %w", err)
	}
	return !result.IsEmpty(), nil
}

func update(expected, existed *corev1.Service, replaceSpec bool) {
	for _, k := range withdrawnAnnotations(expected, existed) {
		delete(existed.Annotations, k)
	}
	existed.Labels = maps.Merge(existed.Labels, expected.Labels)
	existed.Annotations = maps.Merge(existed.Annotations, expected.Annotations)
	if _, keep := expected.Annotations[managedAnnotationsKey]; !keep {
		delete(existed.Annotations, managedAnnotationsKey)
	}
	if !replaceSpec {
		return
	}
	clusterIP := existed.Spec.ClusterIP
	clusterIPs := existed.Spec.ClusterIPs
	existed.Spec = expected.Spec
	if existed.Spec.ClusterIP == "" && clusterIP != "" {
		existed.Spec.ClusterIP = clusterIP
		if len(existed.Spec.ClusterIPs) == 0 && len(clusterIPs) > 0 {
			existed.Spec.ClusterIPs = clusterIPs
		}
	}
}
