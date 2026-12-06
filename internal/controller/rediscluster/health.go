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
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/monitoring"
	retry "github.com/avast/retry-go"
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
		result, err := r.repairUnhealthyNodes(ctx, instance, totalReplicas)
		if err != nil || !result.IsZero() {
			return result, err
		}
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

func (r *Reconciler) repairUnhealthyNodes(ctx context.Context, instance *rcvb2.RedisCluster, totalReplicas int32) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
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
	if err = k8sutils.RepairDisconnectedNodes(ctx, r.K8sClient, instance); err != nil {
		logger.Error(err, "failed to repair disconnected nodes")
	}

	err = retry.Do(func() error {
		nc, nErr := k8sutils.UnhealthyNodesInCluster(ctx, r.K8sClient, instance)
		if nErr != nil {
			return nErr
		}
		if nc == 0 {
			return nil
		}
		return fmt.Errorf("%d unhealthy nodes", nc)
	}, retry.Attempts(3), retry.Delay(time.Second*5))

	if err == nil {
		logger.Info("Repair successful, no unhealthy nodes left")
		return intctrlutil.RequeueAfter(ctx, time.Second*30, "no unhealthy nodes found after repair")
	}
	unhealthyNodeCount, err := k8sutils.UnhealthyNodesInCluster(ctx, r.K8sClient, instance)
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to determine unhealthy node count in cluster")
	}
	if unhealthyNodeCount >= int(totalReplicas)-1 {
		return intctrlutil.RequeueE(ctx, fmt.Errorf("cluster broken: %d/%d nodes unhealthy, manual intervention required", unhealthyNodeCount, totalReplicas), "")
	}
	return intctrlutil.Reconciled()
}

func (r *Reconciler) reconcileReadyStatus(ctx context.Context, instance *rcvb2.RedisCluster) (ctrl.Result, error) {
	if !readyCountsMatch(instance) || instance.Status.State == rcvb2.RedisClusterReady {
		return intctrlutil.Reconciled()
	}
	monitoring.RedisClusterHealthy.WithLabelValues(instance.Namespace, instance.Name).Set(0)
	if !k8sutils.RedisClusterStatusHealth(ctx, r.K8sClient, instance) {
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
