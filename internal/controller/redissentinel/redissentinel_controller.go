package redissentinel

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	rsvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redissentinel/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/redis"
	intctrlutil "github.com/OT-CONTAINER-KIT/redis-operator/internal/controllerutil"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	RedisSentinelFinalizer = "redisSentinelFinalizer"
	sentinelResyncInterval = 30 * time.Second
)

// RedisSentinelReconciler reconciles a RedisSentinel object
type RedisSentinelReconciler struct {
	client.Client
	Checker            redis.Checker
	Healer             redis.Healer
	K8sClient          kubernetes.Interface
	ReplicationWatcher *intctrlutil.ResourceWatcher
	lastReset          sync.Map
}

func (r *RedisSentinelReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	instance := &rsvb2.RedisSentinel{}

	err := r.Get(ctx, req.NamespacedName, instance)
	if err != nil {
		return intctrlutil.RequeueECheck(ctx, err, "failed to get RedisSentinel instance")
	}

	if k8sutils.IsDeleted(instance) {
		r.lastReset.Delete(req.NamespacedName)
		if err := k8sutils.HandleRedisSentinelFinalizer(ctx, r.Client, instance, RedisSentinelFinalizer); err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
		return intctrlutil.Reconciled()
	}

	if common.ShouldSkipReconcile(ctx, instance) {
		return intctrlutil.Reconciled()
	}

	reconcilers := []reconciler{
		{typ: "finalizer", rec: r.reconcileFinalizer},
		{typ: "replication", rec: r.reconcileReplication},
		{typ: "pdb", rec: r.reconcilePDB},
		{typ: "service", rec: r.reconcileService},
		{typ: "sentinel", rec: r.reconcileSentinel},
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

	return intctrlutil.Reconciled()
}

type reconciler struct {
	typ string
	rec func(ctx context.Context, instance *rsvb2.RedisSentinel) (ctrl.Result, error)
}

func (r *RedisSentinelReconciler) reconcileFinalizer(ctx context.Context, instance *rsvb2.RedisSentinel) (ctrl.Result, error) {
	if k8sutils.IsDeleted(instance) {
		if err := k8sutils.HandleRedisSentinelFinalizer(ctx, r.Client, instance, RedisSentinelFinalizer); err != nil {
			return intctrlutil.RequeueE(ctx, err, "")
		}
		return intctrlutil.Reconciled()
	}
	if err := k8sutils.AddFinalizer(ctx, instance, RedisSentinelFinalizer, r.Client); err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	return intctrlutil.Reconciled()
}

func (r *RedisSentinelReconciler) reconcileReplication(ctx context.Context, instance *rsvb2.RedisSentinel) (ctrl.Result, error) {
	if instance.Spec.RedisSentinelConfig != nil && !k8sutils.IsRedisReplicationReady(ctx, r.K8sClient, r.Client, instance) {
		return intctrlutil.RequeueAfter(ctx, time.Second*10, "Redis Replication is specified but not ready")
	}

	if instance.Spec.RedisSentinelConfig != nil {
		r.ReplicationWatcher.Watch(
			ctx,
			types.NamespacedName{
				Namespace: instance.Namespace,
				Name:      instance.Spec.RedisSentinelConfig.RedisReplicationName,
			},
			types.NamespacedName{
				Namespace: instance.Namespace,
				Name:      instance.Name,
			},
		)
	}
	return intctrlutil.Reconciled()
}

func (r *RedisSentinelReconciler) reconcileSentinel(ctx context.Context, instance *rsvb2.RedisSentinel) (ctrl.Result, error) {
	if err := k8sutils.CreateRedisSentinel(ctx, r.K8sClient, instance, r.K8sClient, r.Client); err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	if instance.Spec.RedisSentinelConfig == nil {
		return intctrlutil.Reconciled()
	}

	rr := &rrvb2.RedisReplication{}
	if err := r.Get(ctx, types.NamespacedName{
		Namespace: instance.Namespace,
		Name:      instance.Spec.RedisSentinelConfig.RedisReplicationName,
	}, rr); err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}

	master, err := r.monitoredMaster(ctx, instance, rr)
	if errors.Is(err, redis.ErrElectedMasterUnverified) || errors.Is(err, redis.ErrSentinelUnconverged) {
		return intctrlutil.RequeueAfter(ctx, 5*time.Second, err.Error())
	}
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	if master.Name == "" {
		log.FromContext(ctx).Info("no reachable master found in Redis Replication, requeueing", "redisReplication", rr.Name)
		return intctrlutil.RequeueAfter(ctx, time.Second*10, "")
	}
	return r.configureSentinels(ctx, instance, rr, master)
}

func (r *RedisSentinelReconciler) configureSentinels(ctx context.Context, instance *rsvb2.RedisSentinel, rr *rrvb2.RedisReplication, master corev1.Pod) (ctrl.Result, error) {
	monitorAddr := redis.SentinelMasterConnection(instance.Namespace, &master, instance.Spec.RedisSentinelConfig.ResolveHostnames).Host
	key := client.ObjectKeyFromObject(instance)
	version := fmt.Sprintf("%d/%s/%s", instance.Generation, rr.ResourceVersion, monitorAddr)
	monitorErr := r.Healer.SentinelMonitor(ctx, instance, master)
	setErr := r.Healer.SentinelSet(ctx, instance, monitorAddr)
	var resetErr error
	if cached, _ := r.lastReset.Load(key); cached != version {
		resetErr = r.Healer.SentinelReset(ctx, instance, rr)
	}
	if err := errors.Join(monitorErr, setErr, resetErr); err != nil {
		r.lastReset.Delete(key)
		return intctrlutil.RequeueE(ctx, err, "")
	}
	if r.Checker != nil {
		configured, expected, err := r.Checker.SentinelsMonitoring(ctx, instance, master)
		if err != nil || configured < expected {
			r.lastReset.Delete(key)
			return intctrlutil.RequeueAfter(ctx, sentinelResyncInterval, "Waiting for Sentinels to monitor the master",
				"master", monitorAddr, "configured", configured, "expected", expected, "error", err)
		}
	}
	r.lastReset.Store(key, version)
	return intctrlutil.RequeueAfter(ctx, sentinelResyncInterval, "")
}

func (r *RedisSentinelReconciler) monitoredMaster(ctx context.Context, rs *rsvb2.RedisSentinel, rr *rrvb2.RedisReplication) (corev1.Pod, error) {
	pod, err := r.Checker.GetSentinelElectedMaster(ctx, rs, rr)
	if errors.Is(err, redis.ErrElectedMasterUnverified) || errors.Is(err, redis.ErrSentinelUnconverged) || errors.Is(err, redis.ErrSentinelLookup) {
		return corev1.Pod{}, err
	}
	if err != nil {
		log.FromContext(ctx).Error(err, "could not ask Sentinel which master it monitors")
	}
	if pod.Name != "" {
		return pod, nil
	}
	return r.Checker.GetMasterFromReplication(ctx, rr)
}

func (r *RedisSentinelReconciler) reconcilePDB(ctx context.Context, instance *rsvb2.RedisSentinel) (ctrl.Result, error) {
	if err := k8sutils.ReconcileSentinelPodDisruptionBudget(ctx, instance, instance.Spec.PodDisruptionBudget, r.K8sClient); err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	return intctrlutil.Reconciled()
}

func (r *RedisSentinelReconciler) reconcileService(ctx context.Context, instance *rsvb2.RedisSentinel) (ctrl.Result, error) {
	if err := k8sutils.CreateRedisSentinelService(ctx, instance, r.K8sClient); err != nil {
		return intctrlutil.RequeueE(ctx, err, "")
	}
	return intctrlutil.Reconciled()
}

func configSourceKeys(instance *rsvb2.RedisSentinel) []string {
	var configMap *string
	if config := instance.Spec.RedisSentinelConfig; config != nil {
		configMap = config.AdditionalSentinelConfig
	}
	secrets := common.ReferencedSecrets(instance.Spec.TLS, nil, instance.Spec.KubernetesConfig.ExistingPasswordSecret)
	return common.ConfigSourceKeys(secrets, configMap)
}

// SetupWithManager sets up the controller with the Manager.
func (r *RedisSentinelReconciler) SetupWithManager(mgr ctrl.Manager, opts controller.Options) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&rsvb2.RedisSentinel{}).
		Owns(&appsv1.StatefulSet{}).
		WithOptions(opts).
		Watches(&rrvb2.RedisReplication{}, r.ReplicationWatcher)
	if err := common.WatchConfigSources(mgr, b, &rsvb2.RedisSentinel{}, &rsvb2.RedisSentinelList{}, configSourceKeys); err != nil {
		return err
	}
	return b.Complete(r)
}
