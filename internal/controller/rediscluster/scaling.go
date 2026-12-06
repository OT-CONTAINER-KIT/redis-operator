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
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/events"
	intctrlutil "github.com/OT-CONTAINER-KIT/redis-operator/internal/controllerutil"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/monitoring"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func (r *Reconciler) reconcileClusterSize(ctx context.Context, instance *rcvb2.RedisCluster) (ctrl.Result, error) {
	leaderReplicas := instance.Spec.GetReplicaCounts("leader")
	leaderCount := r.GetStatefulSetReplicas(ctx, instance.Namespace, instance.Name+"-leader")
	if leaderCount <= leaderReplicas {
		return r.reconcileCluster(ctx, instance)
	}
	logger := log.FromContext(ctx)
	if leaderReplicas < 1 {
		msg := fmt.Sprintf("Refusing to downscale Redis cluster from %d to %d leaders: at least one leader is required to take over the slots of the removed shards", leaderCount, leaderReplicas)
		logger.Info("Refusing to downscale Redis cluster without a remaining leader", "Current.LeaderReplicas", leaderCount, "Desired.LeaderReplicas", leaderReplicas)
		r.Recorder.Event(instance, corev1.EventTypeWarning, events.EventReasonRedisClusterDownscale, msg)
		return intctrlutil.Reconciled()
	}
	if !r.IsStatefulSetReady(ctx, instance.Namespace, instance.Name+"-leader") || !r.IsStatefulSetReady(ctx, instance.Namespace, instance.Name+"-follower") {
		return intctrlutil.Reconciled()
	}
	masterCount, err := k8sutils.CheckRedisNodeCount(ctx, r.K8sClient, instance, "leader")
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to count Redis cluster leaders before downscaling")
	}

	if masterCount == leaderCount {
		return r.downscale(ctx, instance, leaderCount, leaderReplicas)
	}
	logger.Info("masterCount is not equal to leader statefulset replicas,skip downscale", "masterCount", masterCount, "leaderReplicas", leaderReplicas)
	return r.reconcileCluster(ctx, instance)
}

func (r *Reconciler) downscale(ctx context.Context, instance *rcvb2.RedisCluster, leaderCount, leaderReplicas int32) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	r.Recorder.Event(instance, corev1.EventTypeNormal, events.EventReasonRedisClusterDownscale, "Redis cluster is downscaling...")
	logger.Info("Redis cluster is downscaling...", "Current.LeaderReplicas", leaderCount, "Desired.LeaderReplicas", leaderReplicas)
	for i := int32(0); i < leaderReplicas; i++ {
		if k8sutils.VerifyLeaderPod(ctx, r.K8sClient, instance, i) {
			continue
		}
		logger.Info("Transfer target leader pod is not a master, initiating failover before scale-down", "Pod.Index", i)
		if err := k8sutils.ClusterFailover(ctx, r.K8sClient, instance, i); err != nil {
			logger.Error(err, "Failed to initiate cluster failover for transfer target")
			return intctrlutil.RequeueE(ctx, err, "")
		}
		return intctrlutil.RequeueAfter(ctx, 10*time.Second, "Waiting for failover to complete before scale-down")
	}
	for shardIdx := leaderCount - 1; shardIdx >= leaderReplicas; shardIdx-- {
		if err := r.removeShard(ctx, instance, shardIdx, shardIdx%leaderReplicas); err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
	}
	if leaderReplicas > 1 {
		logger.Info("Redis cluster is downscaled... Rebalancing the cluster")
		k8sutils.RebalanceRedisCluster(ctx, r.K8sClient, instance)
		logger.Info("Redis cluster is downscaled... Rebalancing the cluster is done")
		monitoring.RedisClusterRebalanceTotal.WithLabelValues(instance.Namespace, instance.Name).Inc()
	} else {
		logger.Info("Redis cluster is downscaled... Skipping rebalance for single-node cluster")
	}
	return intctrlutil.RequeueAfter(ctx, time.Second*10, "")
}

func (r *Reconciler) removeShard(ctx context.Context, instance *rcvb2.RedisCluster, shardIdx, targetIdx int32) error {
	logger := log.FromContext(ctx)
	logger.Info("Remove the shard", "Shard.Index", shardIdx)
	if !k8sutils.VerifyLeaderPod(ctx, r.K8sClient, instance, shardIdx) {
		logger.Info("Cluster Failover is initiated", "Shard.Index", shardIdx)
		if err := k8sutils.ClusterFailover(ctx, r.K8sClient, instance, shardIdx); err != nil {
			logger.Error(err, "Failed to initiate cluster failover")
			return err
		}
	}
	k8sutils.RemoveRedisFollowerNodesFromCluster(ctx, r.K8sClient, instance, shardIdx)
	monitoring.RedisClusterRemoveFollowerAttempt.WithLabelValues(instance.Namespace, instance.Name).Inc()
	k8sutils.ReshardRedisCluster(ctx, r.K8sClient, instance, shardIdx, targetIdx, true)
	monitoring.RedisClusterReshardTotal.WithLabelValues(instance.Namespace, instance.Name).Inc()
	return nil
}

func (r *Reconciler) bootstrapCluster(ctx context.Context, instance *rcvb2.RedisCluster) (ctrl.Result, error) {
	if err := k8sutils.ExecuteRedisClusterCommand(ctx, r.K8sClient, instance); err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to bootstrap Redis cluster")
	}
	return intctrlutil.RequeueAfter(ctx, 10*time.Second, "waiting for Redis cluster bootstrap to converge")
}

func (r *Reconciler) reconcileMembership(ctx context.Context, instance *rcvb2.RedisCluster) (ctrl.Result, error) {
	leaderReplicas := instance.Spec.GetReplicaCounts("leader")
	if leaderReplicas == 1 {
		formed, err := r.clusterHasFullSlotCoverage(ctx, instance)
		if err != nil {
			return intctrlutil.RequeueE(ctx, err, "failed to determine whether to bootstrap Redis cluster")
		}
		if !formed {
			return r.bootstrapCluster(ctx, instance)
		}
	}
	nc, err := k8sutils.CheckRedisNodeCount(ctx, r.K8sClient, instance, "")
	if err != nil {
		return r.retryMembershipRead(ctx, instance, err)
	}
	totalReplicas := leaderReplicas + instance.Spec.GetReplicaCounts("follower")
	if nc == totalReplicas {
		log.FromContext(ctx).Info("Number of Redis nodes match desired")
		return intctrlutil.Reconciled()
	}
	log.FromContext(ctx).Info("Reconciling Redis cluster membership", "Current.Count", nc, "Desired.Count", totalReplicas)
	leaderCount, err := k8sutils.CheckRedisNodeCount(ctx, r.K8sClient, instance, "leader")
	if err != nil {
		return r.retryMembershipRead(ctx, instance, err)
	}
	var result ctrl.Result
	if leaderCount != leaderReplicas {
		result, err = r.reconcileLeaderMembership(ctx, instance, leaderCount, leaderReplicas)
	} else {
		result, err = r.reconcileFollowerMembership(ctx, instance, leaderCount)
	}
	if err != nil || !result.IsZero() {
		return result, err
	}
	return intctrlutil.RequeueAfter(ctx, 60*time.Second, "Redis cluster count is not desired", "Current.Count", nc, "Desired.Count", totalReplicas)
}

func (r *Reconciler) reconcileLeaderMembership(ctx context.Context, instance *rcvb2.RedisCluster, leaderCount, leaderReplicas int32) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("Not all leader are part of the cluster...", "Leaders.Count", leaderCount, "Instance.Size", leaderReplicas)
	if leaderCount >= leaderReplicas {
		return intctrlutil.Reconciled()
	}
	scaleUp, err := r.shouldScaleUpExistingCluster(ctx, instance, leaderCount)
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to determine whether an existing cluster is being scaled up")
	}
	if !scaleUp {
		return r.recoverOrBootstrap(ctx, instance)
	}
	logger.Info("Scaling up existing cluster", "Current.Leaders", leaderCount, "Desired.Leaders", leaderReplicas)
	if err := k8sutils.FixRedisCluster(ctx, r.K8sClient, instance); err != nil {
		logger.Error(err, "Failed to fix redis cluster slots, proceeding with scale-up")
	}
	if err := k8sutils.AddRedisNodeToCluster(ctx, r.K8sClient, instance); err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to add Redis cluster node")
	}
	monitoring.RedisClusterAddingNodeAttempt.WithLabelValues(instance.Namespace, instance.Name).Inc()
	return intctrlutil.RequeueAfter(ctx, 10*time.Second, "added node, waiting for cluster convergence before rebalancing")
}

func (r *Reconciler) retryMembershipRead(ctx context.Context, instance *rcvb2.RedisCluster, readErr error) (ctrl.Result, error) {
	if instance.Spec.GetReplicaCounts("leader") > 1 {
		if err := r.repairDisconnectedNodes(ctx, instance); err != nil {
			log.FromContext(ctx).Error(err, "Failed to repair from other pods after membership read failed")
		}
	}
	return intctrlutil.RequeueE(ctx, readErr, "failed to read Redis cluster membership")
}

func (r *Reconciler) recoverOrBootstrap(ctx context.Context, instance *rcvb2.RedisCluster) (ctrl.Result, error) {
	probe := r.probeTopology
	if probe == nil {
		probe = k8sutils.ProbeExistingClusterTopology
	}
	remembered, err := probe(ctx, r.K8sClient, instance)
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "could not confirm leaders are fresh before bootstrap")
	}
	if !remembered {
		return r.bootstrapCluster(ctx, instance)
	}
	log.FromContext(ctx).Info("Found existing Redis cluster topology, repairing disconnected nodes")
	if err := r.repairDisconnectedNodes(ctx, instance); err != nil {
		log.FromContext(ctx).Error(err, "Failed to repair disconnected nodes")
	}
	return intctrlutil.RequeueAfter(ctx, 15*time.Second, "waiting for Redis cluster membership to converge")
}

func (r *Reconciler) reconcileFollowerMembership(ctx context.Context, instance *rcvb2.RedisCluster, leaderCount int32) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	followerReplicas := instance.Spec.GetReplicaCounts("follower")
	stable, err := k8sutils.ClusterStableNoOpenSlots(ctx, r.K8sClient, instance)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !stable {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	empty, err := k8sutils.ClusterHasEmptyMasters(ctx, r.K8sClient, instance)
	if err != nil {
		return ctrl.Result{}, err
	}
	if empty {
		k8sutils.RebalanceRedisClusterEmptyMasters(ctx, r.K8sClient, instance)
	}

	if followerReplicas > 0 {
		logger.Info("All leader are part of the cluster, adding follower/replicas", "Leaders.Count", leaderCount, "Instance.Size", leaderCount, "Follower.Replicas", followerReplicas)
		k8sutils.ExecuteRedisReplicationCommand(ctx, r.K8sClient, instance)
	} else {
		logger.Info("no follower/replicas configured, skipping replication configuration", "Leaders.Count", leaderCount, "Leader.Size", leaderCount, "Follower.Replicas", followerReplicas)
	}
	return intctrlutil.Reconciled()
}
