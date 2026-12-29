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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	redisv1alpha1 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisbackup/v1alpha1"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/backuputil"
	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// restoreRun is one restore attempt against one target.
type restoreRun struct {
	r        *Reconciler
	x        *backuputil.Executor
	instance *redisv1alpha1.RedisRestore
	log      logr.Logger

	ns, name, owner string
	kind            backuputil.TargetKind
	targets         []backuputil.Target
	primaries       []backuputil.Target
	secondaries     []backuputil.Target
	manifest        backuputil.Manifest
	tmpDir          string

	// original replica counts of every StatefulSet behind the target.
	original map[string]int32
	// keepSuspended is set at the point of no return: after the old data is
	// gone a failure must not hand a half-rebuilt workload back to its
	// controller, whose recovery path can reset it.
	keepSuspended bool
	// kept lists the rollback steps skipped because keepSuspended was set.
	kept []string
}

// performRestore downloads and validates the archive, then restores it with
// the target's controllers suspended. Every change to the target is
// checkpointed into status before it is made, and undone on failure until
// the point of no return.
func (r *Reconciler) performRestore(ctx context.Context, instance *redisv1alpha1.RedisRestore) error {
	run := &restoreRun{
		r: r, instance: instance, log: log.FromContext(ctx),
		x:  &backuputil.Executor{K8sClient: r.K8sClient, RESTConfig: r.RESTConfig},
		ns: instance.Namespace, name: instance.Spec.RedisClusterName, owner: string(instance.UID),
	}
	var err error
	if run.tmpDir, err = os.MkdirTemp("", "redis-restore-*"); err != nil {
		return fmt.Errorf("failed to create temp dir: %w", err)
	}
	defer os.RemoveAll(run.tmpDir)

	if err := run.prepare(ctx); err != nil {
		return err
	}
	return run.execute(ctx)
}

// prepare resolves the target and fetches and checks the archive. Nothing on
// the target is touched yet, so any failure here is a clean refusal.
func (run *restoreRun) prepare(ctx context.Context) error {
	var err error
	if run.kind, run.targets, err = run.r.resolveTargets(ctx, run.instance); err != nil {
		return err
	}
	run.primaries = backuputil.Primaries(run.targets)
	run.secondaries = backuputil.Secondaries(run.targets)
	if err := run.fetchArchive(ctx); err != nil {
		return err
	}
	if run.manifest.Kind != run.kind {
		return fmt.Errorf("backup was taken from a %s but target %q is a %s; refusing to restore across kinds",
			run.manifest.Kind, run.name, run.kind)
	}
	if run.manifest.Shards != len(run.primaries) {
		return fmt.Errorf("backup has %d shard(s) but target %q has %d data-bearing pod(s); refusing to restore a mismatched topology",
			run.manifest.Shards, run.name, len(run.primaries))
	}
	if err := run.checkShardFiles(); err != nil {
		return err
	}
	return run.checkTargetsCompatible(ctx)
}

func (run *restoreRun) fetchArchive(ctx context.Context) error {
	cfg := run.instance.Spec.S3
	location := run.instance.Spec.BackupLocation
	bucket, prefix, err := backuputil.ParseS3URI(location, cfg.Bucket)
	if err != nil {
		return err
	}
	s3c, err := run.r.s3Client(ctx, run.instance, bucket)
	if err != nil {
		return err
	}
	n, err := backuputil.DownloadPrefix(ctx, s3c, bucket, prefix, run.tmpDir)
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("no objects found at s3://%s/%s", bucket, prefix)
	}
	run.log.Info("Downloaded backup", "objects", n, "location", location)
	if run.manifest, err = readManifest(run.tmpDir); err != nil {
		return err
	}
	if err := run.manifest.VerifyFiles(run.tmpDir); err != nil {
		return fmt.Errorf("%s: %w", location, err)
	}
	return nil
}

// checkShardFiles rejects an archive missing a shard's data before anything
// is suspended, rather than after earlier shards were wiped.
func (run *restoreRun) checkShardFiles() error {
	for i, shard := range run.manifest.PerShard {
		dataDir := run.shardDataDir(i)
		want := shard.DBFilename
		if aof := shard.AOFEntry(); aof != "" {
			want = aof
		}
		if _, err := os.Stat(filepath.Join(dataDir, want)); err != nil {
			return fmt.Errorf("backup is incomplete: shard-%d has no %s", i, want)
		}
	}
	return nil
}

// checkTargetsCompatible waits for every pod (a target mid-rollout is waited
// for, not failed) and checks each primary can load its shard.
func (run *restoreRun) checkTargetsCompatible(ctx context.Context) error {
	if err := run.r.waitAllReady(ctx, run.x, run.targets); err != nil {
		return err
	}
	for i, t := range run.primaries {
		dst, err := run.x.DiscoverLayout(ctx, t)
		if err != nil {
			return fmt.Errorf("shard %d (%s): %w", i, t.Pod, err)
		}
		if err := checkShardCompatible(t, run.manifest.PerShard[i], dst); err != nil {
			return err
		}
	}
	return nil
}

func (run *restoreRun) shardDataDir(shard int) string {
	return filepath.Join(run.tmpDir, fmt.Sprintf("shard-%d", shard), "data")
}

// execute suspends everything that could act on the target, restores, and
// undoes the suspension and scaling on the way out.
func (run *restoreRun) execute(ctx context.Context) (err error) {
	// Registered first, so it runs after every other rollback step below.
	defer func() {
		if len(run.kept) > 0 {
			err = fmt.Errorf("%w; also left in place for manual recovery: %s", err, strings.Join(run.kept, "; "))
		}
	}()
	var sentinels *sentinelSuspension
	if run.kind == backuputil.KindRedisReplication {
		// Before the replication is annotated: that write emits an event the
		// sentinel controller acts on.
		if sentinels, err = run.r.pauseSentinelControllers(ctx, run.ns, run.name, run.owner); err != nil {
			return err
		}
		defer run.undo(ctx, &err, "sentinels stay paused (skip-reconcile) with their StatefulSets at zero", sentinels.resume)
		if err = run.checkpoint(ctx, func(rb *redisv1alpha1.RestoreRollbackState) {
			rb.SentinelsAnnotated = append([]string(nil), sentinels.annotated...)
		}); err != nil {
			return err
		}
	}

	if err = run.suspendTarget(ctx); err != nil {
		return err
	}
	defer run.releaseTarget(ctx, &err)

	if err = run.stopSentinelDaemons(ctx, sentinels); err != nil {
		return err
	}
	if err = run.recordReplicas(ctx); err != nil {
		return err
	}
	defer run.undo(ctx, &err, fmt.Sprintf("StatefulSets stay as the restore scaled them (original replicas %v)", run.original),
		run.restoreReplicaCounts)

	if run.kind == backuputil.KindRedisCluster {
		return run.restoreCluster(ctx)
	}
	return run.restoreInPlace(ctx)
}

// undo runs a rollback step unless the restore failed past its point of no
// return. Then the old data is gone or half-replaced, and bringing back
// anything that was stopped (followers still holding their old volumes,
// sentinels that would fail over onto them) could let stale data win, so the
// step is skipped and named in the error instead.
func (run *restoreRun) undo(ctx context.Context, err *error, kept string, step func(context.Context) error) {
	if *err != nil && run.keepSuspended {
		run.kept = append(run.kept, kept)
		return
	}
	run.onExit(ctx, err, kept, step)
}

// onExit runs a rollback step detached from ctx's cancellation, so it still
// runs after the reconcile ends, with its own timeout; it keeps the first error.
func (run *restoreRun) onExit(ctx context.Context, err *error, what string, step func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	if stepErr := step(ctx); stepErr != nil {
		run.log.Error(stepErr, "rollback step failed", "step", what)
		if *err == nil {
			*err = stepErr
		}
	}
}

func (run *restoreRun) checkpoint(ctx context.Context, mutate func(rb *redisv1alpha1.RestoreRollbackState)) error {
	return run.r.updateStatus(ctx, run.instance, func(cur *redisv1alpha1.RedisRestore) {
		if cur.Status.Rollback == nil {
			cur.Status.Rollback = &redisv1alpha1.RestoreRollbackState{TargetKind: string(run.kind)}
		}
		mutate(cur.Status.Rollback)
	})
}

// suspendTarget sets the target's skip-reconcile annotation, refusing a
// target already paused by a user or another restore.
func (run *restoreRun) suspendTarget(ctx context.Context) error {
	changed, heldBy, err := run.r.setSkipReconcile(ctx, run.kind, run.ns, run.name, run.owner, true)
	if err != nil {
		return err
	}
	if !changed && heldBy != run.owner {
		who := "a user pause"
		if heldBy != "" {
			who = "RedisRestore " + heldBy
		}
		return fmt.Errorf("%s %q is already suspended (%s); refusing to restore a paused or already-restoring target",
			run.kind, run.name, who)
	}
	return run.checkpoint(ctx, func(rb *redisv1alpha1.RestoreRollbackState) { rb.Annotated = true })
}

func (run *restoreRun) releaseTarget(ctx context.Context, err *error) {
	if *err != nil && run.keepSuspended {
		*err = fmt.Errorf("%w (target left suspended: remove the skip-reconcile annotation on %s %q only after recovering it by hand)",
			*err, run.kind, run.name)
		return
	}
	run.onExit(ctx, err, "clear skip-reconcile", func(ctx context.Context) error {
		_, _, clearErr := run.r.setSkipReconcile(ctx, run.kind, run.ns, run.name, run.owner, false)
		return clearErr
	})
}

// stopSentinelDaemons scales sentinels away once the replication controller
// (which re-applies the embedded sentinel's replicas) is suspended, and names
// the restore destination as master so a resumed controller never elects a
// stale pod.
func (run *restoreRun) stopSentinelDaemons(ctx context.Context, sentinels *sentinelSuspension) error {
	if run.kind != backuputil.KindRedisReplication {
		return nil
	}
	if err := sentinels.scaleDown(ctx, run.r); err != nil {
		return err
	}
	if err := run.checkpoint(ctx, func(rb *redisv1alpha1.RestoreRollbackState) {
		rb.SentinelReplicas = copyCounts(sentinels.sizes)
	}); err != nil {
		return err
	}
	return run.r.setReplicationMaster(ctx, run.ns, run.name, run.primaries[0].Pod)
}

func (run *restoreRun) recordReplicas(ctx context.Context) error {
	run.original = map[string]int32{}
	for _, name := range backuputil.StatefulSetNames(run.targets) {
		sts, err := run.r.K8sClient.AppsV1().StatefulSets(run.ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("failed to get statefulset %q: %w", name, err)
		}
		run.original[name] = 1
		if sts.Spec.Replicas != nil {
			run.original[name] = *sts.Spec.Replicas
		}
	}
	return run.checkpoint(ctx, func(rb *redisv1alpha1.RestoreRollbackState) {
		rb.StatefulSetReplicas = copyCounts(run.original)
	})
}

func (run *restoreRun) restoreReplicaCounts(ctx context.Context) error {
	var firstErr error
	for name, size := range run.original {
		if err := run.r.scale(ctx, run.ns, name, size); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("failed to restore %s to %d replicas: %w", name, size, err)
		}
	}
	return firstErr
}

func (run *restoreRun) markDestructive(ctx context.Context) error {
	run.keepSuspended = true
	return run.checkpoint(ctx, func(rb *redisv1alpha1.RestoreRollbackState) { rb.Destructive = true })
}

// restoreInPlace restores a standalone or replication target. Pods are
// emptied where they run and restarted once, instead of a scale cycle that
// would load the old dataset only to replace it.
func (run *restoreRun) restoreInPlace(ctx context.Context) (err error) {
	if err := run.r.waitAllReady(ctx, run.x, run.targets); err != nil {
		return err
	}
	// Pods whose persistence was switched off get it back if the restore fails
	// before the restart; otherwise disk and memory diverge until they restart.
	var touched []touchedPod
	restarted := false
	defer func() {
		if err != nil && !restarted {
			run.onExit(ctx, new(error), "re-enable persistence", func(ctx context.Context) error {
				return run.reenablePersistence(ctx, touched)
			})
		}
	}()

	if err := run.markDestructive(ctx); err != nil {
		return err
	}
	if touched, err = run.replaceData(ctx); err != nil {
		return err
	}
	restarted = true
	if err := run.r.restartPods(ctx, run.x, run.targets); err != nil {
		return err
	}
	if run.kind == backuputil.KindRedisReplication {
		if err := run.rebuildReplication(ctx); err != nil {
			return err
		}
	}
	return run.verifyPrimaries(ctx)
}

type touchedPod struct {
	t backuputil.Target
	l backuputil.Layout
}

// replaceData writes each primary's shard and empties every secondary, which
// would otherwise come back holding pre-restore data and could be elected.
func (run *restoreRun) replaceData(ctx context.Context) ([]touchedPod, error) {
	var touched []touchedPod
	for i, t := range run.primaries {
		dst, err := run.restoreShard(ctx, t, run.manifest.PerShard[i])
		if dst != nil {
			touched = append(touched, touchedPod{t: t, l: *dst})
		}
		if err != nil {
			return touched, err
		}
	}
	for _, t := range run.secondaries {
		layout, err := run.x.DiscoverLayout(ctx, t)
		if err != nil {
			return touched, fmt.Errorf("%s: %w", t.Pod, err)
		}
		touched = append(touched, touchedPod{t: t, l: layout})
		if err := run.x.ClearData(ctx, t, layout); err != nil {
			return touched, err
		}
		run.log.Info("Cleared non-primary pod", "pod", t.Pod)
	}
	return touched, nil
}

func (run *restoreRun) reenablePersistence(ctx context.Context, touched []touchedPod) error {
	for _, tp := range touched {
		if err := run.x.EnablePersistence(ctx, tp.t, tp.l); err != nil {
			run.log.Error(err, "failed to re-enable persistence during rollback", "pod", tp.t.Pod)
		}
	}
	return nil
}

// restoreShard replaces one pod's persistence files with the archived copy.
func (run *restoreRun) restoreShard(ctx context.Context, t backuputil.Target, src backuputil.Layout) (*backuputil.Layout, error) {
	dst, err := run.x.DiscoverLayout(ctx, t)
	if err != nil {
		return nil, fmt.Errorf("shard %d (%s): %w", t.Shard, t.Pod, err)
	}
	if err := checkShardCompatible(t, src, dst); err != nil {
		return &dst, err
	}
	if err := run.x.DisablePersistence(ctx, t); err != nil {
		return &dst, fmt.Errorf("shard %d: %w", t.Shard, err)
	}
	if err := run.loadShard(ctx, t, t.Shard, src, dst); err != nil {
		return &dst, err
	}
	run.log.Info("Shard files replaced", "pod", t.Pod, "dir", dst.Dir, "appendOnly", dst.AppendOnly)
	return &dst, nil
}

// loadShard removes the pod's dataset files, copies the archive in, and
// renames it to the names this server loads.
func (run *restoreRun) loadShard(ctx context.Context, t backuputil.Target, shard int, src, dst backuputil.Layout) error {
	if _, err := run.x.Exec(ctx, t, append([]string{"rm", "-rf"}, dst.DataPaths()...)...); err != nil {
		return fmt.Errorf("shard %d (%s): failed to clear existing data: %w", shard, t.Pod, err)
	}
	if err := run.x.CopyTo(ctx, t, run.shardDataDir(shard), dst.Dir); err != nil {
		return fmt.Errorf("shard %d (%s): failed to restore data files: %w", shard, t.Pod, err)
	}
	if err := run.x.AlignNames(ctx, t, src, dst); err != nil {
		return fmt.Errorf("shard %d (%s): %w", shard, t.Pod, err)
	}
	return nil
}

// rebuildReplication makes pod-0 the master, re-attaches every replica, and
// fixes the labels and status the suspended controller would otherwise get
// wrong.
func (run *restoreRun) rebuildReplication(ctx context.Context) error {
	master := run.primaries[0]
	if err := run.x.PromoteMaster(ctx, master); err != nil {
		return err
	}
	ip, err := run.r.podIP(ctx, run.ns, master.Pod)
	if err != nil {
		return err
	}
	port, err := run.x.RedisPort(ctx, master)
	if err != nil {
		return err
	}
	for _, t := range run.secondaries {
		if err := run.x.FollowMaster(ctx, t, ip, port, replicaSyncTimeout); err != nil {
			return err
		}
		run.log.Info("Replica re-attached", "pod", t.Pod, "master", master.Pod)
	}
	if err := run.r.setRoleLabels(ctx, run.ns, master, run.secondaries); err != nil {
		return err
	}
	if err := run.r.setReplicationMaster(ctx, run.ns, run.name, master.Pod); err != nil {
		return err
	}
	run.log.Info("Replication rebuilt", "master", master.Pod, "replicas", len(run.secondaries))
	return nil
}

func (run *restoreRun) verifyPrimaries(ctx context.Context) error {
	for i, t := range run.primaries {
		ks, err := run.x.Keyspace(ctx, t)
		if err != nil {
			return fmt.Errorf("restore finished but %s is not answering: %w", t.Pod, err)
		}
		expected := run.manifest.PerShard[i]
		if err := checkRestoredKeys(t.Pod, ks.Keys, expected); err != nil {
			return err
		}
		run.log.Info("Verified shard", "pod", t.Pod, "keys", ks.Keys, "recorded", expected.DBSize, "exact", expected.DBSizeExact)
	}
	return nil
}

// checkRestoredKeys accepts a restored key count. An exact backup must match;
// otherwise the recorded count came from a live server and may drift, but an
// empty result or a gross shortfall still fails.
func checkRestoredKeys(pod string, got int64, expected backuputil.Layout) error {
	switch {
	case expected.DBSizeExact && got != expected.DBSize:
		return fmt.Errorf("restore finished but %s holds %d keys where the backup recorded exactly %d; the archive did not load correctly",
			pod, got, expected.DBSize)
	case got == 0 && expected.DBSize > 0:
		return fmt.Errorf("restore finished but %s is empty where the backup recorded %d keys; the archive did not load",
			pod, expected.DBSize)
	case expected.DBSize > 0 && got < expected.DBSize/2:
		return fmt.Errorf("restore finished but %s holds %d keys where the backup recorded %d; the archive did not load correctly",
			pod, got, expected.DBSize)
	}
	return nil
}

// checkShardCompatible decides whether the target, as configured now, will
// load the archive. appendonly yes loads only the AOF; Redis 7 also converts
// a Redis 6 single-file AOF, but Redis 6 cannot read a multi-part one.
func checkShardCompatible(t backuputil.Target, src, dst backuputil.Layout) error {
	if !dst.AppendOnly {
		return nil
	}
	if src.AOFEntry() == "" {
		return fmt.Errorf("shard %d (%s): target has appendonly enabled but the backup only contains an RDB; "+
			"Redis would ignore it and start empty. Re-take the backup with an operator build that captures "+
			"the append-only file", t.Shard, t.Pod)
	}
	if src.AppendDirname != "" && dst.AppendDirname == "" {
		return fmt.Errorf("shard %d (%s): the backup holds a Redis 7 multi-part AOF (%s) but the target is a "+
			"Redis 6 server that can only load a single %s; it cannot be restored here",
			t.Shard, t.Pod, src.AppendDirname, dst.AppendFilename)
	}
	return nil
}

func readManifest(dir string) (backuputil.Manifest, error) {
	var m backuputil.Manifest
	// #nosec G304 -- dir is a temp directory this process created.
	blob, err := os.ReadFile(filepath.Join(dir, backuputil.ManifestFile))
	if os.IsNotExist(err) {
		return m, fmt.Errorf("backup has no %s: either its upload never finished (the manifest is written last) "+
			"or it was produced by an older, incompatible operator build; it cannot be restored", backuputil.ManifestFile)
	}
	if err != nil {
		return m, fmt.Errorf("failed to read %s: %w", backuputil.ManifestFile, err)
	}
	if err := json.Unmarshal(blob, &m); err != nil {
		return m, fmt.Errorf("failed to parse %s: %w", backuputil.ManifestFile, err)
	}
	if m.Version != backuputil.ManifestVersion {
		return m, fmt.Errorf("backup manifest version %d is not supported by this operator (expected %d)",
			m.Version, backuputil.ManifestVersion)
	}
	if len(m.PerShard) != m.Shards {
		return m, fmt.Errorf("manifest declares %d shards but describes %d", m.Shards, len(m.PerShard))
	}
	return m, nil
}

func copyCounts(in map[string]int32) map[string]int32 {
	out := make(map[string]int32, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
