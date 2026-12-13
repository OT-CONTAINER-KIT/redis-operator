/*
Copyright 2020 Opstree Solutions.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package redisrestore

import (
	"context"
	"fmt"

	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	rsvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redissentinel/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/backuputil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// sentinelSuspension records what was paused and scaled, so resume undoes
// exactly that.
type sentinelSuspension struct {
	namespace  string
	annotated  []string         // RedisSentinel CRs we annotated
	stsToScale []string         // sentinel StatefulSets to take down
	sizes      map[string]int32 // original replicas of those we scaled

	scaler     func(ctx context.Context, sts string, replicas int32) error
	unannotate func(ctx context.Context, name string) error
}

// pauseSentinelControllers annotates every RedisSentinel watching the
// replication. Nothing is scaled yet: the embedded sentinel StatefulSet
// belongs to the replication controller, which is still active here.
func (r *Reconciler) pauseSentinelControllers(ctx context.Context, namespace, replicationName, owner string) (*sentinelSuspension, error) {
	sus := &sentinelSuspension{
		namespace: namespace,
		sizes:     map[string]int32{},
		scaler:    func(c context.Context, sts string, n int32) error { return r.scale(c, namespace, sts, n) },
		unannotate: func(c context.Context, name string) error {
			return r.clearSkip(c, backuputil.KindRedisSentinel, namespace, name, owner)
		},
	}
	rr := &rrvb2.RedisReplication{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: replicationName}, rr); err != nil {
		return nil, fmt.Errorf("failed to get RedisReplication %q: %w", replicationName, err)
	}
	if rr.EnableSentinel() {
		sus.stsToScale = append(sus.stsToScale, rr.SentinelStatefulSet())
	}

	list := &rsvb2.RedisSentinelList{}
	if err := r.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("failed to list RedisSentinels: %w", err)
	}
	for i := range list.Items {
		sent := &list.Items[i]
		if sent.Spec.RedisSentinelConfig == nil || sent.Spec.RedisSentinelConfig.RedisReplicationName != replicationName {
			continue
		}
		if err := sus.pause(ctx, r, sent.Name, owner); err != nil {
			_ = sus.resume(ctx)
			return nil, err
		}
	}
	return sus, nil
}

func (sus *sentinelSuspension) pause(ctx context.Context, r *Reconciler, name, owner string) error {
	changed, heldBy, err := r.setSkipReconcile(ctx, backuputil.KindRedisSentinel, sus.namespace, name, owner, true)
	if err != nil {
		return fmt.Errorf("failed to suspend sentinel %q: %w", name, err)
	}
	if !changed && heldBy != owner {
		return fmt.Errorf("RedisSentinel %q already carries its skip-reconcile annotation; refusing to restore a paused target", name)
	}
	sus.annotated = append(sus.annotated, name)
	sus.stsToScale = append(sus.stsToScale, name+"-sentinel")
	log.FromContext(ctx).Info("Suspended sentinel controller for the restore", "sentinel", name)
	return nil
}

// scaleDown stops every sentinel daemon and waits until they are gone. They
// are stateless here; the resumed sentinel controller points fresh daemons at
// the restored master.
func (sus *sentinelSuspension) scaleDown(ctx context.Context, r *Reconciler) error {
	for _, name := range sus.stsToScale {
		sts, err := r.K8sClient.AppsV1().StatefulSets(sus.namespace).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to get sentinel statefulset %q: %w", name, err)
		}
		if sts.Spec.Replicas == nil || *sts.Spec.Replicas == 0 {
			continue
		}
		sus.sizes[name] = *sts.Spec.Replicas
		if err := r.scale(ctx, sus.namespace, name, 0); err != nil {
			return fmt.Errorf("failed to scale down sentinel %q: %w", name, err)
		}
		log.FromContext(ctx).Info("Sentinel daemons scaled down for the restore", "statefulset", name, "replicas", sus.sizes[name])
	}
	for name := range sus.sizes {
		if err := r.waitScaledDown(ctx, sus.namespace, name); err != nil {
			return err
		}
	}
	return nil
}

// resume restores recorded replica counts and clears our annotations. It is
// safe after a partial pause.
func (sus *sentinelSuspension) resume(ctx context.Context) error {
	if sus == nil {
		return nil
	}
	var firstErr error
	for name, size := range sus.sizes {
		if err := sus.scaler(ctx, name, size); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("failed to scale sentinel %q back to %d: %w", name, size, err)
		}
	}
	for _, name := range sus.annotated {
		if err := sus.unannotate(ctx, name); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("failed to clear skip-reconcile on sentinel %q: %w", name, err)
		}
	}
	return firstErr
}
