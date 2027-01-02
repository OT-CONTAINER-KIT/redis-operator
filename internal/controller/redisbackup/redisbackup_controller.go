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

package redisbackup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	redisv1alpha1 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisbackup/v1alpha1"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/backuputil"
	intctrlutil "github.com/OT-CONTAINER-KIT/redis-operator/internal/controllerutil"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	RedisBackupFinalizer = "redisbackup.redis.redis.opstreelabs.in/finalizer"

	snapshotTimeout      = 10 * time.Minute
	validationRetryDelay = 30 * time.Second
	releaseTimeout       = 30 * time.Second
)

// Reconciler reconciles a RedisBackup object.
type Reconciler struct {
	client.Client
	K8sClient  kubernetes.Interface
	RESTConfig *rest.Config

	// backupFn replaces performBackup in tests, which have no Redis or S3.
	backupFn func(ctx context.Context, instance *redisv1alpha1.RedisBackup) (string, error)
}

// Reconcile takes a backup exactly once, then only enforces its retention.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	instance := &redisv1alpha1.RedisBackup{}
	if err := r.Get(ctx, req.NamespacedName, instance); err != nil {
		return intctrlutil.RequeueECheck(ctx, err, "failed to get RedisBackup instance")
	}
	if instance.GetDeletionTimestamp() != nil {
		return r.finalize(ctx, instance)
	}
	if !controllerutil.ContainsFinalizer(instance, RedisBackupFinalizer) {
		controllerutil.AddFinalizer(instance, RedisBackupFinalizer)
		if err := r.Update(ctx, instance); err != nil {
			return intctrlutil.RequeueE(ctx, err, "failed to add finalizer")
		}
		return intctrlutil.Requeue()
	}
	if instance.Status.Phase == redisv1alpha1.BackupPhaseCompleted {
		return r.reconcileRetention(ctx, instance)
	}
	return r.runBackup(ctx, instance)
}

func (r *Reconciler) finalize(ctx context.Context, instance *redisv1alpha1.RedisBackup) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(instance, RedisBackupFinalizer) {
		return intctrlutil.Reconciled()
	}
	// Storage cleanup never blocks deletion.
	if err := r.cleanup(ctx, instance); err != nil {
		log.FromContext(ctx).Error(err, "backup cleanup failed; removing finalizer anyway")
	}
	controllerutil.RemoveFinalizer(instance, RedisBackupFinalizer)
	if err := r.Update(ctx, instance); err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to remove finalizer")
	}
	return intctrlutil.Reconciled()
}

func (r *Reconciler) runBackup(ctx context.Context, instance *redisv1alpha1.RedisBackup) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	if err := r.validateSpec(ctx, instance); err != nil {
		logger.Error(err, "RedisBackup spec validation failed")
		if statusErr := r.markFailed(ctx, instance, err.Error()); statusErr != nil {
			return intctrlutil.RequeueE(ctx, statusErr, "failed to update status")
		}
		return ctrl.Result{RequeueAfter: validationRetryDelay}, nil
	}
	if err := r.setPhase(ctx, instance, redisv1alpha1.BackupPhaseRunning, "Backup is in progress"); err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to set Running phase")
	}

	location, err := r.backup(ctx, instance)
	if err != nil {
		logger.Error(err, "Backup execution failed")
		if statusErr := r.markFailed(ctx, instance, fmt.Sprintf("Backup failed: %v", err)); statusErr != nil {
			return intctrlutil.RequeueE(ctx, statusErr, "failed to update status")
		}
		// Retried with backoff; the generation predicate means nothing else
		// would ever re-run it.
		return ctrl.Result{}, err
	}

	if err := r.updateStatus(ctx, instance, func(cur *redisv1alpha1.RedisBackup) {
		now := metav1.NewTime(time.Now().UTC())
		cur.Status.Phase = redisv1alpha1.BackupPhaseCompleted
		cur.Status.Message = "Backup completed successfully"
		cur.Status.BackupLocation = location
		cur.Status.LastBackupTime = &now
		setReady(cur, metav1.ConditionTrue, "BackupSucceeded", fmt.Sprintf("Backup completed: %s", location))
	}); err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to update status to Completed")
	}
	logger.Info("RedisBackup completed successfully", "location", location)
	// The Completed status write is filtered by the generation predicate, so
	// this is the only chance to schedule the retention expiry.
	return r.reconcileRetention(ctx, instance)
}

// reconcileRetention deletes a completed backup's objects once retentionDays
// (0 = keep forever) has elapsed.
func (r *Reconciler) reconcileRetention(ctx context.Context, instance *redisv1alpha1.RedisBackup) (ctrl.Result, error) {
	if instance.Spec.RetentionDays <= 0 || instance.Status.ExpiredTime != nil || instance.Status.LastBackupTime == nil {
		return intctrlutil.Reconciled()
	}
	expiry := instance.Status.LastBackupTime.Add(time.Duration(instance.Spec.RetentionDays) * 24 * time.Hour)
	if remaining := time.Until(expiry); remaining > 0 {
		return intctrlutil.RequeueAfter(ctx, remaining, "backup retention not yet reached", "expiresAt", expiry.UTC().Format(time.RFC3339))
	}
	deleted, err := r.deleteObjects(ctx, instance)
	if err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to delete expired backup objects")
	}

	location := instance.Status.BackupLocation
	msg := fmt.Sprintf("Backup expired after %d day(s); %d object(s) deleted from %s", instance.Spec.RetentionDays, deleted, location)
	if err := r.updateStatus(ctx, instance, func(cur *redisv1alpha1.RedisBackup) {
		now := metav1.NewTime(time.Now().UTC())
		cur.Status.ExpiredTime = &now
		cur.Status.BackupLocation = ""
		cur.Status.Message = msg
		meta.SetStatusCondition(&cur.Status.Conditions, metav1.Condition{
			Type: "Expired", Status: metav1.ConditionTrue, ObservedGeneration: cur.Generation,
			Reason: "RetentionElapsed", Message: msg,
		})
	}); err != nil {
		return intctrlutil.RequeueE(ctx, err, "failed to record expiry")
	}
	log.FromContext(ctx).Info("Backup expired and deleted", "location", location, "objects", deleted)
	return intctrlutil.Reconciled()
}

// cleanup deletes this backup's objects on resource deletion, but only when
// cleanupPolicy is Delete: the stored copy may be the only one.
func (r *Reconciler) cleanup(ctx context.Context, instance *redisv1alpha1.RedisBackup) error {
	if instance.Spec.CleanupPolicy != redisv1alpha1.CleanupPolicyDelete {
		return nil
	}
	n, err := r.deleteObjects(ctx, instance)
	if err == nil {
		log.FromContext(ctx).Info("Deleted backup objects", "count", n)
	}
	return err
}

// deleteObjects deletes the archive status records, if any was written.
func (r *Reconciler) deleteObjects(ctx context.Context, instance *redisv1alpha1.RedisBackup) (int, error) {
	if instance.Status.BackupLocation == "" || instance.Spec.S3 == nil {
		return 0, nil
	}
	return r.deleteLocation(ctx, instance, instance.Status.BackupLocation)
}

func (r *Reconciler) deleteLocation(ctx context.Context, instance *redisv1alpha1.RedisBackup, location string) (int, error) {
	bucket, prefix, err := backuputil.ParseS3URI(location, "")
	if err != nil {
		return 0, err
	}
	s3c, err := r.s3Client(ctx, instance)
	if err != nil {
		return 0, err
	}
	return backuputil.DeletePrefix(ctx, s3c, bucket, prefix)
}

func (r *Reconciler) validateSpec(ctx context.Context, instance *redisv1alpha1.RedisBackup) error {
	if instance.Spec.RedisClusterName == "" {
		return fmt.Errorf("spec.redisClusterName must not be empty")
	}
	if instance.Spec.Schedule != "" {
		return fmt.Errorf("spec.schedule is not implemented; remove it and create RedisBackup resources from a CronJob instead")
	}
	if err := r.validateS3(ctx, instance); err != nil {
		return err
	}
	_, err := r.resolveTargets(ctx, instance)
	return err
}

func (r *Reconciler) validateS3(ctx context.Context, instance *redisv1alpha1.RedisBackup) error {
	if instance.Spec.StorageType != redisv1alpha1.StorageTypeS3 {
		return fmt.Errorf("unsupported storageType %q — currently supported: s3", instance.Spec.StorageType)
	}
	cfg := instance.Spec.S3
	switch {
	case cfg == nil:
		return fmt.Errorf("spec.s3 is required when storageType is 's3'")
	case cfg.Bucket == "":
		return fmt.Errorf("spec.s3.bucket must not be empty")
	case cfg.Region == "":
		return fmt.Errorf("spec.s3.region must not be empty")
	case cfg.SecretName == "":
		return fmt.Errorf("spec.s3.secretName must not be empty")
	}
	_, _, err := backuputil.ReadS3Credentials(ctx, r.K8sClient, instance.Namespace, cfg.SecretName)
	return err
}

func (r *Reconciler) resolveTargets(ctx context.Context, instance *redisv1alpha1.RedisBackup) ([]backuputil.Target, error) {
	kind, err := backuputil.ResolveKind(ctx, r.Client, instance.Namespace,
		instance.Spec.RedisClusterName, backuputil.TargetKind(instance.Spec.TargetKind))
	if err != nil {
		return nil, err
	}
	return backuputil.Resolve(ctx, r.Client, instance.Namespace, instance.Spec.RedisClusterName, kind)
}

func (r *Reconciler) s3Client(ctx context.Context, instance *redisv1alpha1.RedisBackup) (*s3.Client, error) {
	cfg := instance.Spec.S3
	accessKey, secretKey, err := backuputil.ReadS3Credentials(ctx, r.K8sClient, instance.Namespace, cfg.SecretName)
	if err != nil {
		return nil, err
	}
	return backuputil.NewS3Client(ctx, backuputil.S3Params{
		Bucket: cfg.Bucket, Region: cfg.Region, Endpoint: cfg.Endpoint,
		AccessKey: accessKey, SecretKey: secretKey,
	})
}

func (r *Reconciler) backup(ctx context.Context, instance *redisv1alpha1.RedisBackup) (string, error) {
	if r.backupFn != nil {
		return r.backupFn(ctx, instance)
	}
	return r.performBackup(ctx, instance)
}

// destinationPrefix is keyed on the resource UID so a retry overwrites its
// own earlier attempt and cleanup finds exactly what this resource wrote.
func destinationPrefix(instance *redisv1alpha1.RedisBackup) string {
	return fmt.Sprintf("backups/%s/%s-%s", instance.Spec.RedisClusterName, instance.Name, instance.UID)
}

// performBackup snapshots every shard and uploads the archive.
func (r *Reconciler) performBackup(ctx context.Context, instance *redisv1alpha1.RedisBackup) (string, error) {
	x := &backuputil.Executor{K8sClient: r.K8sClient, RESTConfig: r.RESTConfig}
	targets, err := r.resolveTargets(ctx, instance)
	if err != nil {
		return "", err
	}
	primaries, err := backupSources(ctx, x, targets)
	if err != nil {
		return "", err
	}

	tmpDir, err := os.MkdirTemp("", "redis-backup-*")
	if err != nil {
		return "", fmt.Errorf("failed to create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	manifest := backuputil.Manifest{
		Version:   backuputil.ManifestVersion,
		Kind:      primaries[0].Kind,
		OwnerName: instance.Spec.RedisClusterName,
		Shards:    len(primaries),
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	for _, t := range primaries {
		layout, err := backupShard(ctx, x, t, filepath.Join(tmpDir, fmt.Sprintf("shard-%d", t.Shard), "data"))
		if err != nil {
			return "", fmt.Errorf("shard %d (%s): %w", t.Shard, t.Pod, err)
		}
		manifest.PerShard = append(manifest.PerShard, layout)
	}
	return r.upload(ctx, instance, tmpDir, manifest)
}

// backupSources returns the pods to read from: the real replication master
// (pod-0 may be a stale replica), or every cluster leader, refusing a leader
// that has failed over to replica.
func backupSources(ctx context.Context, x *backuputil.Executor, targets []backuputil.Target) ([]backuputil.Target, error) {
	switch targets[0].Kind {
	case backuputil.KindRedisReplication:
		var err error
		targets, err = backuputil.ResolveReplicationPrimary(targets, func(t backuputil.Target) (string, int, error) {
			return x.ReplicationRole(ctx, t)
		})
		if err != nil {
			return nil, err
		}
	case backuputil.KindRedisCluster:
		for _, t := range backuputil.Primaries(targets) {
			isMaster, err := x.IsMaster(ctx, t)
			if err != nil {
				return nil, fmt.Errorf("shard %d (%s): %w", t.Shard, t.Pod, err)
			}
			if !isMaster {
				return nil, fmt.Errorf("shard %d: leader pod %s is currently a replica (the cluster has failed over); "+
					"run `redis-cli --cluster failover` on it or wait for the operator to restore leadership, then retry", t.Shard, t.Pod)
			}
		}
	}
	return backuputil.Primaries(targets), nil
}

// backupShard snapshots one pod and copies its persistence files into dataDir.
func backupShard(ctx context.Context, x *backuputil.Executor, t backuputil.Target, dataDir string) (layout backuputil.Layout, err error) {
	if err = os.MkdirAll(dataDir, 0o750); err != nil {
		return layout, err
	}
	if layout, err = x.DiscoverLayout(ctx, t); err != nil {
		return layout, err
	}
	if layout.AppendOnly {
		release, pinErr := x.PinAOF(ctx, t)
		if pinErr != nil {
			return layout, pinErr
		}
		// Leaving automatic rewrites off on a live server is worse than a
		// failed backup, so a failed release fails the backup.
		defer func() {
			relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
			defer cancel()
			err = errors.Join(err, release(relCtx))
		}()
	}
	if err = x.Snapshot(ctx, t, layout, snapshotTimeout); err != nil {
		return layout, err
	}
	if err = copyShardFiles(ctx, x, t, layout, dataDir); err != nil {
		return layout, err
	}
	err = x.CaptureShardInfo(ctx, t, &layout)
	return layout, err
}

// copyShardFiles copies the persistence files, and fails if the AOF was
// rewritten while they were read: the copied manifest may then list files
// the copy does not hold. A failed backup is retried.
func copyShardFiles(ctx context.Context, x *backuputil.Executor, t backuputil.Target, l backuputil.Layout, dataDir string) error {
	before, tracked, err := x.AOFGeneration(ctx, t)
	if err != nil {
		return err
	}
	present, err := presentEntries(ctx, x, t, l)
	if err != nil {
		return err
	}
	if err := x.CopyFrom(ctx, t, l.Dir, present, dataDir); err != nil {
		return err
	}
	if !l.AppendOnly || !tracked {
		return nil
	}
	after, _, err := x.AOFGeneration(ctx, t)
	if err != nil {
		return err
	}
	if after != before {
		return fmt.Errorf("the AOF was rewritten while it was being copied (aof_rewrites/in_progress %s -> %s)", before, after)
	}
	return nil
}

// presentEntries returns the persistence files that exist. A missing AOF is
// fatal (it is what Redis loads); a missing RDB is tolerated.
func presentEntries(ctx context.Context, x *backuputil.Executor, t backuputil.Target, l backuputil.Layout) ([]string, error) {
	var present []string
	for _, name := range l.DataEntries() {
		switch {
		case x.FileExists(ctx, t, filepath.Join(l.Dir, name)):
			present = append(present, name)
		case name != l.DBFilename:
			return nil, fmt.Errorf("expected %s in %s but it is missing", name, l.Dir)
		}
	}
	if len(present) == 0 {
		return nil, fmt.Errorf("no persistence files found in %s", l.Dir)
	}
	return present, nil
}

// upload writes the manifest and uploads the archive, manifest last.
func (r *Reconciler) upload(ctx context.Context, instance *redisv1alpha1.RedisBackup, tmpDir string, manifest backuputil.Manifest) (string, error) {
	var err error
	if manifest.Files, err = backuputil.InventoryFiles(tmpDir); err != nil {
		return "", fmt.Errorf("failed to inventory backup files: %w", err)
	}
	blob, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", fmt.Errorf("failed to encode manifest: %w", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, backuputil.ManifestFile), blob, 0o600); err != nil {
		return "", fmt.Errorf("failed to write manifest: %w", err)
	}

	bucket, prefix := instance.Spec.S3.Bucket, destinationPrefix(instance)
	location := fmt.Sprintf("s3://%s/%s", bucket, prefix)
	if err := r.recordDestination(ctx, instance, location); err != nil {
		return "", err
	}
	s3c, err := r.s3Client(ctx, instance)
	if err != nil {
		return "", err
	}
	// A stale manifest from an earlier attempt would make a half-written
	// retry look complete.
	if _, err := backuputil.DeletePrefix(ctx, s3c, bucket, prefix); err != nil {
		return "", fmt.Errorf("failed to clear the previous attempt at %s: %w", location, err)
	}
	if err := backuputil.UploadDir(ctx, s3c, bucket, prefix, tmpDir, backuputil.ManifestFile); err != nil {
		return "", err
	}
	log.FromContext(ctx).Info("Backup uploaded", "location", location, "shards", manifest.Shards)
	return location, nil
}

// recordDestination stores where this attempt uploads before it starts, so
// retention and cleanup delete what was written rather than a prefix
// recomputed from a spec edited since. A failed earlier attempt under a
// different destination is removed first.
func (r *Reconciler) recordDestination(ctx context.Context, instance *redisv1alpha1.RedisBackup, location string) error {
	if prev := instance.Status.BackupLocation; prev != "" && prev != location {
		if _, err := r.deleteLocation(ctx, instance, prev); err != nil {
			return fmt.Errorf("failed to clear the previous attempt at %s: %w", prev, err)
		}
	}
	if err := r.updateStatus(ctx, instance, func(cur *redisv1alpha1.RedisBackup) {
		cur.Status.BackupLocation = location
	}); err != nil {
		return fmt.Errorf("failed to record the backup destination: %w", err)
	}
	return nil
}

// updateStatus re-reads the resource first, so a long reconcile does not fail
// on a stale resourceVersion.
func (r *Reconciler) updateStatus(ctx context.Context, instance *redisv1alpha1.RedisBackup, mutate func(*redisv1alpha1.RedisBackup)) error {
	key := client.ObjectKeyFromObject(instance)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur := &redisv1alpha1.RedisBackup{}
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

func (r *Reconciler) setPhase(ctx context.Context, instance *redisv1alpha1.RedisBackup, phase redisv1alpha1.BackupPhase, msg string) error {
	if instance.Status.Phase == phase && instance.Status.Message == msg {
		return nil
	}
	return r.updateStatus(ctx, instance, func(cur *redisv1alpha1.RedisBackup) {
		cur.Status.Phase = phase
		cur.Status.Message = msg
	})
}

func (r *Reconciler) markFailed(ctx context.Context, instance *redisv1alpha1.RedisBackup, reason string) error {
	return r.updateStatus(ctx, instance, func(cur *redisv1alpha1.RedisBackup) {
		cur.Status.Phase = redisv1alpha1.BackupPhaseFailed
		cur.Status.Message = reason
		setReady(cur, metav1.ConditionFalse, "BackupFailed", reason)
	})
}

func setReady(cur *redisv1alpha1.RedisBackup, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&cur.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: status, ObservedGeneration: cur.Generation, Reason: reason, Message: msg,
	})
}

// SetupWithManager registers this controller with the controller manager.
//
// Status writes must not re-trigger reconciliation, hence the generation
// predicate. There is deliberately no Secret watch: it would cache every
// Secret in the cluster; validation failures requeue instead.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager, opts controller.Options) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&redisv1alpha1.RedisBackup{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WithOptions(opts).
		Complete(r)
}
