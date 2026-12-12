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

package rediscluster

import (
	"context"
	"fmt"
	"reflect"
	"time"

	rcvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/rediscluster/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/redis"
	intctrlutil "github.com/OT-CONTAINER-KIT/redis-operator/internal/controllerutil"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	RedisClusterFinalizer = "redisClusterFinalizer"
)

type retireClusterPods func(context.Context, kubernetes.Interface, *rcvb2.RedisCluster, int32, int32) (bool, error)

// Reconciler reconciles a RedisCluster object
type Reconciler struct {
	client.Client
	k8sutils.StatefulSet
	Healer    redis.Healer
	Checker   redis.Checker
	K8sClient kubernetes.Interface
	Recorder  record.EventRecorder

	// setDynamicConfig applies spec.redisConfig.dynamicConfig to the cluster's
	// pods. Nil means k8sutils.SetRedisClusterDynamicConfig; tests override it.
	setDynamicConfig               func(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) error
	retireLeaders, retireFollowers retireClusterPods
	probeTopology                  func(context.Context, kubernetes.Interface, *rcvb2.RedisCluster) (bool, error)
	repairNodes                    func(context.Context, kubernetes.Interface, *rcvb2.RedisCluster) error
	clusterHealthCheck             func(context.Context, kubernetes.Interface, *rcvb2.RedisCluster) (bool, error)
	clusterReadyCheck              func(context.Context, kubernetes.Interface, *rcvb2.RedisCluster) bool
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	instance := &rcvb2.RedisCluster{}

	err := r.Get(context.TODO(), req.NamespacedName, instance)
	if err != nil {
		return intctrlutil.RequeueECheck(ctx, err, "failed to get redis cluster instance")
	}
	if instance.GetDeletionTimestamp() != nil {
		if err = k8sutils.HandleRedisClusterFinalizer(ctx, r.Client, instance, RedisClusterFinalizer); err != nil {
			return intctrlutil.RequeueE(ctx, err, "failed to handle redis cluster finalizer")
		}
		return intctrlutil.Reconciled()
	}
	if common.ShouldSkipReconcile(ctx, instance) {
		return intctrlutil.Reconciled()
	}
	instance.SetDefault()

	if err = k8sutils.AddFinalizer(ctx, instance, RedisClusterFinalizer, r.Client); err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to add finalizer")
	}

	return r.reconcileClusterSize(ctx, instance)
}

func (r *Reconciler) reconcileCluster(ctx context.Context, instance *rcvb2.RedisCluster) (ctrl.Result, error) {
	for _, reconcile := range []func(context.Context, *rcvb2.RedisCluster) (ctrl.Result, error){
		r.reconcileLeader,
		r.reconcileFollower,
		r.reconcileRolloutStatus,
		r.reconcileMembership,
		r.reconcileHealth,
		r.reconcileReadyStatus,
	} {
		result, err := reconcile(ctx, instance)
		if err != nil || !result.IsZero() {
			return result, err
		}
	}
	if err := r.reapplyDynamicConfigIfReady(ctx, instance); err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to set dynamic config")
	}
	for _, role := range []string{"leader", "follower"} {
		labels := common.GetRedisLabels(instance.GetName()+"-"+role, common.SetupTypeCluster, role, instance.GetLabels())
		if err := r.Healer.UpdateRedisRoleLabel(ctx, instance.GetNamespace(), labels, instance.Spec.KubernetesConfig.ExistingPasswordSecret, instance.Spec.TLS, ""); err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
	}
	return intctrlutil.RequeueAfter(ctx, 10*time.Second, "")
}

func (r *Reconciler) applyDynamicConfig(ctx context.Context, instance *rcvb2.RedisCluster) error {
	if r.setDynamicConfig != nil {
		return r.setDynamicConfig(ctx, r.K8sClient, instance)
	}
	return k8sutils.SetRedisClusterDynamicConfig(ctx, r.K8sClient, instance)
}

// reapplyDynamicConfigIfReady applies dynamic config to all Redis instances in
// the cluster on every reconcile once the cluster is ready, so that changes to
// spec.redisConfig.dynamicConfig made after the initial bootstrap are picked up
// instead of only being applied once during the transition into the Ready state.
func (r *Reconciler) reapplyDynamicConfigIfReady(ctx context.Context, instance *rcvb2.RedisCluster) error {
	if instance.Status.State != rcvb2.RedisClusterReady {
		return nil
	}
	return r.applyDynamicConfig(ctx, instance)
}

// shouldScaleUpExistingCluster reports whether the missing leaders should be
// added to an already-formed cluster (`--cluster add-node`) instead of running
// the initial cluster creation command. More than two leaders always means the
// cluster has been formed, since `--cluster create` requires at least three
// nodes. With one or two leaders the cluster is either a formed single-node
// cluster being scaled up (issue #1521) or an initial creation that has not
// completed yet; slot assignment distinguishes the two, because a formed
// cluster has all 16384 slots assigned and running `--cluster create` against
// its non-empty nodes would fail.
func (r *Reconciler) shouldScaleUpExistingCluster(ctx context.Context, instance *rcvb2.RedisCluster, leaderCount int32) (bool, error) {
	if leaderCount > 2 {
		return true, nil
	}
	formed, err := r.clusterHasFullSlotCoverage(ctx, instance)
	if formed && leaderCount == 0 {
		return false, fmt.Errorf("refusing cluster creation: all slots are assigned but no leaders are visible")
	}
	return formed, err
}

func (r *Reconciler) clusterHasFullSlotCoverage(ctx context.Context, instance *rcvb2.RedisCluster) (bool, error) {
	slots, err := r.Checker.GetClusterSlotsAssigned(ctx, instance)
	if err != nil {
		return false, err
	}
	const totalSlots = 16384
	switch slots {
	case totalSlots:
		return true, nil
	case 0:
		return false, nil
	default:
		return false, fmt.Errorf("refusing cluster creation with %d of %d slots assigned", slots, totalSlots)
	}
}

func (r *Reconciler) updateStatus(ctx context.Context, rc *rcvb2.RedisCluster, status rcvb2.RedisClusterStatus) (ctrl.Result, error) {
	if reflect.DeepEqual(rc.Status, status) {
		return intctrlutil.Reconciled()
	}
	copy := rc.DeepCopy()
	copy.Spec = rcvb2.RedisClusterSpec{}
	copy.Status = status
	err := common.UpdateStatus(ctx, r.Client, copy)
	if err != nil && apierrors.IsConflict(err) {
		log.FromContext(ctx).Info("conflict detected, reloading instance and retrying status update")
		namespacedName := client.ObjectKey{
			Namespace: rc.Namespace,
			Name:      rc.Name,
		}
		if err := r.Get(ctx, namespacedName, rc); err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
		copy = rc.DeepCopy()
		copy.Spec = rcvb2.RedisClusterSpec{}
		copy.Status = status
		if err := common.UpdateStatus(ctx, r.Client, copy); err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
		return intctrlutil.Requeue()
	}
	return intctrlutil.Reconciled()
}

// getStatefulSetReadyReplicas returns the number of ready replicas reported by
// the StatefulSet status, or 0 if the StatefulSet does not exist yet.
func (r *Reconciler) getStatefulSetReadyReplicas(ctx context.Context, namespace, name string) int32 {
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, sts); err != nil {
		if !apierrors.IsNotFound(err) {
			log.FromContext(ctx).Error(err, "failed to get statefulset", "statefulset", name)
		}
		return 0
	}
	return sts.Status.ReadyReplicas
}

func configSourceKeys(instance *rcvb2.RedisCluster) []string {
	secrets := common.ReferencedSecrets(instance.Spec.TLS, instance.Spec.ACL, instance.Spec.KubernetesConfig.ExistingPasswordSecret)
	return common.ConfigSourceKeys(secrets, common.AdditionalConfigMap(instance.Spec.RedisLeader.RedisConfig), common.AdditionalConfigMap(instance.Spec.RedisFollower.RedisConfig))
}

// SetupWithManager sets up the controller with the Manager.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager, opts controller.Options) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&rcvb2.RedisCluster{}).
		Owns(&appsv1.StatefulSet{}).
		WithOptions(opts)
	if err := common.WatchConfigSources(mgr, b, &rcvb2.RedisCluster{}, &rcvb2.RedisClusterList{}, configSourceKeys); err != nil {
		return err
	}
	return b.Complete(r)
}
