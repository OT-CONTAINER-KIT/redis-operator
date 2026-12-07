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
	"time"

	rcvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/rediscluster/v1beta2"
	intctrlutil "github.com/OT-CONTAINER-KIT/redis-operator/internal/controllerutil"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	ctrl "sigs.k8s.io/controller-runtime"
)

func (r *Reconciler) reconcileLeader(ctx context.Context, instance *rcvb2.RedisCluster) (ctrl.Result, error) {
	result, err := r.reconcileInitializingStatus(ctx, instance, "leader")
	if err != nil || !result.IsZero() {
		return result, err
	}
	if err := k8sutils.EnsureRedisClusterNodePortServices(ctx, instance, "leader", r.K8sClient); err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	if err := k8sutils.CreateRedisLeader(ctx, instance, r.K8sClient); err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	if instance.Spec.GetReplicaCounts("leader") != 0 {
		if err := k8sutils.CreateRedisLeaderService(ctx, instance, r.K8sClient); err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
	}
	if err := k8sutils.ReconcileRedisPodDisruptionBudget(ctx, instance, "leader", instance.Spec.RedisLeader.PodDisruptionBudget, r.K8sClient); err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	return intctrlutil.Reconciled()
}

func (r *Reconciler) reconcileFollower(ctx context.Context, instance *rcvb2.RedisCluster) (ctrl.Result, error) {
	desiredFollowers := instance.Spec.GetReplicaCounts("follower")
	if desiredFollowers < 0 {
		return r.invalidFollowerCount(instance)
	}
	if !r.IsStatefulSetReady(ctx, instance.Namespace, instance.Name+"-leader") {
		return intctrlutil.Reconciled()
	}
	result, err := r.reconcileInitializingStatus(ctx, instance, "follower")
	if err != nil || !result.IsZero() {
		return result, err
	}
	if err := k8sutils.EnsureRedisClusterNodePortServices(ctx, instance, "follower", r.K8sClient); err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	result, err = r.retireExcessFollowers(ctx, instance, desiredFollowers)
	if err != nil || !result.IsZero() {
		return result, err
	}
	return r.reconcileFollowerWorkload(ctx, instance, desiredFollowers)
}

func (r *Reconciler) retireExcessFollowers(ctx context.Context, instance *rcvb2.RedisCluster, desiredFollowers int32) (ctrl.Result, error) {
	current := r.GetStatefulSetReplicas(ctx, instance.Namespace, instance.Name+"-follower")
	if current < 0 {
		return intctrlutil.RequeueE(ctx, fmt.Errorf("could not read follower StatefulSet replicas"), "")
	}
	if current > desiredFollowers {
		retire := r.retireFollowers
		if retire == nil {
			retire = k8sutils.DetachAndResetRetiringFollowers
		}
		return r.retireBeforeDownscale(ctx, instance, retire, current, desiredFollowers)
	}
	return intctrlutil.Reconciled()
}

func (r *Reconciler) reconcileFollowerWorkload(ctx context.Context, instance *rcvb2.RedisCluster, desiredFollowers int32) (ctrl.Result, error) {
	if err := k8sutils.CreateRedisFollower(ctx, instance, r.K8sClient); err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	var err error
	if desiredFollowers != 0 {
		err = k8sutils.CreateRedisFollowerService(ctx, instance, r.K8sClient)
	} else {
		err = k8sutils.ReconcileRedisFollowerMetricsService(ctx, instance, r.K8sClient)
	}
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	if err := k8sutils.ReconcileRedisPodDisruptionBudget(ctx, instance, "follower", instance.Spec.RedisFollower.PodDisruptionBudget, r.K8sClient); err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	return intctrlutil.Reconciled()
}

func (r *Reconciler) reconcileInitializingStatus(ctx context.Context, instance *rcvb2.RedisCluster, role string) (ctrl.Result, error) {
	status := instance.Status
	ready := status.ReadyLeaderReplicas
	status.State = rcvb2.RedisClusterInitializing
	status.Reason = rcvb2.InitializingClusterLeaderReason
	if role == "follower" {
		ready = status.ReadyFollowerReplicas
		status.ReadyLeaderReplicas = instance.Spec.GetReplicaCounts("leader")
		status.Reason = rcvb2.InitializingClusterFollowerReason
	}
	if ready == instance.Spec.GetReplicaCounts(role) && (instance.Status.ReadyLeaderReplicas != 0 || instance.Status.ReadyFollowerReplicas != 0) {
		return intctrlutil.Reconciled()
	}
	return r.updateStatus(ctx, instance, status)
}

func (r *Reconciler) reconcileRolloutStatus(ctx context.Context, instance *rcvb2.RedisCluster) (ctrl.Result, error) {
	leaderSTSReady := r.IsStatefulSetReady(ctx, instance.Namespace, instance.Name+"-leader")
	followerSTSReady := r.IsStatefulSetReady(ctx, instance.Namespace, instance.Name+"-follower")
	if !leaderSTSReady || !followerSTSReady {
		reason := rcvb2.InitializingClusterFollowerReason
		if !leaderSTSReady {
			reason = rcvb2.InitializingClusterLeaderReason
		}
		result, err := r.updateStatus(ctx, instance, rcvb2.RedisClusterStatus{
			State:                 rcvb2.RedisClusterInitializing,
			Reason:                reason,
			ReadyLeaderReplicas:   r.getStatefulSetReadyReplicas(ctx, instance.Namespace, instance.Name+"-leader"),
			ReadyFollowerReplicas: r.getStatefulSetReadyReplicas(ctx, instance.Namespace, instance.Name+"-follower"),
		})
		if err != nil || !result.IsZero() {
			return result, err
		}
		return intctrlutil.RequeueAfter(ctx, 10*time.Second, "StatefulSet is not ready yet")
	}
	if instance.Status.State == rcvb2.RedisClusterInitializing || !readyCountsMatch(instance) {
		return r.updateStatus(ctx, instance, rcvb2.RedisClusterStatus{
			State:                 rcvb2.RedisClusterBootstrap,
			Reason:                rcvb2.BootstrapClusterReason,
			ReadyLeaderReplicas:   instance.Spec.GetReplicaCounts("leader"),
			ReadyFollowerReplicas: instance.Spec.GetReplicaCounts("follower"),
		})
	}
	return intctrlutil.Reconciled()
}

func readyCountsMatch(instance *rcvb2.RedisCluster) bool {
	return instance.Status.ReadyLeaderReplicas == instance.Spec.GetReplicaCounts("leader") &&
		instance.Status.ReadyFollowerReplicas == instance.Spec.GetReplicaCounts("follower")
}
