package k8sutils

import (
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/util/maps"
	"github.com/banzaicloud/k8s-objectmatcher/patch"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// setLastAppliedAndMergeAnnotations records desired as the last-applied
// configuration, then keeps the stored annotations that desired does not set.
// Recording has to come first: a stored annotation recorded as last-applied but
// missing from the next desired object looks like a deletion, so every reconcile
// would write the object again.
func setLastAppliedAndMergeAnnotations(stored, desired client.Object) error {
	if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(desired); err != nil {
		return err
	}
	desired.SetAnnotations(maps.MergePreservingExistingKeys(desired.GetAnnotations(), stored.GetAnnotations()))
	return nil
}
