package testutil

import (
	"context"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// ValidateStatefulSetUpdate checks immutable fields and selector compatibility for fake clients.
func ValidateStatefulSetUpdate(stored, updated *appsv1.StatefulSet) error {
	var errs field.ErrorList
	specPath := field.NewPath("spec")
	selector, err := metav1.LabelSelectorAsSelector(updated.Spec.Selector)
	if err != nil || !selector.Matches(labels.Set(updated.Spec.Template.Labels)) {
		errs = append(errs, field.Invalid(specPath.Child("template", "metadata", "labels"), updated.Spec.Template.Labels, "must match selector"))
	}
	if !equality.Semantic.DeepEqual(immutableSpec(stored.Spec), immutableSpec(updated.Spec)) {
		errs = append(errs, field.Forbidden(specPath, "immutable StatefulSet fields changed"))
	}
	if len(errs) > 0 {
		return apierrors.NewInvalid(appsv1.SchemeGroupVersion.WithKind("StatefulSet").GroupKind(), updated.Name, errs)
	}
	return nil
}

func immutableSpec(spec appsv1.StatefulSetSpec) appsv1.StatefulSetSpec {
	if spec.PodManagementPolicy == "" {
		spec.PodManagementPolicy = appsv1.OrderedReadyPodManagement
	}
	if spec.RevisionHistoryLimit == nil {
		spec.RevisionHistoryLimit = ptr.To[int32](10)
	}
	empty := appsv1.StatefulSetSpec{}
	spec.Replicas = nil
	spec.Ordinals = nil
	spec.Template = empty.Template
	spec.UpdateStrategy = empty.UpdateStrategy
	spec.PersistentVolumeClaimRetentionPolicy = nil
	spec.MinReadySeconds = 0
	return spec
}

// StatefulSetUpdateInterceptor validates StatefulSet updates before the fake client stores them.
func StatefulSetUpdateInterceptor() interceptor.Funcs {
	return interceptor.Funcs{Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		if updated, ok := obj.(*appsv1.StatefulSet); ok {
			var stored appsv1.StatefulSet
			if err := cl.Get(ctx, client.ObjectKeyFromObject(updated), &stored); err != nil {
				return err
			}
			if err := ValidateStatefulSetUpdate(&stored, updated); err != nil {
				return err
			}
		}
		return cl.Update(ctx, obj, opts...)
	}}
}
