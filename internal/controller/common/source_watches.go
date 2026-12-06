package common

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// ConfigSourcesIndex indexes CRs by the kind and name of each configuration source.
const ConfigSourcesIndex = "redis.configSources"

// ConfigSourceKeys returns kind-qualified keys for the workload's same-namespace references.
func ConfigSourceKeys(secrets SecretReferences, configMaps ...*string) []string {
	keys := make([]string, 0, len(secrets)+len(configMaps))
	for name := range secrets {
		keys = append(keys, "Secret/"+name)
	}
	for _, name := range configMaps {
		if ptr.Deref(name, "") != "" {
			keys = append(keys, "ConfigMap/"+*name)
		}
	}
	return keys
}

// WatchConfigSources enqueues owners using the cache's current index of their CR references.
func WatchConfigSources[T client.Object](mgr ctrl.Manager, b *builder.Builder, owner T, owners client.ObjectList, keys func(T) []string) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), owner, ConfigSourcesIndex, func(obj client.Object) []string {
		return keys(obj.(T))
	}); err != nil {
		return err
	}
	for kind, source := range map[string]client.Object{"ConfigMap": &corev1.ConfigMap{}, "Secret": &corev1.Secret{}} {
		b.WatchesMetadata(source, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []ctrl.Request {
			list := owners.DeepCopyObject().(client.ObjectList)
			if err := mgr.GetCache().List(ctx, list, client.InNamespace(obj.GetNamespace()), client.MatchingFields{ConfigSourcesIndex: kind + "/" + obj.GetName()}); err != nil {
				log.FromContext(ctx).Error(err, "Could not list workloads referencing source", "kind", kind, "source", client.ObjectKeyFromObject(obj))
				return nil
			}
			items, err := meta.ExtractList(list)
			if err != nil {
				log.FromContext(ctx).Error(err, "Could not read indexed workloads")
				return nil
			}
			requests := make([]ctrl.Request, 0, len(items))
			for _, item := range items {
				requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(item.(T))})
			}
			return requests
		}))
	}
	return nil
}
