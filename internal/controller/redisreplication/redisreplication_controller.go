package redisreplication

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/configmap"
	redishealer "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/redis"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/service"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/statefulset"
	intctrlutil "github.com/OT-CONTAINER-KIT/redis-operator/internal/controllerutil"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/envs"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/monitoring"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	RedisReplicationFinalizer = "redisReplicationFinalizer"
	masterGroupName           = "mymaster"
)

// Reconciler reconciles a RedisReplication object
type Reconciler struct {
	client.Client
	k8sutils.StatefulSet
	Healer                     redishealer.Healer
	Checker                    redishealer.Checker
	K8sClient                  kubernetes.Interface
	RedisReplicationTopology   func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication) (k8sutils.RedisReplicationTopology, error)
	RedisReplicationRealMaster func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string
	CreateRedisReplicationLink func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string, string) error
	ConfigureSentinel          func(context.Context, *rrvb2.RedisReplication, string) error
	SentinelMonitoredMaster    func(context.Context, *rrvb2.RedisReplication, []string) (string, error)
	SentinelFailoverInProgress func(context.Context, *rrvb2.RedisReplication) (bool, error)
	// SentinelCanDecide reports whether a quorum of the linked Sentinels is
	// configured, so that Sentinel can elect the master by itself.
	SentinelCanDecide             func(context.Context, *rrvb2.RedisReplication) (bool, error)
	RedisReplicationBestMaster    func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string
	PromoteRedisReplicationMaster func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, string) error
	Now                           func() time.Time

	// emptyMasterSince records, per RedisReplication, since when the operator
	// refuses to replicate from an empty master and waits for Sentinel.
	emptyMasterSince sync.Map
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	instance := &rrvb2.RedisReplication{}

	err := r.Get(ctx, req.NamespacedName, instance)
	if err != nil {
		return intctrlutil.RequeueECheck(ctx, err, "failed to get RedisReplication instance")
	}

	if k8sutils.IsDeleted(instance) {
		if err := k8sutils.HandleRedisReplicationFinalizer(ctx, r.Client, instance, RedisReplicationFinalizer); err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
		return intctrlutil.Reconciled()
	}

	if common.ShouldSkipReconcile(ctx, instance) {
		return intctrlutil.Reconciled()
	}

	reconcilers := []reconciler{
		{typ: "finalizer", rec: r.reconcileFinalizer},
		{typ: "resources", rec: r.reconcileResources},
		{typ: "redis", rec: r.reconcileRedis},
		{typ: "status", rec: r.reconcileStatus},
	}

	for _, reconciler := range reconcilers {
		result, err := reconciler.rec(ctx, instance)
		if err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
		if result.Requeue {
			return result, nil
		}
	}

	return intctrlutil.RequeueAfter(ctx, time.Second*30, "")
}

// UpdateRedisReplicationMaster records masterNode as the master of the
// replication. An empty masterNode means no master was identified in this
// reconcile, which the RedisReplicationHasMaster gauge reports either way.
//
// Whether the recorded master is then cleared depends on why none was
// identified. masterAbsent says every pod was observed and none of them is a
// master: that is conclusive, and a recorded master that is provably not the
// master must not feed the bootstrap election or the sentinel controller's
// fallback, so it is cleared. Anything else - pods that could not be probed, or
// masters that could not be told apart - is not evidence that the recorded
// master changed, so the last known master is kept for those fallbacks.
func (r *Reconciler) UpdateRedisReplicationMaster(ctx context.Context, instance *rrvb2.RedisReplication, masterNode string, masterAbsent bool) error {
	if masterNode == "" {
		monitoring.RedisReplicationHasMaster.WithLabelValues(instance.Namespace, instance.Name).Set(0)
	} else {
		monitoring.RedisReplicationHasMaster.WithLabelValues(instance.Namespace, instance.Name).Set(1)
	}

	if masterNode == "" && instance.Status.MasterNode != "" {
		if masterAbsent {
			log.FromContext(ctx).Info("Every pod answered and none is a master, clearing the recorded master node",
				"statusMasterNode", instance.Status.MasterNode)
		} else {
			log.FromContext(ctx).Info("No master identified in a partial or ambiguous view, keeping the last known master node",
				"statusMasterNode", instance.Status.MasterNode)
			masterNode = instance.Status.MasterNode
		}
	}

	connectionInfo := instance.GetConnectionInfo(envs.GetServiceDNSDomain())

	if instance.Status.MasterNode == masterNode && connectionInfoEqual(instance.Status.ConnectionInfo, connectionInfo) {
		return nil
	}

	if instance.Status.MasterNode != masterNode {
		monitoring.RedisReplicationMasterRoleChangesTotal.WithLabelValues(instance.Namespace, instance.Name).Inc()
		logger := log.FromContext(ctx)
		logger.Info("Updating master node",
			"previous", instance.Status.MasterNode,
			"new", masterNode)
	}
	return r.updateStatus(ctx, instance, rrvb2.RedisReplicationStatus{
		MasterNode:     masterNode,
		ConnectionInfo: connectionInfo,
	})
}

func connectionInfoEqual(a, b *rrvb2.ConnectionInfo) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Host == b.Host && a.Port == b.Port && a.MasterName == b.MasterName
}

func (r *Reconciler) redisReplicationTopology(ctx context.Context, instance *rrvb2.RedisReplication) (k8sutils.RedisReplicationTopology, error) {
	if r.RedisReplicationTopology != nil {
		return r.RedisReplicationTopology(ctx, r.K8sClient, instance)
	}
	return k8sutils.GetRedisReplicationTopology(ctx, r.K8sClient, instance)
}

func (r *Reconciler) redisReplicationRealMaster(ctx context.Context, instance *rrvb2.RedisReplication, masterPods []string) string {
	if r.RedisReplicationRealMaster != nil {
		return r.RedisReplicationRealMaster(ctx, r.K8sClient, instance, masterPods)
	}
	return k8sutils.GetRedisReplicationRealMaster(ctx, r.K8sClient, instance, masterPods)
}

func (r *Reconciler) ensureMasterHoldsData(ctx context.Context, instance *rrvb2.RedisReplication, pods []string, realMaster string) error {
	if r.Checker == nil {
		return fmt.Errorf("no checker configured, cannot verify that master %s holds data", realMaster)
	}
	keyCounts := r.Checker.GetReplicationKeyCounts(ctx, instance, pods)
	masterKeys, ok := keyCounts[realMaster]
	if !ok {
		return fmt.Errorf("key count of master %s could not be read", realMaster)
	}
	if masterKeys > 0 {
		return nil
	}
	var podsHoldingData, podsUnknown []string
	for _, pod := range pods {
		if pod == realMaster {
			continue
		}
		keys, ok := keyCounts[pod]
		switch {
		case !ok:
			podsUnknown = append(podsUnknown, pod)
		case keys > 0:
			podsHoldingData = append(podsHoldingData, pod)
		}
	}
	if len(podsHoldingData) == 0 && len(podsUnknown) == 0 {
		return nil
	}
	return &emptyMasterError{master: realMaster, holdingData: podsHoldingData, unknown: podsUnknown}
}

// emptyMasterError is returned when the master holds no keys while other pods
// hold data: replicating from it would wipe them.
type emptyMasterError struct {
	master      string
	holdingData []string
	unknown     []string
}

func (e *emptyMasterError) Error() string {
	return fmt.Sprintf("master %s holds no keys while pods %v hold data and %v could not be probed, refusing to replicate from it; "+
		"to recover, run REPLICAOF NO ONE on a pod that holds data, then REPLICAOF <its address> 6379 on %s, and the operator will attach the rest",
		e.master, e.holdingData, e.unknown, e.master)
}

// sentinelFailoverGrace is how long the operator leaves configured Sentinels
// to fail over away from an empty master: the default down-after-milliseconds
// (30 s) plus the default failover-timeout (180 s).
const sentinelFailoverGrace = 210 * time.Second

// linkOrPromote creates the replication link to realMaster. When realMaster
// is empty while other pods hold data, it promotes the best data-holding pod
// instead, provided that every key count is known and Sentinel cannot elect a
// master by itself: no linked Sentinel, Sentinels without state (#1938), or
// configured Sentinels that did not fail over within sentinelFailoverGrace.
func (r *Reconciler) linkOrPromote(ctx context.Context, instance *rrvb2.RedisReplication, linkPods, allPods []string, realMaster string) error {
	key := instance.Namespace + "/" + instance.Name
	err := r.createRedisReplicationLink(ctx, instance, linkPods, realMaster)
	var empty *emptyMasterError
	if !errors.As(err, &empty) {
		r.emptyMasterSince.Delete(key)
		return err
	}
	if len(empty.unknown) > 0 || len(empty.holdingData) == 0 {
		return err
	}
	canDecide, cerr := r.sentinelCanDecide(ctx, instance)
	if cerr != nil {
		log.FromContext(ctx).Error(cerr, "Could not ask sentinel whether it can elect a master, not promoting")
		return err
	}
	if canDecide {
		since, _ := r.emptyMasterSince.LoadOrStore(key, r.now())
		if waited := r.now().Sub(since.(time.Time)); waited < sentinelFailoverGrace {
			log.FromContext(ctx).Info("Empty master while replicas hold data, waiting for sentinel to fail over",
				"master", realMaster, "holdingData", empty.holdingData, "waited", waited.String())
			return err
		}
	}
	best := r.redisReplicationBestMaster(ctx, instance, empty.holdingData)
	if best == "" {
		return err
	}
	log.FromContext(ctx).Info("Empty master while replicas hold data and sentinel cannot elect a master, promoting a data-holding pod",
		"emptyMaster", realMaster, "promoted", best, "holdingData", empty.holdingData)
	if err := r.promoteRedisReplicationMaster(ctx, instance, best); err != nil {
		return fmt.Errorf("promote %s: %w", best, err)
	}
	r.emptyMasterSince.Delete(key)
	return r.createRedisReplicationLink(ctx, instance, allPods, best)
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Reconciler) redisReplicationBestMaster(ctx context.Context, instance *rrvb2.RedisReplication, pods []string) string {
	if r.RedisReplicationBestMaster != nil {
		return r.RedisReplicationBestMaster(ctx, r.K8sClient, instance, pods)
	}
	return k8sutils.GetRedisReplicationBestMaster(ctx, r.K8sClient, instance, pods)
}

func (r *Reconciler) promoteRedisReplicationMaster(ctx context.Context, instance *rrvb2.RedisReplication, pod string) error {
	if r.PromoteRedisReplicationMaster != nil {
		return r.PromoteRedisReplicationMaster(ctx, r.K8sClient, instance, pod)
	}
	return k8sutils.PromoteRedisReplicationMaster(ctx, r.K8sClient, instance, pod)
}

func (r *Reconciler) createRedisReplicationLink(ctx context.Context, instance *rrvb2.RedisReplication, pods []string, realMaster string) error {
	if err := r.ensureMasterHoldsData(ctx, instance, pods, realMaster); err != nil {
		return err
	}
	if r.CreateRedisReplicationLink != nil {
		return r.CreateRedisReplicationLink(ctx, r.K8sClient, instance, pods, realMaster)
	}
	return k8sutils.CreateMasterSlaveReplication(ctx, r.K8sClient, instance, pods, realMaster)
}

func (r *Reconciler) configureReplicationSentinel(ctx context.Context, instance *rrvb2.RedisReplication, masterPodName string) error {
	if r.ConfigureSentinel != nil {
		return r.ConfigureSentinel(ctx, instance, masterPodName)
	}
	return r.configureSentinel(ctx, instance, masterPodName)
}

// Read PR description for context: https://github.com/OT-CONTAINER-KIT/redis-operator/pull/1843
func (r *Reconciler) observedRedisReplicationMaster(ctx context.Context, instance *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology) (string, bool) {
	switch len(topology.Masters) {
	case 0:
		return "", false
	case 1:
		candidate := topology.Masters[0]
		if topology.Complete() {
			return candidate, true
		}
		if r.redisReplicationRealMaster(ctx, instance, topology.Masters) == candidate {
			return candidate, true
		}
		if instance.EnableSentinel() {
			monitored, err := r.sentinelMonitoredMaster(ctx, instance, topology.Masters)
			if err != nil {
				log.FromContext(ctx).Error(err, "Not trusting the only observed master: the topology is incomplete, the pod has no attached replicas and sentinel could not be asked",
					"candidate", candidate,
					"unobservedPods", topology.Unobserved)
				return "", false
			}
			if monitored == candidate {
				return candidate, true
			}
			log.FromContext(ctx).Info("Not trusting the only observed master: the topology is incomplete, the pod has no attached replicas and sentinel does not report it as master",
				"candidate", candidate,
				"statusMasterNode", instance.Status.MasterNode,
				"unobservedPods", topology.Unobserved)
			return "", false
		}
		if candidate == instance.Status.MasterNode {
			return candidate, true
		}
		log.FromContext(ctx).Info("Not trusting the only observed master: the topology is incomplete, the pod has no attached replicas and it is not the recorded master",
			"candidate", candidate,
			"statusMasterNode", instance.Status.MasterNode,
			"unobservedPods", topology.Unobserved)
		return "", false
	default:
		// Several pods report role:master. Right after a Sentinel failover the
		// promoted pod has no replica yet, while the old master may still report
		// role:master with replicas attached, so "the master with attached
		// replicas" would undo the failover. Follow a Sentinel quorum first.
		monitored, err := r.sentinelMonitoredMaster(ctx, instance, topology.Masters)
		if err != nil {
			log.FromContext(ctx).Error(err, "Could not ask sentinel which of the observed masters it monitors",
				"masters", topology.Masters)
		} else if monitored != "" {
			log.FromContext(ctx).Info("Several masters observed, using the master monitored by a sentinel quorum",
				"master", monitored, "masters", topology.Masters)
			return monitored, true
		}
		realMaster := r.redisReplicationRealMaster(ctx, instance, topology.Masters)
		return realMaster, realMaster != ""
	}
}

type reconciler struct {
	typ string
	rec func(ctx context.Context, instance *rrvb2.RedisReplication) (ctrl.Result, error)
}

func (r *Reconciler) reconcileFinalizer(ctx context.Context, instance *rrvb2.RedisReplication) (ctrl.Result, error) {
	if k8sutils.IsDeleted(instance) {
		if err := k8sutils.HandleRedisReplicationFinalizer(ctx, r.Client, instance, RedisReplicationFinalizer); err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
		return intctrlutil.Reconciled()
	}
	if err := k8sutils.AddFinalizer(ctx, instance, RedisReplicationFinalizer, r.Client); err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	return intctrlutil.Reconciled()
}

func (r *Reconciler) reconcileResources(ctx context.Context, instance *rrvb2.RedisReplication) (ctrl.Result, error) {
	if err := k8sutils.CreateReplicationRedis(ctx, instance, r.K8sClient, r.Client); err != nil {
		return intctrlutil.RequeueAfter(ctx, time.Second*60, "")
	}
	if err := k8sutils.CreateReplicationService(ctx, instance, r.K8sClient); err != nil {
		return intctrlutil.RequeueAfter(ctx, time.Second*60, "")
	}
	if err := k8sutils.ReconcileReplicationPodDisruptionBudget(ctx, instance, instance.Spec.PodDisruptionBudget, r.K8sClient); err != nil {
		return intctrlutil.RequeueAfter(ctx, time.Second*60, "")
	}
	if instance.EnableSentinel() {
		svc := newSentinelService(instance)
		_, err := service.Reconcile(ctx, r.Client, svc, instance)
		if err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
		// The Sentinel pods mount this ConfigMap, so it must exist before them.
		if instance.Spec.TLS != nil {
			if _, err := configmap.Reconcile(ctx, r.Client, newSentinelTLSConfigMap(instance), instance); err != nil {
				return intctrlutil.RequeueE(ctx, err, "")
			}
		}
		sts := newSentinelStatefulSet(instance, svc.Name)
		_, err = statefulset.Reconcile(ctx, r.Client, sts, instance)
		if err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
	}
	return intctrlutil.Reconciled()
}

func (r *Reconciler) configureSentinel(ctx context.Context, inst *rrvb2.RedisReplication, masterPodName string) error {
	if masterPodName == "" {
		return nil
	}
	masterPod, err := r.K8sClient.CoreV1().Pods(inst.Namespace).Get(ctx, masterPodName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get master pod: %w", err)
	}
	var monitorAddr string
	if inst.Spec.Sentinel.ResolveHostnames == "yes" {
		monitorAddr = replicationPodHostname(inst, masterPodName)
	} else {
		monitorAddr = masterPod.Status.PodIP
	}

	if monitorAddr == "" {
		return fmt.Errorf("master pod IP not ready")
	}

	masterPassword, err := r.masterPassword(ctx, inst)
	if err != nil {
		return fmt.Errorf("get master password secret: %w", err)
	}

	sentinelPods, err := r.getSentinelPods(ctx, inst)
	if err != nil {
		return fmt.Errorf("get sentinel pods: %w", err)
	}

	if len(sentinelPods.Items) == 0 {
		return nil
	}

	redisClient := redis.NewClient()
	for _, pod := range sentinelPods.Items {
		if err := r.configureSentinelPod(ctx, redisClient, inst, pod, monitorAddr, masterPassword); err != nil {
			log.FromContext(ctx).Error(err, "failed to configure sentinel pod", "pod", pod.Name)
			continue
		}
	}

	return nil
}

func (r *Reconciler) getSentinelPods(ctx context.Context, inst *rrvb2.RedisReplication) (*corev1.PodList, error) {
	labels := common.GetRedisLabels(
		inst.SentinelStatefulSet(),
		common.SetupTypeSentinel,
		"sentinel",
		inst.GetLabels(),
	)

	var selector []string
	for k, v := range labels {
		selector = append(selector, fmt.Sprintf("%s=%s", k, v))
	}

	return r.K8sClient.CoreV1().Pods(inst.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: strings.Join(selector, ","),
	})
}

func (r *Reconciler) configureSentinelPod(
	ctx context.Context,
	redisClient redis.Client,
	inst *rrvb2.RedisReplication,
	sentinelPod corev1.Pod,
	masterAddr string,
	masterPassword string,
) error {
	sentinelPassword, err := r.sentinelPassword(ctx, inst)
	if err != nil {
		return err
	}
	sentinelTLS, err := r.sentinelTLSConfig(ctx, inst)
	if err != nil {
		return err
	}

	sentinelConnInfo := &redis.ConnectionInfo{
		Host:      sentinelPod.Status.PodIP,
		Port:      "26379",
		Password:  sentinelPassword,
		TLSConfig: sentinelTLS,
	}

	sentinelService := redisClient.Connect(sentinelConnInfo)

	masterConnInfo := &redis.ConnectionInfo{
		Host:     masterAddr,
		Port:     "6379",
		Password: masterPassword,
	}

	quorum := int(inst.Spec.Sentinel.Size/2) + 1
	if err := sentinelService.SentinelMonitor(
		ctx,
		masterConnInfo,
		masterGroupName,
		fmt.Sprintf("%d", quorum),
	); err != nil {
		return err
	}

	for k, v := range map[string]string{
		"down-after-milliseconds": inst.Spec.Sentinel.DownAfterMilliseconds,
		"parallel-syncs":          inst.Spec.Sentinel.ParallelSyncs,
		"failover-timeout":        inst.Spec.Sentinel.FailoverTimeout,
	} {
		if v == "" {
			continue
		}
		if err := sentinelService.SentinelSet(ctx, masterGroupName, k, v); err != nil {
			return err
		}
	}

	if err := r.sentinelResetIfNeed(ctx, inst, sentinelService); err != nil {
		return err
	}

	return nil
}

func (r *Reconciler) sentinelResetIfNeed(ctx context.Context, inst *rrvb2.RedisReplication, redisService redis.Service) error {
	logger := log.FromContext(ctx)

	sentinelInfo, err := redisService.GetInfoSentinel(ctx)
	if err != nil {
		return fmt.Errorf("get sentinel info: %w", err)
	}

	masterInfo, ok := sentinelInfo.Master(masterGroupName)
	if !ok {
		return fmt.Errorf("master group %s not found in sentinel info", masterGroupName)
	}

	expectedSlaves := int(inst.Spec.GetReplicationCounts("replication")) - 1
	expectedSentinels := int(inst.Spec.Sentinel.Size)

	if !masterInfo.HasStaleEntries(expectedSlaves, expectedSentinels) {
		return nil
	}
	logger.Info("Sentinel has stale topology entries, reset needed",
		"expectedSlaves", expectedSlaves,
		"slaves", masterInfo.Slaves,
		"expectedSentinels", expectedSentinels,
		"sentinels", masterInfo.Sentinels)
	if err := redisService.SentinelReset(ctx, masterGroupName); err != nil {
		return fmt.Errorf("reset sentinel: %w", err)
	}

	return nil
}

func (r *Reconciler) reconcileRedis(ctx context.Context, instance *rrvb2.RedisReplication) (ctrl.Result, error) {
	if instance.EnableSentinel() {
		if !r.IsStatefulSetReady(ctx, instance.Namespace, instance.SentinelStatefulSet()) {
			return intctrlutil.RequeueAfter(ctx, time.Second*30, "waiting for sentinel statefulset to be ready")
		}
		if !r.IsStatefulSetReady(ctx, instance.Namespace, instance.RedisStatefulSet()) {
			return intctrlutil.RequeueAfter(ctx, time.Second*30, "waiting for redis statefulset to be ready")
		}
	}

	if len(instance.Spec.GetRedisDynamicConfig()) > 0 && r.IsStatefulSetReady(ctx, instance.Namespace, instance.RedisStatefulSet()) {
		if err := k8sutils.SetRedisReplicationDynamicConfig(ctx, r.K8sClient, instance); err != nil {
			return intctrlutil.RequeueE(ctx, err, "failed to set dynamic config")
		}
	}

	// Between SLAVEOF NO ONE and +switch-master the Sentinels still name the
	// old master while the promoted pod already reports role:master: leave the
	// replication and the Sentinels alone until the failover ends.
	if failover, err := r.sentinelFailoverInProgress(ctx, instance); err != nil {
		log.FromContext(ctx).Error(err, "Could not ask sentinel whether a failover is in progress")
	} else if failover {
		return intctrlutil.RequeueAfter(ctx, time.Second*5, "sentinel failover in progress, not touching the replication")
	}

	var realMaster string
	topology, err := r.redisReplicationTopology(ctx, instance)
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	masterNodes, slaveNodes := topology.Masters, topology.Slaves
	observedPods := topology.Observed()
	incompleteTopology := !topology.Complete()
	realMaster, masterPositivelyIdentified := r.observedRedisReplicationMaster(ctx, instance, topology)
	if len(masterNodes) > 1 {
		log.FromContext(ctx).Info("Creating redis replication by executing replication creation commands")

		// Cascading fallback when no pod currently has connected_slaves > 0.
		// Only bootstrap from a complete topology with no slaves so a master is
		// never elected from a partial view of the pods.
		if realMaster == "" && len(slaveNodes) == 0 && !incompleteTopology {
			// Reuse the last-known master from Status.MasterNode if it is still
			// running, so a full restart does not arbitrarily move the master.
			if instance.Status.MasterNode != "" && k8sutils.IsPodRunning(ctx, r.K8sClient, instance.Namespace, instance.Status.MasterNode) {
				log.FromContext(ctx).Info("No master with attached slaves found, falling back to Status.MasterNode",
					"statusMasterNode", instance.Status.MasterNode)
				realMaster = instance.Status.MasterNode
			}

			// Elect a new master based on redis offset. This is a best-effort attempt to pick the most up-to-date master.
			if realMaster == "" {
				bestMaster := k8sutils.GetRedisReplicationBestMaster(ctx, r.K8sClient, instance, masterNodes)
				if bestMaster != "" {
					log.FromContext(ctx).Info("No master with attached slaves found, falling back to best master based on Redis offset",
						"bestMaster", bestMaster)
					realMaster = bestMaster
				}
			}

			// Last resort: all pods are standalone masters (fresh cluster or full restart).
			// Arbitrarily pick masterNodes[0] as the new master to bootstrap replication.
			// This choice is stable within a reconcile cycle and will be corrected by
			// Status.MasterNode on subsequent cycles once replication is established.
			if realMaster == "" {
				log.FromContext(ctx).Info("No real master found via slave count or Status.MasterNode; "+
					"electing first master node as bootstrap master", "podName", masterNodes[0])
				realMaster = masterNodes[0]
			}
		}
		if incompleteTopology {
			log.FromContext(ctx).Info("Skipping replication reconfiguration because the observed topology is incomplete",
				"observedPods", observedPods,
				"unobservedPods", topology.Unobserved)
		} else if realMaster == "" {
			log.FromContext(ctx).Info("Skipping replication reconfiguration because the current master could not be identified")
		} else if err := r.linkOrPromote(ctx, instance, masterNodes, append(append([]string{}, masterNodes...), slaveNodes...), realMaster); err != nil {
			log.FromContext(ctx).Error(err, "Failed to create redis replication link",
				"master", realMaster, "masters", masterNodes)
			return intctrlutil.RequeueAfter(ctx, time.Second*60, "")
		}
	} else if len(masterNodes) == 1 && len(slaveNodes) > 0 {
		currentRealMaster := r.redisReplicationRealMaster(ctx, instance, masterNodes)

		if currentRealMaster == "" && !instance.EnableSentinel() {
			log.FromContext(ctx).Info("Detected disconnected slaves, reconfiguring replication",
				"master", realMaster, "slaves", slaveNodes)

			if incompleteTopology {
				log.FromContext(ctx).Info("Skipping master-slave reconfiguration because the observed topology is incomplete",
					"observedPods", observedPods,
					"unobservedPods", topology.Unobserved)
			} else {
				allPods := append(append([]string{}, masterNodes...), slaveNodes...)
				if err := r.linkOrPromote(ctx, instance, allPods, allPods, realMaster); err != nil {
					log.FromContext(ctx).Error(err, "Failed to reconfigure master-slave replication",
						"master", realMaster, "slaves", slaveNodes)
					return intctrlutil.RequeueAfter(ctx, time.Second*60, "")
				}
				log.FromContext(ctx).Info("Successfully reconfigured slave replication")
			}
		} else if currentRealMaster != "" && !incompleteTopology && r.Checker != nil {
			// A replica that follows the IP of a recreated master, or another
			// replica, is invisible to Sentinel, which only learns replicas
			// from the master: re-point it (#1779).
			misattached, err := r.Checker.GetMisattachedReplicas(ctx, instance, currentRealMaster, slaveNodes)
			if err != nil {
				log.FromContext(ctx).Error(err, "Could not check the master of the replicas")
			} else if len(misattached) > 0 {
				log.FromContext(ctx).Info("Detected replicas that do not replicate from the master, re-pointing them",
					"master", currentRealMaster, "replicas", misattached)
				if err := r.createRedisReplicationLink(ctx, instance, append([]string{currentRealMaster}, misattached...), currentRealMaster); err != nil {
					log.FromContext(ctx).Error(err, "Failed to re-point the replicas", "master", currentRealMaster, "replicas", misattached)
					return intctrlutil.RequeueAfter(ctx, time.Second*60, "")
				}
			}
		}
	}

	monitoring.RedisReplicationReplicasSizeMismatch.WithLabelValues(instance.Namespace, instance.Name).Set(0)
	if instance.Spec.Size != nil && int(*instance.Spec.Size) != observedPods {
		monitoring.RedisReplicationReplicasSizeMismatch.WithLabelValues(instance.Namespace, instance.Name).Set(1)
	}

	monitoring.RedisReplicationReplicasSizeCurrent.WithLabelValues(instance.Namespace, instance.Name).Set(float64(observedPods))
	monitoring.RedisReplicationReplicasSizeDesired.WithLabelValues(instance.Namespace, instance.Name).Set(float64(*instance.Spec.Size))

	if instance.EnableSentinel() {
		if incompleteTopology && !masterPositivelyIdentified {
			log.FromContext(ctx).Info("Skipping sentinel reconfiguration because topology is incomplete and the master is ambiguous",
				"observedPods", observedPods,
				"unobservedPods", topology.Unobserved)
		} else if err := r.configureReplicationSentinel(ctx, instance, realMaster); err != nil {
			log.FromContext(ctx).Error(err, "failed to configure sentinel")
		}
	}

	return intctrlutil.Reconciled()
}

// reconcileStatus update status and label.
func (r *Reconciler) reconcileStatus(ctx context.Context, instance *rrvb2.RedisReplication) (ctrl.Result, error) {
	topology, err := r.redisReplicationTopology(ctx, instance)
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	realMaster, _ := r.observedRedisReplicationMaster(ctx, instance, topology)
	// Every pod answered and none is a master: there is no master to record, as
	// opposed to a master that could not be identified.
	masterAbsent := topology.Complete() && len(topology.Masters) == 0
	if err = r.UpdateRedisReplicationMaster(ctx, instance, realMaster, masterAbsent); err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	labels := common.GetRedisLabels(instance.GetName(), common.SetupTypeReplication, "replication", instance.GetLabels())
	if err = r.Healer.UpdateRedisRoleLabel(ctx, instance.GetNamespace(), labels, instance.Spec.KubernetesConfig.ExistingPasswordSecret, instance.Spec.TLS, realMaster); err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}

	if realMaster != "" {
		monitoring.RedisReplicationConnectedSlavesTotal.WithLabelValues(instance.Namespace, instance.Name).Set(float64(len(topology.Slaves)))
	} else {
		monitoring.RedisReplicationConnectedSlavesTotal.WithLabelValues(instance.Namespace, instance.Name).Set(float64(0))
	}

	return intctrlutil.Reconciled()
}

func (r *Reconciler) updateStatus(ctx context.Context, rr *rrvb2.RedisReplication, status rrvb2.RedisReplicationStatus) error {
	copy := rr.DeepCopy()
	copy.Spec = rrvb2.RedisReplicationSpec{}
	copy.Status = status
	return common.UpdateStatus(ctx, r.Client, copy)
}

// SetupWithManager sets up the controller with the Manager.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager, opts controller.Options) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&rrvb2.RedisReplication{}).
		WithOptions(opts).
		Complete(r)
}
