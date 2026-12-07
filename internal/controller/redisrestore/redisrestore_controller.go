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
	"errors"
	"fmt"
	"strings"
	"time"

	rvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redis/v1beta2"
	redisv1alpha1 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisbackup/v1alpha1"
	rcvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/rediscluster/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	rsvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redissentinel/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/backuputil"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	intctrlutil "github.com/OT-CONTAINER-KIT/redis-operator/internal/controllerutil"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const (
	RedisRestoreFinalizer = "redisrestore.redis.redis.opstreelabs.in/finalizer"

	scaleDownTimeout     = 5 * time.Minute
	readyTimeout         = 10 * time.Minute
	replicaSyncTimeout   = 10 * time.Minute
	rollbackTimeout      = 5 * time.Minute
	clusterFormTimeout   = 3 * time.Minute
	pollInterval         = 2 * time.Second
	validationRetryDelay = 30 * time.Second
)

// Reconciler reconciles a RedisRestore object.
type Reconciler struct {
	client.Client
	K8sClient  kubernetes.Interface
	RESTConfig *rest.Config
}

// Reconcile runs a restore at most once per spec generation: it is
// destructive, so a failure is terminal until the spec changes.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	instance := &redisv1alpha1.RedisRestore{}
	if err := r.Get(ctx, req.NamespacedName, instance); err != nil {
		return intctrlutil.RequeueECheck(ctx, err, "failed to get RedisRestore instance")
	}
	if instance.GetDeletionTimestamp() != nil {
		return r.finalize(ctx, instance)
	}
	if !controllerutil.ContainsFinalizer(instance, RedisRestoreFinalizer) {
		controllerutil.AddFinalizer(instance, RedisRestoreFinalizer)
		if err := r.Update(ctx, instance); err != nil {
			return intctrlutil.RequeueE(ctx, err, "failed to add finalizer")
		}
		return intctrlutil.Requeue()
	}

	switch instance.Status.Phase {
	case redisv1alpha1.RestorePhaseCompleted:
		return intctrlutil.Reconciled()
	case redisv1alpha1.RestorePhaseFailed:
		if instance.Status.ObservedGeneration == instance.Generation {
			return intctrlutil.Reconciled()
		}
	case redisv1alpha1.RestorePhaseRunning:
		// Running with a checkpoint: the operator restarted mid-restore and
		// its deferred rollback never ran.
		if instance.Status.Rollback != nil {
			return r.recoverInterrupted(ctx, instance)
		}
	}
	return r.runRestore(ctx, instance)
}

func (r *Reconciler) finalize(ctx context.Context, instance *redisv1alpha1.RedisRestore) (ctrl.Result, error) {
	if controllerutil.ContainsFinalizer(instance, RedisRestoreFinalizer) {
		controllerutil.RemoveFinalizer(instance, RedisRestoreFinalizer)
		if err := r.Update(ctx, instance); err != nil {
			return intctrlutil.RequeueE(ctx, err, "failed to remove finalizer")
		}
	}
	return intctrlutil.Reconciled()
}

func (r *Reconciler) runRestore(ctx context.Context, instance *redisv1alpha1.RedisRestore) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	if err := r.validateSpec(ctx, instance); err != nil {
		logger.Error(err, "RedisRestore spec validation failed")
		// Not terminal: the Secret or target may not exist yet.
		if statusErr := r.markFailed(ctx, instance, err.Error(), false); statusErr != nil {
			return intctrlutil.RequeueE(ctx, statusErr, "failed to update status")
		}
		return ctrl.Result{RequeueAfter: validationRetryDelay}, nil
	}
	if err := r.setPhase(ctx, instance, redisv1alpha1.RestorePhaseRunning, "Restore is in progress"); err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to set Running phase")
	}
	if err := r.performRestore(ctx, instance); err != nil {
		logger.Error(err, "Restore failed")
		return ctrl.Result{}, r.markFailed(ctx, instance, fmt.Sprintf("Restore failed: %v", err), true)
	}
	if err := r.updateStatus(ctx, instance, func(cur *redisv1alpha1.RedisRestore) {
		now := metav1.NewTime(time.Now().UTC())
		cur.Status.Phase = redisv1alpha1.RestorePhaseCompleted
		cur.Status.Message = "Restore completed successfully"
		cur.Status.RestoreCompletedTime = &now
		cur.Status.ObservedGeneration = cur.Generation
		cur.Status.Rollback = nil
		setReady(cur, metav1.ConditionTrue, "RestoreSucceeded", cur.Status.Message)
	}); err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to update status to Completed")
	}
	logger.Info("RedisRestore completed successfully")
	return intctrlutil.Reconciled()
}

func (r *Reconciler) validateSpec(ctx context.Context, instance *redisv1alpha1.RedisRestore) error {
	if instance.Spec.RedisClusterName == "" {
		return fmt.Errorf("spec.redisClusterName must not be empty")
	}
	if instance.Spec.StorageType != redisv1alpha1.StorageTypeS3 {
		return fmt.Errorf("unsupported storageType %q — currently supported: s3", instance.Spec.StorageType)
	}
	cfg := instance.Spec.S3
	if cfg == nil {
		return fmt.Errorf("spec.s3 is required when storageType is 's3'")
	}
	if cfg.SecretName == "" {
		return fmt.Errorf("spec.s3.secretName must not be empty")
	}
	if _, _, err := backuputil.ReadS3Credentials(ctx, r.K8sClient, instance.Namespace, cfg.SecretName); err != nil {
		return err
	}
	if _, _, err := backuputil.ParseS3URI(instance.Spec.BackupLocation, cfg.Bucket); err != nil {
		return err
	}
	_, _, err := r.resolveTargets(ctx, instance)
	return err
}

func (r *Reconciler) resolveTargets(ctx context.Context, instance *redisv1alpha1.RedisRestore) (backuputil.TargetKind, []backuputil.Target, error) {
	kind, err := backuputil.ResolveKind(ctx, r.Client, instance.Namespace,
		instance.Spec.RedisClusterName, backuputil.TargetKind(instance.Spec.TargetKind))
	if err != nil {
		return "", nil, err
	}
	targets, err := backuputil.Resolve(ctx, r.Client, instance.Namespace, instance.Spec.RedisClusterName, kind)
	return kind, targets, err
}

func (r *Reconciler) s3Client(ctx context.Context, instance *redisv1alpha1.RedisRestore, bucket string) (*s3.Client, error) {
	cfg := instance.Spec.S3
	accessKey, secretKey, err := backuputil.ReadS3Credentials(ctx, r.K8sClient, instance.Namespace, cfg.SecretName)
	if err != nil {
		return nil, err
	}
	return backuputil.NewS3Client(ctx, backuputil.S3Params{
		Bucket: bucket, Region: cfg.Region, Endpoint: cfg.Endpoint,
		AccessKey: accessKey, SecretKey: secretKey,
	})
}

// recoverInterrupted handles a restore the operator restarted in the middle
// of. Before the destructive step the checkpointed changes are undone. After
// it the archive is the only copy, so nothing is touched and the target stays
// suspended for manual recovery.
func (r *Reconciler) recoverInterrupted(ctx context.Context, instance *redisv1alpha1.RedisRestore) (ctrl.Result, error) {
	rb := instance.Status.Rollback
	kind := backuputil.TargetKind(rb.TargetKind)
	if rb.Destructive {
		msg := fmt.Sprintf("Restore failed: the operator restarted after the target's data had already been replaced. "+
			"%s %q is left suspended with its skip-reconcile annotation set; verify the restored data by hand, "+
			"then remove the annotation to hand it back to its controller", kind, instance.Spec.RedisClusterName)
		log.FromContext(ctx).Error(nil, "interrupted restore found past its point of no return; leaving target suspended")
		return ctrl.Result{}, r.markFailed(ctx, instance, msg, true)
	}

	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	problems := r.rollback(rbCtx, instance, rb)
	msg := "Restore failed: the operator restarted mid-restore before any data was changed; the target was rolled back. Edit the spec to retry"
	if len(problems) > 0 {
		msg = fmt.Sprintf("%s. Rollback was incomplete: %s", msg, strings.Join(problems, "; "))
	}
	return ctrl.Result{}, r.markFailed(ctx, instance, msg, true)
}

// rollback undoes a checkpoint and returns what could not be undone.
func (r *Reconciler) rollback(ctx context.Context, instance *redisv1alpha1.RedisRestore, rb *redisv1alpha1.RestoreRollbackState) []string {
	ns, owner := instance.Namespace, string(instance.UID)
	var problems []string
	note := func(what string, err error) {
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", what, err))
		}
	}
	for name, size := range rb.StatefulSetReplicas {
		note("scale "+name, r.scale(ctx, ns, name, size))
	}
	for name, size := range rb.SentinelReplicas {
		if size > 0 {
			note("scale sentinel "+name, r.scale(ctx, ns, name, size))
		}
	}
	for _, name := range rb.SentinelsAnnotated {
		note("clear skip-reconcile on RedisSentinel "+name, r.clearSkip(ctx, backuputil.KindRedisSentinel, ns, name, owner))
	}
	if rb.Annotated {
		kind := backuputil.TargetKind(rb.TargetKind)
		note(fmt.Sprintf("clear skip-reconcile on %s %s", kind, instance.Spec.RedisClusterName),
			r.clearSkip(ctx, kind, ns, instance.Spec.RedisClusterName, owner))
	}
	return problems
}

// errHeldByOther reports a skip-reconcile annotation another owner set.
var errHeldByOther = errors.New("annotation is held by another owner and was left in place")

// clearSkip removes our skip-reconcile annotation, and reports one held by
// someone else rather than removing it.
func (r *Reconciler) clearSkip(ctx context.Context, kind backuputil.TargetKind, ns, name, owner string) error {
	_, heldBy, err := r.setSkipReconcile(ctx, kind, ns, name, owner, false)
	if err == nil && heldBy != "" && heldBy != owner {
		return fmt.Errorf("%w (%s)", errHeldByOther, heldBy)
	}
	return err
}

// setSkipReconcile sets or clears the owning controller's skip-reconcile
// annotation, tagged with the restore's UID. heldBy names the owner of an
// annotation that someone else already set.
func (r *Reconciler) setSkipReconcile(ctx context.Context, kind backuputil.TargetKind, namespace, name, owner string, on bool) (changed bool, heldBy string, err error) {
	annotation, ok := backuputil.SkipReconcileAnnotation(kind)
	obj := objectFor(kind)
	if !ok || obj == nil {
		return false, "", fmt.Errorf("unsupported kind %q", kind)
	}
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, obj); err != nil {
			return err
		}
		annotations := obj.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		changed, heldBy = toggleSkip(annotations, annotation, owner, on)
		if !changed {
			return nil
		}
		obj.SetAnnotations(annotations)
		return r.Update(ctx, obj)
	})
	return changed, heldBy, err
}

func objectFor(kind backuputil.TargetKind) client.Object {
	switch kind {
	case backuputil.KindRedis:
		return &rvb2.Redis{}
	case backuputil.KindRedisReplication:
		return &rrvb2.RedisReplication{}
	case backuputil.KindRedisCluster:
		return &rcvb2.RedisCluster{}
	case backuputil.KindRedisSentinel:
		return &rsvb2.RedisSentinel{}
	}
	return nil
}

// toggleSkip edits annotations in place. It never takes over or removes an
// annotation another owner (or a user) set.
func toggleSkip(annotations map[string]string, annotation, owner string, on bool) (changed bool, heldBy string) {
	_, present := annotations[annotation]
	held := annotations[backuputil.RestoreOwnerAnnotation]
	switch {
	case on && annotations[annotation] == "true":
		return false, held
	case on:
		annotations[annotation] = "true"
		annotations[backuputil.RestoreOwnerAnnotation] = owner
		return true, ""
	case !present:
		return false, ""
	case held != "" && held != owner:
		return false, held
	}
	delete(annotations, annotation)
	delete(annotations, backuputil.RestoreOwnerAnnotation)
	return true, ""
}

func (r *Reconciler) scale(ctx context.Context, namespace, name string, replicas int32) error {
	sts := r.K8sClient.AppsV1().StatefulSets(namespace)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		scale, err := sts.GetScale(ctx, name, metav1.GetOptions{})
		if err != nil || scale.Spec.Replicas == replicas {
			return err
		}
		scale.Spec.Replicas = replicas
		_, err = sts.UpdateScale(ctx, name, scale, metav1.UpdateOptions{})
		return err
	})
}

// waitScaledDown waits for a StatefulSet to reach zero pods, failing fast if
// its owning controller scales it back up.
func (r *Reconciler) waitScaledDown(ctx context.Context, namespace, name string) error {
	err := backuputil.Poll(ctx, pollInterval, scaleDownTimeout, func() (bool, error) {
		sts, err := r.K8sClient.AppsV1().StatefulSets(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, fmt.Errorf("failed to check statefulset %q: %w", name, err)
		}
		if sts.Spec.Replicas != nil && *sts.Spec.Replicas != 0 {
			return false, fmt.Errorf("statefulset %q was scaled back to %d while waiting for it to stop; "+
				"the owning controller is still reconciling it", name, *sts.Spec.Replicas)
		}
		return sts.Status.Replicas == 0, nil
	})
	if errors.Is(err, backuputil.ErrPollTimeout) {
		return fmt.Errorf("timed out after %s waiting for statefulset %q to scale down", scaleDownTimeout, name)
	}
	return err
}

func (r *Reconciler) waitAllReady(ctx context.Context, x *backuputil.Executor, targets []backuputil.Target) error {
	for _, t := range targets {
		if err := r.waitPodReady(ctx, x, t); err != nil {
			return err
		}
	}
	return nil
}

// waitPodReady waits for the Redis container itself to be Ready and answer
// PING. A sidecar without a readiness probe (the exporter) is Ready at once
// and says nothing about Redis.
func (r *Reconciler) waitPodReady(ctx context.Context, x *backuputil.Executor, t backuputil.Target) error {
	err := backuputil.Poll(ctx, pollInterval, readyTimeout, func() (bool, error) {
		pod, err := r.K8sClient.CoreV1().Pods(t.Namespace).Get(ctx, t.Pod, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("failed to get pod %q: %w", t.Pod, err)
		}
		ready, err := containerReady(pod, t.Container)
		if err != nil || !ready {
			return false, err
		}
		pong, pingErr := x.RedisCLI(ctx, t, "PING")
		return pingErr == nil && pong == "PONG", nil
	})
	if errors.Is(err, backuputil.ErrPollTimeout) {
		return fmt.Errorf("timed out after %s waiting for pod %q container %q to become ready and answer PING",
			readyTimeout, t.Pod, t.Container)
	}
	return err
}

// containerReady reports whether the named container is Ready, failing at
// once on a crash loop instead of waiting out the timeout.
func containerReady(pod *corev1.Pod, container string) (bool, error) {
	if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
		return false, nil
	}
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name != container {
			continue
		}
		if c.State.Waiting != nil && c.State.Waiting.Reason == "CrashLoopBackOff" {
			reason := c.State.Waiting.Message
			if term := c.LastTerminationState.Terminated; term != nil {
				reason = fmt.Sprintf("exit %d: %s", term.ExitCode, strings.TrimSpace(term.Message))
			}
			return false, fmt.Errorf("container %q in pod %q is crash-looping (%s)", container, pod.Name, reason)
		}
		return c.Ready, nil
	}
	return false, nil
}

// restartPods deletes the pods and waits for Redis to answer in each.
func (r *Reconciler) restartPods(ctx context.Context, x *backuputil.Executor, pods []backuputil.Target) error {
	for _, t := range pods {
		if err := r.K8sClient.CoreV1().Pods(t.Namespace).Delete(ctx, t.Pod, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to restart pod %q: %w", t.Pod, err)
		}
	}
	// A deleted pod can still report Ready for a moment.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(pollInterval):
	}
	return r.waitAllReady(ctx, x, pods)
}

func (r *Reconciler) podIP(ctx context.Context, namespace, name string) (string, error) {
	pod, err := r.K8sClient.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to get %s: %w", name, err)
	}
	if pod.Status.PodIP == "" {
		return "", fmt.Errorf("pod %s has no IP", name)
	}
	return pod.Status.PodIP, nil
}

// setRoleLabels sets the redis-role labels the <name>-master Service selects
// on, which the suspended controller would otherwise maintain.
func (r *Reconciler) setRoleLabels(ctx context.Context, namespace string, master backuputil.Target, replicas []backuputil.Target) error {
	set := func(pod, role string) error {
		patch := fmt.Appendf(nil, `{"metadata":{"labels":{%q:%q}}}`, common.RedisRoleLabelKey, role)
		if _, err := r.K8sClient.CoreV1().Pods(namespace).Patch(ctx, pod, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("failed to label %s as %s: %w", pod, role, err)
		}
		return nil
	}
	if err := set(master.Pod, common.RedisRoleLabelMaster); err != nil {
		return err
	}
	for _, t := range replicas {
		if err := set(t.Pod, common.RedisRoleLabelSlave); err != nil {
			return err
		}
	}
	return nil
}

// setReplicationMaster points the CR's status at the restored master, so the
// replication controller does not fall back to a stale value.
func (r *Reconciler) setReplicationMaster(ctx context.Context, namespace, name, masterPod string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur := &rrvb2.RedisReplication{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, cur); err != nil {
			return err
		}
		if cur.Status.MasterNode == masterPod {
			return nil
		}
		cur.Status.MasterNode = masterPod
		return r.Status().Update(ctx, cur)
	})
}

func (r *Reconciler) updateStatus(ctx context.Context, instance *redisv1alpha1.RedisRestore, mutate func(*redisv1alpha1.RedisRestore)) error {
	key := client.ObjectKeyFromObject(instance)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur := &redisv1alpha1.RedisRestore{}
		if err := r.Get(ctx, key, cur); err != nil {
			return err
		}
		mutate(cur)
		if err := r.Status().Update(ctx, cur); err != nil {
			return err
		}
		cur.DeepCopyInto(instance)
		return nil
	})
}

func (r *Reconciler) setPhase(ctx context.Context, instance *redisv1alpha1.RedisRestore, phase redisv1alpha1.RestorePhase, msg string) error {
	if instance.Status.Phase == phase && instance.Status.Message == msg {
		return nil
	}
	return r.updateStatus(ctx, instance, func(cur *redisv1alpha1.RedisRestore) {
		cur.Status.Phase = phase
		cur.Status.Message = msg
	})
}

// markFailed records a failure; terminal ones stamp ObservedGeneration so the
// restore is not retried until the spec changes.
func (r *Reconciler) markFailed(ctx context.Context, instance *redisv1alpha1.RedisRestore, reason string, terminal bool) error {
	return r.updateStatus(ctx, instance, func(cur *redisv1alpha1.RedisRestore) {
		cur.Status.Phase = redisv1alpha1.RestorePhaseFailed
		cur.Status.Message = reason
		if terminal {
			cur.Status.ObservedGeneration = cur.Generation
		}
		setReady(cur, metav1.ConditionFalse, "RestoreFailed", reason)
	})
}

func setReady(cur *redisv1alpha1.RedisRestore, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&cur.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: status, ObservedGeneration: cur.Generation, Reason: reason, Message: msg,
	})
}

// SetupWithManager registers this controller with the controller manager.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager, opts controller.Options) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&redisv1alpha1.RedisRestore{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WithOptions(opts).
		Complete(r)
}
