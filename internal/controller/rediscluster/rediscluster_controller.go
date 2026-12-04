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
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/events"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/redis"
	intctrlutil "github.com/OT-CONTAINER-KIT/redis-operator/internal/controllerutil"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/monitoring"
	retry "github.com/avast/retry-go"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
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
	setDynamicConfig func(ctx context.Context, client kubernetes.Interface, cr *rcvb2.RedisCluster) error
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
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

	leaderReplicas := instance.Spec.GetReplicaCounts("leader")
	followerReplicas := instance.Spec.GetReplicaCounts("follower")
	totalReplicas := leaderReplicas + followerReplicas

	if err = k8sutils.AddFinalizer(ctx, instance, RedisClusterFinalizer, r.Client); err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to add finalizer")
	}

	// Check if the cluster is downscaled
	if leaderCount := r.GetStatefulSetReplicas(ctx, instance.Namespace, instance.Name+"-leader"); leaderReplicas < leaderCount {
		// Downscaling moves the slots of every removed shard to one of the
		// remaining leaders. With no leader left there is nowhere to move them,
		// so refuse instead of panicking on the round-robin modulo below.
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
			r.Recorder.Event(instance, corev1.EventTypeNormal, events.EventReasonRedisClusterDownscale, "Redis cluster is downscaling...")
			logger.Info("Redis cluster is downscaling...", "Current.LeaderReplicas", leaderCount, "Desired.LeaderReplicas", leaderReplicas)

			// Before resharding, ensure all remaining leader pods (the transfer targets) are masters.
			// After scale-out, a failover may have converted some leader pods to slaves, which causes
			// reshard to fail with "The specified node is not known or not a master".
			// We handle one failover per reconcile cycle and requeue — the loop will converge
			// over successive reconciliations until all target pods are masters.
			for i := int32(0); i < leaderReplicas; i++ {
				if !k8sutils.VerifyLeaderPod(ctx, r.K8sClient, instance, i) {
					logger.Info("Transfer target leader pod is not a master, initiating failover before scale-down", "Pod.Index", i)
					if err = k8sutils.ClusterFailover(ctx, r.K8sClient, instance, i); err != nil {
						logger.Error(err, "Failed to initiate cluster failover for transfer target")
						return intctrlutil.RequeueE(ctx, err, "")
					}
					return intctrlutil.RequeueAfter(ctx, time.Second*10, "Waiting for failover to complete before scale-down")
				}
			}

			for shardIdx := leaderCount - 1; shardIdx >= leaderReplicas; shardIdx-- {
				logger.Info("Remove the shard", "Shard.Index", shardIdx)
				//  Imp if the last index of leader sts is not leader make it then
				// check whether the redis is leader or not ?
				// if not true then make it leader pod
				if !k8sutils.VerifyLeaderPod(ctx, r.K8sClient, instance, shardIdx) {
					// lastLeaderPod is slaving right now Make it the master Pod
					// We have to bring a manual failover here to make it a leaderPod
					// clusterFailover should also include the clusterReplicate since we have to map the followers to new leader
					logger.Info("Cluster Failover is initiated", "Shard.Index", shardIdx)
					if err = k8sutils.ClusterFailover(ctx, r.K8sClient, instance, shardIdx); err != nil {
						logger.Error(err, "Failed to initiate cluster failover")
						return intctrlutil.RequeueE(ctx, err, "")
					}
				}
				// Step 1 Remove the Follower Node
				k8sutils.RemoveRedisFollowerNodesFromCluster(ctx, r.K8sClient, instance, shardIdx)
				monitoring.RedisClusterRemoveFollowerAttempt.WithLabelValues(instance.Namespace, instance.Name).Inc()
				// Step 2 Reshard the Cluster
				// We round robin over the remaining nodes to pick a node where to move the shard to.
				// This helps reduce the chance of overloading/OOMing the remaining nodes
				// and makes the subsequent rebalancing step more efficient.
				// TODO: consider doing the resharding in parallel
				shardMoveNodeIdx := shardIdx % leaderReplicas
				k8sutils.ReshardRedisCluster(ctx, r.K8sClient, instance, shardIdx, shardMoveNodeIdx, true)
				monitoring.RedisClusterReshardTotal.WithLabelValues(instance.Namespace, instance.Name).Inc()
			}
			// Step 3 Rebalance the cluster. With a single remaining leader there is
			// nothing to rebalance: all slots were already resharded to leader-0 and
			// the rebalance command targets leader-1, which is no longer part of the
			// cluster at this point.
			if leaderReplicas > 1 {
				logger.Info("Redis cluster is downscaled... Rebalancing the cluster")
				k8sutils.RebalanceRedisCluster(ctx, r.K8sClient, instance)
				logger.Info("Redis cluster is downscaled... Rebalancing the cluster is done")
				monitoring.RedisClusterRebalanceTotal.WithLabelValues(instance.Namespace, instance.Name).Inc()
			} else {
				logger.Info("Redis cluster is downscaled... Skipping rebalance for single-node cluster")
			}
			return intctrlutil.RequeueAfter(ctx, time.Second*10, "")
		} else {
			logger.Info("masterCount is not equal to leader statefulset replicas,skip downscale", "masterCount", masterCount, "leaderReplicas", leaderReplicas)
		}
	}

	// Mark the cluster status as initializing if there are no leader or follower nodes
	if (instance.Status.ReadyLeaderReplicas == 0 && instance.Status.ReadyFollowerReplicas == 0) ||
		instance.Status.ReadyLeaderReplicas != leaderReplicas {
		requeue, err := r.updateStatus(ctx, instance, rcvb2.RedisClusterStatus{
			State:                 rcvb2.RedisClusterInitializing,
			Reason:                rcvb2.InitializingClusterLeaderReason,
			ReadyLeaderReplicas:   instance.Status.ReadyLeaderReplicas,
			ReadyFollowerReplicas: instance.Status.ReadyFollowerReplicas,
		})
		if err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
		if requeue {
			return intctrlutil.Requeue()
		}
	}

	err = k8sutils.EnsureRedisClusterNodePortServices(ctx, instance, "leader", r.K8sClient)
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	err = k8sutils.CreateRedisLeader(ctx, instance, r.K8sClient)
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	if leaderReplicas != 0 {
		err = k8sutils.CreateRedisLeaderService(ctx, instance, r.K8sClient)
		if err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
	}

	err = k8sutils.ReconcileRedisPodDisruptionBudget(ctx, instance, "leader", instance.Spec.RedisLeader.PodDisruptionBudget, r.K8sClient)
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}

	if r.IsStatefulSetReady(ctx, instance.Namespace, instance.Name+"-leader") {
		// Mark the cluster status as initializing if there are no follower nodes
		if (instance.Status.ReadyLeaderReplicas == 0 && instance.Status.ReadyFollowerReplicas == 0) ||
			instance.Status.ReadyFollowerReplicas != followerReplicas {
			requeue, err := r.updateStatus(ctx, instance, rcvb2.RedisClusterStatus{
				State:                 rcvb2.RedisClusterInitializing,
				Reason:                rcvb2.InitializingClusterFollowerReason,
				ReadyLeaderReplicas:   leaderReplicas,
				ReadyFollowerReplicas: instance.Status.ReadyFollowerReplicas,
			})
			if err != nil {
				return intctrlutil.RequeueE(ctx, err, "")
			}
			if requeue {
				return intctrlutil.Requeue()
			}
		}
		err = k8sutils.EnsureRedisClusterNodePortServices(ctx, instance, "follower", r.K8sClient)
		if err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
		err = k8sutils.CreateRedisFollower(ctx, instance, r.K8sClient)
		if err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
		if followerReplicas != 0 {
			err = k8sutils.CreateRedisFollowerService(ctx, instance, r.K8sClient)
			if err != nil {
				return intctrlutil.RequeueE(ctx, err, "")
			}
		}
		err = k8sutils.ReconcileRedisPodDisruptionBudget(ctx, instance, "follower", instance.Spec.RedisFollower.PodDisruptionBudget, r.K8sClient)
		if err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
	}

	leaderSTSReady := r.IsStatefulSetReady(ctx, instance.Namespace, instance.Name+"-leader")
	followerSTSReady := r.IsStatefulSetReady(ctx, instance.Namespace, instance.Name+"-follower")
	if !leaderSTSReady || !followerSTSReady {
		// Sync the actual ready replica counts from the StatefulSets so the status
		// leaves Ready (and the reported counts drop) when pods go down after the
		// cluster became Ready.
		notReadyStatus := rcvb2.RedisClusterStatus{
			State:                 rcvb2.RedisClusterInitializing,
			Reason:                rcvb2.InitializingClusterFollowerReason,
			ReadyLeaderReplicas:   r.getStatefulSetReadyReplicas(ctx, instance.Namespace, instance.Name+"-leader"),
			ReadyFollowerReplicas: r.getStatefulSetReadyReplicas(ctx, instance.Namespace, instance.Name+"-follower"),
		}
		if !leaderSTSReady {
			notReadyStatus.Reason = rcvb2.InitializingClusterLeaderReason
		}
		requeue, err := r.updateStatus(ctx, instance, notReadyStatus)
		if err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
		if requeue {
			return intctrlutil.Requeue()
		}
		return intctrlutil.RequeueAfter(ctx, time.Second*10, "StatefulSet is not ready yet")
	}

	// Mark the cluster status as bootstrapping if all the leader and follower nodes are ready
	if instance.Status.ReadyLeaderReplicas != leaderReplicas || instance.Status.ReadyFollowerReplicas != followerReplicas {
		requeue, err := r.updateStatus(ctx, instance, rcvb2.RedisClusterStatus{
			State:                 rcvb2.RedisClusterBootstrap,
			Reason:                rcvb2.BootstrapClusterReason,
			ReadyLeaderReplicas:   leaderReplicas,
			ReadyFollowerReplicas: followerReplicas,
		})
		if err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
		if requeue {
			return intctrlutil.Requeue()
		}
	}

	// When the number of leader replicas is 1 (single-node cluster)
	if leaderReplicas == 1 {
		// Check if the Redis cluster has no unassigned slots (i.e., all slots are properly allocated)
		if slotsAssigned, err := r.Checker.CheckClusterSlotsAssigned(ctx, instance); err != nil {
			return intctrlutil.RequeueE(ctx, err, "failed to get cluster slots")
		} else {
			if !slotsAssigned {
				logger.Info("Start creating a single-node redis cluster")
				k8sutils.ExecuteRedisClusterCommand(ctx, r.K8sClient, instance)
			}
		}
	}

	nc, err := k8sutils.CheckRedisNodeCount(ctx, r.K8sClient, instance, "")
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to count Redis cluster nodes")
	}
	if nc != totalReplicas {
		logger.Info("Creating redis cluster by executing cluster creation commands")
		leaderCount, err := k8sutils.CheckRedisNodeCount(ctx, r.K8sClient, instance, "leader")
		if err != nil {
			return intctrlutil.RequeueE(ctx, err, "failed to count Redis cluster leaders")
		}
		if leaderCount != leaderReplicas {
			logger.Info("Not all leader are part of the cluster...", "Leaders.Count", leaderCount, "Instance.Size", leaderReplicas)
			if leaderCount < leaderReplicas {
				scaleUp, err := r.shouldScaleUpExistingCluster(ctx, instance, leaderCount)
				if err != nil {
					return intctrlutil.RequeueE(ctx, err, "failed to determine whether an existing cluster is being scaled up")
				}
				if scaleUp {
					// Scale up the cluster
					logger.Info("Scaling up existing cluster", "Current.Leaders", leaderCount, "Desired.Leaders", leaderReplicas)
					// Step 1 : Fix any open slots from previous interrupted operations
					if err := k8sutils.FixRedisCluster(ctx, r.K8sClient, instance); err != nil {
						logger.Error(err, "Failed to fix redis cluster slots, proceeding with scale-up")
					}
					// Step 2 : Add Redis Node
					if err := k8sutils.AddRedisNodeToCluster(ctx, r.K8sClient, instance); err != nil {
						return intctrlutil.RequeueE(ctx, err, "failed to add Redis cluster node")
					}
					monitoring.RedisClusterAddingNodeAttempt.WithLabelValues(instance.Namespace, instance.Name).Inc()

					return intctrlutil.RequeueAfter(ctx, 10*time.Second, "added node, waiting for cluster convergence before rebalancing")
				}
			}
			// The counts above are read from leader-0, so when that pod is the
			// orphan every check describes the orphan instead of the cluster, and
			// `--cluster create` can only fail with "Node ... is not empty" while
			// the rest of the cluster keeps serving. A pod that fell out of the
			// cluster is repaired whether the count is short (the pod is missing)
			// or long (its previous incarnation is still listed), so this runs on
			// both sides of the comparison.
			formed, repaired, err := k8sutils.RejoinStaleNodes(ctx, r.K8sClient, instance)
			if err != nil {
				logger.Error(err, "Failed to rejoin pods that fell out of the existing cluster")
				if r.Recorder != nil {
					r.Recorder.Event(instance, corev1.EventTypeWarning, events.RedisClusterRejoinFailed, err.Error())
				}
			}
			if repaired > 0 {
				return intctrlutil.RequeueAfter(ctx, 10*time.Second, "rejoined stale pod, waiting for cluster convergence")
			}
			if formed {
				// A complete cluster already exists, so creating another one
				// cannot succeed. Stay on this path (and log why) until the
				// orphaned pod is rejoined.
				return intctrlutil.RequeueAfter(ctx, time.Second*60, "existing cluster found, skipping cluster creation", "Current.Leaders", leaderCount, "Desired.Leaders", leaderReplicas)
			}
			if leaderCount < leaderReplicas {
				// No functioning cluster exists yet, create one from scratch.
				logger.Info("Creating cluster", "Current.Leaders", leaderCount, "Desired.Leaders", leaderReplicas)
				k8sutils.ExecuteRedisClusterCommand(ctx, r.K8sClient, instance)
			}
		} else {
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
				logger.Info("All leader are part of the cluster, adding follower/replicas", "Leaders.Count", leaderCount, "Instance.Size", leaderReplicas, "Follower.Replicas", followerReplicas)
				k8sutils.ExecuteRedisReplicationCommand(ctx, r.K8sClient, instance)
			} else {
				logger.Info("no follower/replicas configured, skipping replication configuration", "Leaders.Count", leaderCount, "Leader.Size", leaderReplicas, "Follower.Replicas", followerReplicas)
			}
		}
		return intctrlutil.RequeueAfter(ctx, time.Second*60, "Redis cluster count is not desired", "Current.Count", nc, "Desired.Count", totalReplicas)
	}

	logger.Info("Number of Redis nodes match desired")
	unhealthyNodeCount, err := k8sutils.UnhealthyNodesInCluster(ctx, r.K8sClient, instance)
	if err != nil {
		logger.Error(err, "failed to determine unhealthy node count in cluster")
	}
	if int(totalReplicas) > 1 && unhealthyNodeCount > 0 {
		requeue, err := r.updateStatus(ctx, instance, rcvb2.RedisClusterStatus{
			State:                 rcvb2.RedisClusterFailed,
			Reason:                "RedisCluster has unhealthy nodes",
			ReadyLeaderReplicas:   leaderReplicas,
			ReadyFollowerReplicas: followerReplicas,
		})
		if err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
		if requeue {
			return intctrlutil.Requeue()
		}

		logger.Info("Cluster has unhealthy nodes; attempting to repair disconnected nodes")
		// A pod recreated from a stale nodes.conf can keep a one-node cluster of
		// its own while the rest of the cluster keeps serving, and the topology
		// counts above are read from leader-0, so they do not show it. Reattach
		// such a pod before the generic repair, which cannot turn it into a
		// replica while it still claims slots and holds keys.
		if _, repaired, rejoinErr := k8sutils.RejoinStaleNodes(ctx, r.K8sClient, instance); rejoinErr != nil {
			logger.Error(rejoinErr, "failed to rejoin pods that fell out of the existing cluster")
		} else if repaired > 0 {
			return intctrlutil.RequeueAfter(ctx, 10*time.Second, "rejoined stale pod, waiting for cluster convergence")
		}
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
		// recheck if there's still a lot of unhealthy nodes after attempting to repair the masters
		unhealthyNodeCount, err = k8sutils.UnhealthyNodesInCluster(ctx, r.K8sClient, instance)
		if err != nil {
			return intctrlutil.RequeueE(ctx, err, "failed to determine unhealthy node count in cluster")
		}
		if int(totalReplicas) > 1 && unhealthyNodeCount >= int(totalReplicas)-1 {
			return intctrlutil.RequeueE(ctx, fmt.Errorf("cluster broken: %d/%d nodes unhealthy, manual intervention required", unhealthyNodeCount, totalReplicas), "")
		}
	}

	// Repair followers that are connected in gossip but have broken replication
	// (stale master IP after pod restart). This catches the case that
	// RepairDisconnectedNodes misses: the follower isn't "fail"/"disconnected"
	// but master_link_status is down. Because the broken link is invisible to
	// gossip, this check cannot be gated on the unhealthy-node count above; it
	// runs every reconcile and costs one CLUSTER NODES call on leader-0 plus
	// one INFO replication call per connected follower (in line with the other
	// per-reconcile checks in this loop, e.g. CheckRedisNodeCount).
	if followerReplicas > 0 {
		repaired, err := k8sutils.RepairStaleReplication(ctx, r.K8sClient, instance)
		if err != nil {
			logger.Error(err, "failed to repair stale replication links")
		}
		if repaired > 0 {
			return intctrlutil.RequeueAfter(ctx, time.Second*15, "repaired stale replication, rechecking")
		}
	}

	// Check If there is No Empty Master Node
	nc, err = k8sutils.CheckRedisNodeCount(ctx, r.K8sClient, instance, "")
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to count Redis cluster nodes after repair")
	}
	if nc == totalReplicas {
		if err := k8sutils.CheckIfEmptyMasters(ctx, r.K8sClient, instance); err != nil {
			return intctrlutil.RequeueE(ctx, err, "failed to check for empty Redis cluster leaders")
		}
	}

	// Mark the cluster status as ready if all the leader and follower nodes are ready
	// and the cluster is not already in Ready state (to avoid unnecessary status updates)
	if instance.Status.ReadyLeaderReplicas == leaderReplicas && instance.Status.ReadyFollowerReplicas == followerReplicas && instance.Status.State != rcvb2.RedisClusterReady {
		monitoring.RedisClusterHealthy.WithLabelValues(instance.Namespace, instance.Name).Set(0)
		if k8sutils.RedisClusterStatusHealth(ctx, r.K8sClient, instance) {
			monitoring.RedisClusterHealthy.WithLabelValues(instance.Namespace, instance.Name).Set(1)

			// Apply dynamic config before persisting the Ready status, so that a
			// failing CONFIG SET (e.g. an invalid setting) prevents the cluster
			// from being reported Ready with an unapplied configuration.
			if err = r.applyDynamicConfig(ctx, instance); err != nil {
				logger.Error(err, "Failed to set dynamic config")
				return intctrlutil.RequeueE(ctx, err, "failed to set dynamic config")
			}

			requeue, err := r.updateStatus(ctx, instance, rcvb2.RedisClusterStatus{
				State:                 rcvb2.RedisClusterReady,
				Reason:                rcvb2.ReadyClusterReason,
				ReadyLeaderReplicas:   leaderReplicas,
				ReadyFollowerReplicas: followerReplicas,
			})
			if err != nil {
				return intctrlutil.RequeueE(ctx, err, "")
			}
			if requeue {
				return intctrlutil.Requeue()
			}
		}
	}

	if err = r.reapplyDynamicConfigIfReady(ctx, instance); err != nil {
		logger.Error(err, "Failed to set dynamic config")
		return intctrlutil.RequeueE(ctx, err, "failed to set dynamic config")
	}

	for _, fakeRole := range []string{"leader", "follower"} {
		labels := common.GetRedisLabels(instance.GetName()+"-"+fakeRole, common.SetupTypeCluster, fakeRole, instance.GetLabels())
		if err = r.Healer.UpdateRedisRoleLabel(ctx, instance.GetNamespace(), labels, instance.Spec.KubernetesConfig.ExistingPasswordSecret, instance.Spec.TLS, ""); err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
	}

	return intctrlutil.RequeueAfter(ctx, time.Second*10, "")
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
	if leaderCount == 0 {
		return false, nil
	}
	return r.Checker.CheckClusterSlotsAssigned(ctx, instance)
}

func (r *Reconciler) updateStatus(ctx context.Context, rc *rcvb2.RedisCluster, status rcvb2.RedisClusterStatus) (requeue bool, err error) {
	if reflect.DeepEqual(rc.Status, status) {
		return false, nil
	}
	copy := rc.DeepCopy()
	copy.Spec = rcvb2.RedisClusterSpec{}
	copy.Status = status
	err = common.UpdateStatus(ctx, r.Client, copy)
	if err != nil && apierrors.IsConflict(err) {
		log.FromContext(ctx).Info("conflict detected, reloading instance and retrying status update")
		namespacedName := client.ObjectKey{
			Namespace: rc.Namespace,
			Name:      rc.Name,
		}
		if err := r.Get(ctx, namespacedName, rc); err != nil {
			return true, err
		}
		copy = rc.DeepCopy()
		copy.Spec = rcvb2.RedisClusterSpec{}
		copy.Status = status
		return true, common.UpdateStatus(ctx, r.Client, copy)
	}
	return false, nil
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

// SetupWithManager sets up the controller with the Manager.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager, opts controller.Options) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&rcvb2.RedisCluster{}).
		Owns(&appsv1.StatefulSet{}).
		WithOptions(opts).
		Complete(r)
}
