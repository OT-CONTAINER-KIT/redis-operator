package redisreplication

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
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
	recoveryProbe                  replicationProbe
	Healer                         redishealer.Healer
	Checker                        redishealer.Checker
	K8sClient                      kubernetes.Interface
	RedisReplicationTopology       func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication) (k8sutils.RedisReplicationTopology, error)
	RedisReplicationRealMaster     func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string
	RedisReplicationAttachedSlaves func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, string) int
	CreateRedisReplicationLink     func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string, string) error
	ConfigureSentinel              func(context.Context, *rrvb2.RedisReplication, string) error
	sentinelClient                 redis.Client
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
		{typ: "replication", rec: r.reconcileReplication},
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

type replicationRound struct {
	observation           *redishealer.SentinelObservation
	demotionPending       bool
	rollingUpdate         bool
	retiredSentinelMaster bool
	recheck               func(bool) (*redishealer.SentinelObservation, error)
	masterToMonitor       string
}

func (r *Reconciler) reconcileReplication(ctx context.Context, instance *rrvb2.RedisReplication) (ctrl.Result, error) {
	obs, err := r.observeSentinels(ctx, instance, false)
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "could not observe linked Sentinel")
	}
	round := replicationRound{observation: obs, recheck: func(readReplicas bool) (*redishealer.SentinelObservation, error) {
		return r.observeSentinels(ctx, instance, readReplicas)
	}}
	result, err := r.reconcileRedisLinks(ctx, instance, &round)
	if err != nil || result.Requeue {
		return result, err
	}
	configErr := r.configureReplicationSentinel(ctx, instance, round.masterToMonitor, round.observation)
	result, statusErr := r.reconcileStatus(ctx, instance, round.observation)
	if err := errors.Join(configErr, statusErr); err != nil || result.Requeue {
		return result, err
	}
	if round.demotionPending {
		return intctrlutil.RequeueAfter(ctx, 5*time.Second, "waiting for Sentinel to demote returning masters")
	}
	if round.rollingUpdate {
		return intctrlutil.RequeueAfter(ctx, rollingUpdateRequeueInterval, "rechecking Redis replication during rolling update")
	}
	return result, nil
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
	keyCounts, err := r.Checker.GetReplicationKeyCounts(ctx, instance, pods)
	if err != nil {
		return err
	}
	return verifyMasterKeyCounts(realMaster, pods, keyCounts)
}

func verifyMasterKeyCounts(realMaster string, pods []string, keyCounts map[string]int64) error {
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
// hold data or could not be probed.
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

const (
	// replicationLinkRetryInterval is how soon a failed replication link is
	// retried, e.g. when the master was reached at the old address of a pod
	// being recreated. The replicas stay detached until it succeeds.
	replicationLinkRetryInterval = 10 * time.Second
	// rollingUpdateRequeueInterval is how often the controller rechecks
	// replication during a StatefulSet RollingUpdate so restarted pods are
	// reattached before Kubernetes advances to the next pod.
	rollingUpdateRequeueInterval = 5 * time.Second
	// emptyMasterRetryInterval is how often an empty master the operator
	// refuses to replicate from is checked again: that takes a manual fix.
	emptyMasterRetryInterval = 60 * time.Second
)

// replicationLinkRetry returns when to retry after createRedisReplicationLink failed with err.
func replicationLinkRetry(err error) time.Duration {
	if errors.Is(err, redishealer.ErrSentinelUnconverged) || errors.Is(err, redishealer.ErrElectedMasterUnverified) {
		return 5 * time.Second
	}
	var empty *emptyMasterError
	if errors.As(err, &empty) {
		return emptyMasterRetryInterval
	}
	return replicationLinkRetryInterval
}

func (r *Reconciler) createRedisReplicationLink(ctx context.Context, instance *rrvb2.RedisReplication, candidates, targets []string, realMaster string) error {
	if err := r.ensureMasterHoldsData(ctx, instance, candidates, realMaster); err != nil {
		return err
	}
	if r.CreateRedisReplicationLink != nil {
		return r.CreateRedisReplicationLink(ctx, r.K8sClient, instance, targets, realMaster)
	}
	linkByHostname, err := r.linkReplicationByHostname(ctx, instance)
	if err != nil {
		return err
	}
	return k8sutils.CreateMasterSlaveReplication(ctx, r.K8sClient, instance, targets, realMaster, linkByHostname)
}

func (r *Reconciler) linkReplicationByHostname(ctx context.Context, inst *rrvb2.RedisReplication) (bool, error) {
	if inst.EnableSentinel() {
		return inst.Spec.Sentinel.ResolveHostnames == "yes", nil
	}
	rs, err := r.linkedStandaloneSentinel(ctx, inst)
	if err != nil || rs == nil || rs.Spec.RedisSentinelConfig == nil {
		return false, err
	}
	return rs.Spec.RedisSentinelConfig.ResolveHostnames == "yes", nil
}

func (r *Reconciler) configureReplicationSentinel(ctx context.Context, instance *rrvb2.RedisReplication, masterPodName string, obs *redishealer.SentinelObservation) error {
	if masterPodName == "" {
		return nil
	}
	if r.ConfigureSentinel != nil {
		return r.ConfigureSentinel(ctx, instance, masterPodName)
	}
	var unreachable []string
	if obs != nil {
		unreachable = obs.UnreachablePods
	}
	return r.configureSentinel(ctx, instance, masterPodName, unreachable)
}

func (r *Reconciler) observedRedisReplicationMaster(ctx context.Context, instance *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology, obs *redishealer.SentinelObservation) (string, error) {
	master, _, err := r.resolveObservedMaster(ctx, instance, topology, obs)
	return master, err
}

func (r *Reconciler) resolveObservedMaster(ctx context.Context, instance *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology, obs *redishealer.SentinelObservation) (string, bool, error) {
	if obs.Pending() {
		return "", false, redishealer.ErrSentinelUnconverged
	}
	if host := obs.InitializingHost(); host != "" {
		master, err := r.verifyInitializingMaster(ctx, instance, topology, host)
		return master, false, err
	}
	switch len(topology.Masters) {
	case 0:
		return "", false, nil
	case 1:
		master, err := r.observedSingleMaster(ctx, instance, topology, obs)
		return master, false, err
	}
	return r.resolveMultiMaster(ctx, instance, topology, obs)
}

func (r *Reconciler) resolveMultiMaster(ctx context.Context, instance *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology, obs *redishealer.SentinelObservation) (string, bool, error) {
	if obs != nil && obs.Incomplete && !initialStandaloneBootstrap(instance, topology, obs) {
		return "", false, redishealer.ErrSentinelUnconverged
	}
	if obs == nil || obs.ElectedHost == "" {
		return r.redisReplicationRealMaster(ctx, instance, topology.Masters), false, nil
	}
	master, err := r.electedCandidate(ctx, instance, topology.Masters, obs.ElectedHost)
	if err == nil || !errors.Is(err, redishealer.ErrElectedMasterUnverified) {
		return master, false, err
	}
	retired, retiredErr := r.sentinelMonitorsRetiredAddress(ctx, instance, topology, obs)
	if retiredErr != nil {
		return "", false, retiredErr
	}
	if !retired {
		return "", false, err
	}
	return r.redisReplicationRealMaster(ctx, instance, topology.Masters), true, nil
}

func canEvaluateRetiredAddress(topology k8sutils.RedisReplicationTopology, obs *redishealer.SentinelObservation) bool {
	return topology.Complete() && hasVerifiedSentinelElection(obs)
}

func (r *Reconciler) sentinelMonitorsRetiredAddress(ctx context.Context, instance *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology, obs *redishealer.SentinelObservation) (bool, error) {
	if !canEvaluateRetiredAddress(topology, obs) {
		return false, nil
	}
	// Checked here as well as in unreadyStatefulSet because the election is read
	// again before a repair, when a pod may have been replaced since.
	if instance.EnableSentinel() && !r.replicationStatefulSetsReady(ctx, instance) {
		return false, nil
	}
	pods, err := redishealer.PodsOfStatefulSet(ctx, r.K8sClient, instance.Namespace, instance.RedisStatefulSet())
	if err != nil || len(pods) != int(ptr.Deref(instance.Spec.Size, 1)) {
		return false, err
	}
	for _, pod := range pods {
		if !k8sutils.IsRedisPodProbeable(&pod) || redishealer.SentinelHostMatchesPod(obs.ElectedHost, instance.Namespace, &pod) {
			return false, nil
		}
	}
	return true, nil
}

func (r *Reconciler) replicationStatefulSetsReady(ctx context.Context, instance *rrvb2.RedisReplication) bool {
	return r.statefulSetRolloutState(ctx, instance.Namespace, instance.SentinelStatefulSet()) == statefulSetReady &&
		r.statefulSetRolloutState(ctx, instance.Namespace, instance.RedisStatefulSet()) == statefulSetReady
}

func initialStandaloneBootstrap(instance *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology, obs *redishealer.SentinelObservation) bool {
	return !instance.EnableSentinel() && instance.Status.MasterNode == "" && len(topology.Slaves) == 0 && obs.Monitored == 0 && len(obs.UnreachablePods) == 0
}

func (r *Reconciler) verifyInitializingMaster(ctx context.Context, instance *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology, host string) (string, error) {
	if len(topology.Masters) != 1 {
		return "", redishealer.ErrSentinelUnconverged
	}
	if !topology.Complete() && r.redisReplicationRealMaster(ctx, instance, topology.Masters) != topology.Masters[0] {
		return "", redishealer.ErrSentinelUnconverged
	}
	return r.electedCandidate(ctx, instance, topology.Masters, host)
}

func (r *Reconciler) observedSingleMaster(ctx context.Context, instance *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology, obs *redishealer.SentinelObservation) (string, error) {
	candidate := topology.Masters[0]
	if topology.Complete() || r.redisReplicationRealMaster(ctx, instance, topology.Masters) == candidate {
		return candidate, nil
	}
	if obs == nil && instance.Status.MasterNode == candidate {
		return candidate, nil
	}
	if obs == nil || obs.ElectedHost == "" {
		return "", nil
	}
	master, err := r.electedCandidate(ctx, instance, topology.Masters, obs.ElectedHost)
	if errors.Is(err, redishealer.ErrElectedMasterUnverified) {
		return "", nil
	}
	return master, err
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
	if err := r.reconcileSentinelResources(ctx, instance); err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	return intctrlutil.Reconciled()
}

func (r *Reconciler) reconcileSentinelResources(ctx context.Context, instance *rrvb2.RedisReplication) error {
	if !instance.EnableSentinel() {
		return r.reconcileSentinelPodDisruptionBudget(ctx, instance)
	}
	svc := newSentinelService(instance)
	if _, err := service.Reconcile(ctx, r.Client, svc, instance); err != nil {
		return err
	}
	// The Sentinel pods mount this ConfigMap, so it must exist before them.
	if instance.Spec.TLS != nil {
		if _, err := configmap.Reconcile(ctx, r.Client, newSentinelTLSConfigMap(instance), instance); err != nil {
			return err
		}
	}
	sts := newSentinelStatefulSet(instance, svc.Name)
	secrets := common.ReferencedSecrets(instance.Spec.TLS, nil, instance.Spec.KubernetesConfig.ExistingPasswordSecret, instance.Spec.Sentinel.ExistingPasswordSecret)
	sourceErr := secrets.StampVersions(ctx, r.K8sClient.CoreV1().Secrets(instance.Namespace), sts.Spec.Template.Annotations)
	if err := client.IgnoreNotFound(sourceErr); err != nil {
		return fmt.Errorf("failed to read embedded Sentinel secrets: %w", err)
	}
	if _, err := statefulset.Reconcile(ctx, r.Client, sts, instance, sourceErr == nil); err != nil {
		return err
	}
	return r.reconcileSentinelPodDisruptionBudget(ctx, instance)
}

func (r *Reconciler) configureSentinel(ctx context.Context, inst *rrvb2.RedisReplication, masterPodName string, unreachable []string) error {
	masterPod, err := r.K8sClient.CoreV1().Pods(inst.Namespace).Get(ctx, masterPodName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get master pod: %w", err)
	}
	master := redishealer.SentinelMasterConnection(inst.Namespace, masterPod, inst.Spec.Sentinel.ResolveHostnames)
	if master.Host == "" {
		return fmt.Errorf("master pod IP not ready")
	}

	master.Password, err = r.masterPassword(ctx, inst)
	if err != nil {
		return fmt.Errorf("get master password secret: %w", err)
	}

	return r.configureSentinelPods(ctx, inst, master, unreachable)
}

func (r *Reconciler) configureSentinelPods(ctx context.Context, inst *rrvb2.RedisReplication, master *redis.ConnectionInfo, unreachable []string) error {
	sentinelPods, err := redishealer.PodsOfStatefulSet(ctx, r.K8sClient, inst.Namespace, inst.SentinelStatefulSet())
	if err != nil {
		return fmt.Errorf("get sentinel pods: %w", err)
	}

	redisClient := r.sentinelRedisClient()
	var errs []error
	for _, pod := range sentinelPods {
		if !k8sutils.IsRedisPodProbeable(&pod) || slices.Contains(unreachable, pod.Name) {
			continue
		}
		if err := r.configureSentinelPod(ctx, redisClient, inst, pod, master); err != nil {
			errs = append(errs, fmt.Errorf("configure sentinel pod %s: %w", pod.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (r *Reconciler) configureSentinelPod(
	ctx context.Context,
	redisClient redis.Client,
	inst *rrvb2.RedisReplication,
	sentinelPod corev1.Pod,
	master *redis.ConnectionInfo,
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

	quorum := int(inst.Spec.Sentinel.Size/2) + 1
	if err := sentinelService.SentinelMonitor(
		ctx,
		master,
		masterGroupName,
		fmt.Sprintf("%d", quorum),
	); err != nil {
		return err
	}

	if err := redis.SentinelSetChanged(ctx, sentinelService, masterGroupName, map[string]string{
		"down-after-milliseconds": inst.Spec.Sentinel.DownAfterMilliseconds,
		"parallel-syncs":          inst.Spec.Sentinel.ParallelSyncs,
		"failover-timeout":        inst.Spec.Sentinel.FailoverTimeout,
	}); err != nil {
		return err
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
	fields, err := redisService.SentinelMaster(ctx, masterGroupName)
	if err != nil {
		return fmt.Errorf("read sentinel master: %w", err)
	}
	if redis.SentinelFailoverInProgress(fields) {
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

func (r *Reconciler) reconcileRedisLinks(ctx context.Context, instance *rrvb2.RedisReplication, round *replicationRound) (ctrl.Result, error) {
	obs := round.observation
	if obs.Pending() {
		return intctrlutil.RequeueAfter(ctx, 5*time.Second, "waiting for sentinel failover or consensus")
	}
	sts, rolling := r.unreadyStatefulSet(ctx, instance, obs)
	if sts != "" {
		delay := 30 * time.Second
		if rolling {
			delay = rollingUpdateRequeueInterval
		}
		return intctrlutil.RequeueAfter(ctx, delay, "waiting for statefulset to be ready", "statefulset", sts)
	}
	round.rollingUpdate = rolling
	if len(instance.Spec.GetRedisDynamicConfig()) > 0 && r.IsStatefulSetReady(ctx, instance.Namespace, instance.RedisStatefulSet()) {
		if err := k8sutils.SetRedisReplicationDynamicConfig(ctx, r.K8sClient, instance); err != nil {
			return intctrlutil.RequeueE(ctx, err, "failed to set dynamic config")
		}
	}

	topology, err := r.redisReplicationTopology(ctx, instance)
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	return r.reconcileReplicationTopology(ctx, instance, topology, round)
}

type statefulSetRolloutState int

const (
	statefulSetReady statefulSetRolloutState = iota
	statefulSetUnready
	statefulSetRollingPodsUnready
	statefulSetRollingPodsReady
)

func (s statefulSetRolloutState) isRolling() bool {
	return s == statefulSetRollingPodsUnready || s == statefulSetRollingPodsReady
}

func hasVerifiedSentinelElection(obs *redishealer.SentinelObservation) bool {
	return obs != nil && obs.ElectedHost != "" && !obs.Pending() && !obs.Incomplete && !obs.ElectionDisputed()
}

func (r *Reconciler) unreadyStatefulSet(ctx context.Context, instance *rrvb2.RedisReplication, obs *redishealer.SentinelObservation) (string, bool) {
	if !instance.EnableSentinel() {
		return "", r.statefulSetRolloutState(ctx, instance.Namespace, instance.RedisStatefulSet()).isRolling()
	}
	verified := hasVerifiedSentinelElection(obs) && r.electedHostIsCurrentPod(ctx, instance, obs)
	sentinelUnready, sentinelRolling := r.checkSentinelStatefulSet(ctx, instance, obs, verified)
	if sentinelUnready {
		return instance.SentinelStatefulSet(), sentinelRolling
	}
	state := r.statefulSetRolloutState(ctx, instance.Namespace, instance.RedisStatefulSet())
	if state == statefulSetReady || (verified && state == statefulSetRollingPodsReady) {
		return "", sentinelRolling || state.isRolling()
	}
	return instance.RedisStatefulSet(), state.isRolling()
}

// electedHostIsCurrentPod keeps recovery from a retired Sentinel address behind
// the full readiness gate: there the operator picks the master itself, which is
// not safe while pods are still being replaced.
func (r *Reconciler) electedHostIsCurrentPod(ctx context.Context, instance *rrvb2.RedisReplication, obs *redishealer.SentinelObservation) bool {
	pods, err := redishealer.PodsOfStatefulSet(ctx, r.K8sClient, instance.Namespace, instance.RedisStatefulSet())
	if err != nil {
		return false
	}
	return slices.ContainsFunc(pods, func(pod corev1.Pod) bool {
		return redishealer.SentinelHostMatchesPod(obs.ElectedHost, instance.Namespace, &pod)
	})
}

func (r *Reconciler) checkSentinelStatefulSet(ctx context.Context, instance *rrvb2.RedisReplication, obs *redishealer.SentinelObservation, verified bool) (unready, rolling bool) {
	if obs != nil && obs.Incomplete && obs.ElectedHost != "" {
		return false, false
	}
	state := r.statefulSetRolloutState(ctx, instance.Namespace, instance.SentinelStatefulSet())
	if state == statefulSetReady {
		return false, false
	}
	if verified && state == statefulSetRollingPodsReady {
		return false, true
	}
	return true, state.isRolling()
}

func (r *Reconciler) statefulSetRolloutState(ctx context.Context, namespace, name string) statefulSetRolloutState {
	if r.StatefulSet != nil && r.IsStatefulSetReady(ctx, namespace, name) {
		return statefulSetReady
	}
	if r.K8sClient == nil {
		return statefulSetUnready
	}
	sts, err := r.K8sClient.AppsV1().StatefulSets(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return statefulSetUnready
	}
	if isStatefulSetObjectReady(sts) {
		return statefulSetReady
	}
	state := classifyStatefulSetRollout(sts)
	if state == statefulSetRollingPodsReady && !r.allStatefulSetPodsActive(ctx, sts) {
		return statefulSetRollingPodsUnready
	}
	return state
}

func isStatefulSetObjectReady(sts *appsv1.StatefulSet) bool {
	if !statefulset.IsReady(sts) {
		return false
	}
	if sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return sts.Status.Replicas == ptr.Deref(sts.Spec.Replicas, 1)
	}
	return true
}

func (r *Reconciler) allStatefulSetPodsActive(ctx context.Context, sts *appsv1.StatefulSet) bool {
	pods, err := redishealer.PodsOfStatefulSet(ctx, r.K8sClient, sts.Namespace, sts.Name)
	if err != nil || len(pods) != int(ptr.Deref(sts.Spec.Replicas, 1)) {
		return false
	}
	for i := range pods {
		if pods[i].DeletionTimestamp != nil || !k8sutils.IsRedisPodProbeable(&pods[i]) {
			return false
		}
	}
	return true
}

func classifyStatefulSetRollout(sts *appsv1.StatefulSet) statefulSetRolloutState {
	if sts == nil || sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return statefulSetUnready
	}
	replicas := ptr.Deref(sts.Spec.Replicas, 1)
	if replicas <= 0 {
		return statefulSetUnready
	}
	if sts.Status.ObservedGeneration != sts.Generation {
		if sts.Generation > 1 && sts.Status.CurrentRevision != "" {
			return statefulSetRollingPodsUnready
		}
		return statefulSetUnready
	}
	if !rollingUpdateRevisionPending(sts, replicas) {
		return statefulSetUnready
	}
	if sts.Status.Replicas == replicas && sts.Status.ReadyReplicas == replicas {
		return statefulSetRollingPodsReady
	}
	return statefulSetRollingPodsUnready
}

func rollingUpdateRevisionPending(sts *appsv1.StatefulSet, replicas int32) bool {
	if sts.Status.CurrentRevision == "" || sts.Status.UpdateRevision == "" || sts.Status.CurrentRevision == sts.Status.UpdateRevision {
		return false
	}
	var partition int32
	if rolling := sts.Spec.UpdateStrategy.RollingUpdate; rolling != nil {
		partition = ptr.Deref(rolling.Partition, 0)
	}
	if partition > 0 {
		return sts.Status.UpdatedReplicas < max(replicas-partition, 0)
	}
	return true
}

func (r *Reconciler) reconcileReplicationTopology(ctx context.Context, instance *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology, round *replicationRound) (ctrl.Result, error) {
	repair, partial := r.needsLinkRepair(ctx, instance, topology)
	if repair {
		if err := round.recheckElection(len(topology.Masters) > 1); err != nil {
			return retryMasterObservation(ctx, err)
		}
	}
	obs := round.observation
	master, retired, err := r.resolveObservedMaster(ctx, instance, topology, obs)
	if err != nil {
		return retryMasterObservation(ctx, err)
	}
	round.retiredSentinelMaster = retired
	configure := instance.EnableSentinel()
	if repair && obs.InitializingHost() == "" {
		master, configure, err = r.repairReplicationLinks(ctx, instance, topology, master, round, partial)
		if err != nil {
			log.FromContext(ctx).Error(err, "Failed to configure Redis replication", "master", master)
			if !round.demotionPending {
				return intctrlutil.RequeueAfter(ctx, replicationLinkRetry(err), "")
			}
		}
	}
	if configure {
		round.masterToMonitor = master
	}
	recordReplicationSize(instance, topology.Observed())
	return intctrlutil.Reconciled()
}

func (round *replicationRound) recheckElection(readReplicas bool) error {
	if round.observation == nil || round.recheck == nil {
		return nil
	}
	fresh, err := round.recheck(readReplicas)
	if err != nil {
		return fmt.Errorf("recheck linked Sentinel: %w", err)
	}
	if fresh == nil || (round.observation.Monitored > 0 && fresh.Monitored == 0) {
		return redishealer.ErrSentinelUnconverged
	}
	round.observation = fresh
	return nil
}

func (r *Reconciler) needsLinkRepair(ctx context.Context, instance *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology) (repair, partial bool) {
	if !topology.Complete() {
		return false, false
	}
	if len(topology.Masters) > 1 {
		return true, false
	}
	if len(topology.Masters) != 1 || len(topology.Slaves) == 0 {
		return false, false
	}
	countAttached := r.RedisReplicationAttachedSlaves
	if countAttached == nil {
		if r.RedisReplicationRealMaster != nil {
			return r.redisReplicationRealMaster(ctx, instance, topology.Masters) == "", false
		}
		countAttached = k8sutils.GetRedisReplicationAttachedSlaves
	}
	attached := countAttached(ctx, r.K8sClient, instance, topology.Masters[0])
	return attached >= 0 && attached < len(topology.Slaves), attached > 0
}

func (r *Reconciler) repairReplicationLinks(ctx context.Context, instance *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology, master string, round *replicationRound, partial bool) (string, bool, error) {
	if len(topology.Masters) > 1 {
		master, err := r.reconcileMultipleMasters(ctx, instance, topology, master, round)
		return master, instance.EnableSentinel(), err
	}
	configure, err := r.reconcileDisconnectedReplicas(ctx, instance, topology, master, round.observation, partial)
	return master, configure, err
}

func retryMasterObservation(ctx context.Context, err error) (ctrl.Result, error) {
	if errors.Is(err, redishealer.ErrSentinelUnconverged) || errors.Is(err, redishealer.ErrElectedMasterUnverified) {
		return intctrlutil.RequeueAfter(ctx, 5*time.Second, err.Error())
	}
	return intctrlutil.RequeueE(ctx, err, "could not verify replication master")
}

func (r *Reconciler) reconcileMultipleMasters(ctx context.Context, instance *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology, master string, round *replicationRound) (string, error) {
	if master == "" && len(topology.Slaves) == 0 {
		master = r.bootstrapReplicationMaster(ctx, instance, topology.Masters)
	}
	if master == "" {
		return "", nil
	}
	targets := topology.Masters
	if obs := round.observation; obs != nil && obs.ElectedHost != "" && !round.retiredSentinelMaster {
		var err error
		targets, err = untrackedMasters(topology.Masters, master, obs.TrackedReplicas)
		if err != nil {
			return master, err
		}
		round.demotionPending = len(targets) < len(topology.Masters)
	}
	if len(targets) == 1 {
		return master, nil
	}
	return master, r.createRedisReplicationLink(ctx, instance, topology.Masters, targets, master)
}

func untrackedMasters(masters []string, elected string, tracked map[string]bool) ([]string, error) {
	targets := make([]string, 0, len(masters))
	for _, name := range masters {
		known, observed := tracked[name]
		if !observed {
			return nil, fmt.Errorf("%w: no Sentinel replica observation for pod %s", redishealer.ErrSentinelUnconverged, name)
		}
		if name == elected || !known {
			targets = append(targets, name)
		}
	}
	return targets, nil
}

func (r *Reconciler) bootstrapReplicationMaster(ctx context.Context, instance *rrvb2.RedisReplication, masters []string) string {
	if recorded := instance.Status.MasterNode; recorded != "" && slices.Contains(masters, recorded) && k8sutils.IsPodRunning(ctx, r.K8sClient, instance.Namespace, recorded) {
		log.FromContext(ctx).Info("Bootstrapping replication from the recorded master", "master", recorded)
		return recorded
	}
	if best := k8sutils.GetRedisReplicationBestMaster(ctx, r.K8sClient, instance, masters); best != "" {
		log.FromContext(ctx).Info("Bootstrapping replication from the best replication offset", "master", best)
		return best
	}
	log.FromContext(ctx).Info("Bootstrapping replication from the first standalone master", "master", masters[0])
	return masters[0]
}

func (r *Reconciler) reconcileDisconnectedReplicas(ctx context.Context, instance *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology, master string, obs *redishealer.SentinelObservation, partial bool) (bool, error) {
	if obs != nil && obs.Incomplete {
		return false, redishealer.ErrSentinelUnconverged
	}
	if instance.EnableSentinel() {
		return r.recoverOrphanedReplicas(ctx, instance, topology, master, obs)
	}
	if err := r.verifyStandaloneSentinelMaster(ctx, instance, topology, obs); err != nil {
		return false, err
	}
	if partial {
		return false, r.recoverPartialOrphanedReplicas(ctx, instance, topology, master)
	}
	pods := append(topology.Masters, topology.Slaves...)
	return false, r.createRedisReplicationLink(ctx, instance, pods, pods, master)
}

func (r *Reconciler) verifyStandaloneSentinelMaster(ctx context.Context, instance *rrvb2.RedisReplication, topology k8sutils.RedisReplicationTopology, obs *redishealer.SentinelObservation) error {
	if obs == nil || obs.ElectedHost == "" {
		return nil
	}
	if obs.ElectionDisputed() {
		return redishealer.ErrSentinelUnconverged
	}
	_, err := r.electedCandidate(ctx, instance, topology.Masters, obs.ElectedHost)
	if err == nil || !errors.Is(err, redishealer.ErrElectedMasterUnverified) {
		return err
	}
	retired, retiredErr := r.sentinelMonitorsRetiredAddress(ctx, instance, topology, obs)
	if retiredErr != nil {
		return retiredErr
	}
	if retired {
		return nil
	}
	return err
}

func recordReplicationSize(instance *rrvb2.RedisReplication, observed int) {
	mismatch := 0.0
	if int(*instance.Spec.Size) != observed {
		mismatch = 1
	}
	monitoring.RedisReplicationReplicasSizeMismatch.WithLabelValues(instance.Namespace, instance.Name).Set(mismatch)
	monitoring.RedisReplicationReplicasSizeCurrent.WithLabelValues(instance.Namespace, instance.Name).Set(float64(observed))
	monitoring.RedisReplicationReplicasSizeDesired.WithLabelValues(instance.Namespace, instance.Name).Set(float64(*instance.Spec.Size))
}

// reconcileStatus update status and label.
func (r *Reconciler) reconcileStatus(ctx context.Context, instance *rrvb2.RedisReplication, obs *redishealer.SentinelObservation) (ctrl.Result, error) {
	topology, err := r.redisReplicationTopology(ctx, instance)
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	realMaster, err := r.observedRedisReplicationMaster(ctx, instance, topology, obs)
	if err != nil {
		return retryMasterObservation(ctx, err)
	}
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

func configSourceKeys(instance *rrvb2.RedisReplication) []string {
	secrets := common.ReferencedSecrets(instance.Spec.TLS, instance.Spec.ACL, instance.Spec.KubernetesConfig.ExistingPasswordSecret, embeddedSentinelPassword(instance))
	return common.ConfigSourceKeys(secrets, common.AdditionalConfigMap(instance.Spec.RedisConfig))
}

// SetupWithManager sets up the controller with the Manager.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager, opts controller.Options) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&rrvb2.RedisReplication{}).
		WithOptions(opts)
	if err := common.WatchConfigSources(mgr, b, &rrvb2.RedisReplication{}, &rrvb2.RedisReplicationList{}, configSourceKeys); err != nil {
		return err
	}
	return b.Complete(r)
}
