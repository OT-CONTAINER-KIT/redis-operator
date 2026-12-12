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
	"time"

	rcvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/rediscluster/v1beta2"
	intctrlutil "github.com/OT-CONTAINER-KIT/redis-operator/internal/controllerutil"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/monitoring"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func (r *Reconciler) reconcileHealth(ctx context.Context, instance *rcvb2.RedisCluster) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	followerReplicas := instance.Spec.GetReplicaCounts("follower")
	totalReplicas := instance.Spec.GetReplicaCounts("leader") + followerReplicas
	unhealthyNodeCount, err := k8sutils.UnhealthyNodesInCluster(ctx, r.K8sClient, instance)
	if err != nil {
		logger.Error(err, "failed to determine unhealthy node count in cluster")
	}
	if int(totalReplicas) > 1 && unhealthyNodeCount > 0 {
		return r.repairUnhealthyNodes(ctx, instance)
	}
	if followerReplicas > 0 {
		repaired, err := k8sutils.RepairStaleReplication(ctx, r.K8sClient, instance)
		if err != nil {
			logger.Error(err, "failed to repair stale replication links")
		}
		if repaired > 0 {
			return intctrlutil.RequeueAfter(ctx, time.Second*15, "repaired stale replication, rechecking")
		}
	}

	return r.reconcileEmptyMasters(ctx, instance, totalReplicas)
}

func (r *Reconciler) reconcileEmptyMasters(ctx context.Context, instance *rcvb2.RedisCluster, totalReplicas int32) (ctrl.Result, error) {
	nc, err := k8sutils.CheckRedisNodeCount(ctx, r.K8sClient, instance, "")
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to count Redis cluster nodes after repair")
	}
	if nc == totalReplicas {
		if err := k8sutils.CheckIfEmptyMasters(ctx, r.K8sClient, instance); err != nil {
			return intctrlutil.RequeueE(ctx, err, "failed to check for empty Redis cluster leaders")
		}
	}
	return intctrlutil.Reconciled()
}

func (r *Reconciler) repairUnhealthyNodes(ctx context.Context, instance *rcvb2.RedisCluster) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	monitoring.RedisClusterHealthy.WithLabelValues(instance.Namespace, instance.Name).Set(0)
	result, err := r.updateStatus(ctx, instance, rcvb2.RedisClusterStatus{
		State:                 rcvb2.RedisClusterFailed,
		Reason:                "RedisCluster has unhealthy nodes",
		ReadyLeaderReplicas:   instance.Spec.GetReplicaCounts("leader"),
		ReadyFollowerReplicas: instance.Spec.GetReplicaCounts("follower"),
	})
	if err != nil || !result.IsZero() {
		return result, err
	}
	logger.Info("Cluster has unhealthy nodes; attempting to repair disconnected nodes")
	if err := r.repairDisconnectedNodes(ctx, instance); err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to repair disconnected nodes")
	}
	return intctrlutil.RequeueAfter(ctx, 15*time.Second, "waiting for repaired peers to reconnect")
}

func (r *Reconciler) repairDisconnectedNodes(ctx context.Context, instance *rcvb2.RedisCluster) error {
	repair := r.repairNodes
	if repair == nil {
		repair = k8sutils.RepairDisconnectedNodes
	}
	return repair(ctx, r.K8sClient, instance)
}

func (r *Reconciler) checkClusterHealth(ctx context.Context, instance *rcvb2.RedisCluster) (bool, error) {
	if r.clusterHealthCheck != nil {
		return r.clusterHealthCheck(ctx, r.K8sClient, instance)
	}
	return k8sutils.CheckRedisClusterHealth(ctx, r.K8sClient, instance)
}

func (r *Reconciler) checkClusterReady(ctx context.Context, instance *rcvb2.RedisCluster) bool {
	if r.clusterReadyCheck != nil {
		return r.clusterReadyCheck(ctx, r.K8sClient, instance)
	}
	return k8sutils.RedisClusterStatusHealth(ctx, r.K8sClient, instance)
}

func (r *Reconciler) markReadyClusterFailed(ctx context.Context, instance *rcvb2.RedisCluster, reason string) (ctrl.Result, error) {
	monitoring.RedisClusterHealthy.WithLabelValues(instance.Namespace, instance.Name).Set(0)
	if instance.Status.State != rcvb2.RedisClusterReady {
		return intctrlutil.Reconciled()
	}
	result, err := r.updateStatus(ctx, instance, rcvb2.RedisClusterStatus{
		State:                 rcvb2.RedisClusterFailed,
		Reason:                reason,
		ReadyLeaderReplicas:   instance.Spec.GetReplicaCounts("leader"),
		ReadyFollowerReplicas: instance.Spec.GetReplicaCounts("follower"),
	})
	if err != nil || !result.IsZero() {
		return result, err
	}
	return intctrlutil.RequeueAfter(ctx, 10*time.Second, reason)
}

func (r *Reconciler) markFailedIfClusterUnhealthy(ctx context.Context, instance *rcvb2.RedisCluster) {
	if instance.Status.State != rcvb2.RedisClusterReady || !readyCountsMatch(instance) {
		return
	}
	healthy, err := r.checkClusterHealth(ctx, instance)
	if err != nil || healthy {
		return
	}
	if _, err := r.markReadyClusterFailed(ctx, instance, "RedisCluster health check failed"); err != nil {
		log.FromContext(ctx).Error(err, "Failed to update RedisCluster status after health check failure")
	}
}

func (r *Reconciler) reconcileReadyStatus(ctx context.Context, instance *rcvb2.RedisCluster) (ctrl.Result, error) {
	if !readyCountsMatch(instance) {
		return intctrlutil.Reconciled()
	}
	healthy, err := r.checkClusterHealth(ctx, instance)
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to check Redis cluster health")
	}
	if !healthy {
		return r.markReadyClusterFailed(ctx, instance, "RedisCluster health check failed")
	}
	if instance.Status.State == rcvb2.RedisClusterReady {
		monitoring.RedisClusterHealthy.WithLabelValues(instance.Namespace, instance.Name).Set(1)
		return intctrlutil.Reconciled()
	}
	if !r.checkClusterReady(ctx, instance) {
		monitoring.RedisClusterHealthy.WithLabelValues(instance.Namespace, instance.Name).Set(0)
		return intctrlutil.Reconciled()
	}
	monitoring.RedisClusterHealthy.WithLabelValues(instance.Namespace, instance.Name).Set(1)
	if err := r.applyDynamicConfig(ctx, instance); err != nil {
		log.FromContext(ctx).Error(err, "Failed to set dynamic config")
		return intctrlutil.RequeueE(ctx, err, "failed to set dynamic config")
	}
	return r.updateStatus(ctx, instance, rcvb2.RedisClusterStatus{
		State:                 rcvb2.RedisClusterReady,
		Reason:                rcvb2.ReadyClusterReason,
		ReadyLeaderReplicas:   instance.Spec.GetReplicaCounts("leader"),
		ReadyFollowerReplicas: instance.Spec.GetReplicaCounts("follower"),
	})
}
