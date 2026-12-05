package service

import (
	"bytes"
	"context"
	"fmt"

	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/reconciler"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/util/maps"
	"github.com/banzaicloud/k8s-objectmatcher/patch"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func Reconcile(
	ctx context.Context,
	cli client.Client,
	expected corev1.Service,
	owner client.Object,
) (corev1.Service, error) {
	if err := recordAppliedSpec(&expected); err != nil {
		return expected, fmt.Errorf("record the applied spec of service %s/%s: %w", expected.Namespace, expected.Name, err)
	}
	var replaceSpec bool
	reconciled, err := reconciler.Reconcile(ctx, reconciler.Params{
		Client:   cli,
		Owner:    owner,
		Expected: &expected,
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
		!maps.IsSubset(wantedAnnotations, existed.Annotations)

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
	existed.Labels = maps.Merge(existed.Labels, expected.Labels)
	existed.Annotations = maps.Merge(existed.Annotations, expected.Annotations)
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
