package service

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/reconciler"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/util/maps"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	managedAnnotationsKey = "redis.opstreelabs.in/managed-annotations"
	lastAppliedConfigKey  = "banzaicloud.com/last-applied"
)

func Reconcile(
	ctx context.Context,
	cli client.Client,
	expected corev1.Service,
	owner client.Object,
) (corev1.Service, error) {
	if err := recordManagedAnnotations(&expected); err != nil {
		return expected, err
	}
	reconciled, err := reconciler.Reconcile(ctx, reconciler.Params{
		Client:   cli,
		Owner:    owner,
		Expected: &expected,
		NeedUpdate: func(existed client.Object) bool {
			return needUpdate(&expected, existed.(*corev1.Service))
		},
		Update: func(existed client.Object) {
			update(&expected, existed.(*corev1.Service))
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
		if k == managedAnnotationsKey || k == lastAppliedConfigKey {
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

func needUpdate(expected, existed *corev1.Service) bool {
	return !maps.IsSubset(expected.Labels, existed.Labels) ||
		!maps.IsSubset(expected.Annotations, existed.Annotations) ||
		len(withdrawnAnnotations(expected, existed)) > 0 ||
		hasStaleManagedAnnotationsKey(expected, existed) ||
		!equality.Semantic.DeepEqual(expected.Spec, existed.Spec)
}

func update(expected, existed *corev1.Service) {
	for _, k := range withdrawnAnnotations(expected, existed) {
		delete(existed.Annotations, k)
	}
	existed.Labels = maps.Merge(existed.Labels, expected.Labels)
	existed.Annotations = maps.Merge(existed.Annotations, expected.Annotations)
	if _, keep := expected.Annotations[managedAnnotationsKey]; !keep {
		delete(existed.Annotations, managedAnnotationsKey)
	}
	existed.Spec = expected.Spec
}
