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
	"testing"
	"time"

	redisv1alpha1 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisbackup/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// The Completed status write is filtered by the generation predicate, so the
// reconcile that completes a backup must itself schedule the expiry.
func TestCompletingABackupSchedulesItsExpiry(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, redisv1alpha1.AddToScheme(scheme))

	backup := &redisv1alpha1.RedisBackup{
		ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns"},
		Spec: redisv1alpha1.RedisBackupSpec{
			RedisClusterName: "redis",
			TargetKind:       "Redis",
			StorageType:      redisv1alpha1.StorageTypeS3,
			RetentionDays:    7,
			S3:               &redisv1alpha1.S3StorageConfig{Bucket: "bkt", Region: "us-east-1", SecretName: "creds"},
		},
	}
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "redis", Namespace: "ns"},
		Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1))},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "ns"},
		Data:       map[string][]byte{"AWS_ACCESS_KEY_ID": []byte("a"), "AWS_SECRET_ACCESS_KEY": []byte("s")},
	}
	r := &Reconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(backup, sts).WithStatusSubresource(&redisv1alpha1.RedisBackup{}).Build(),
		K8sClient: k8sfake.NewSimpleClientset(secret),
		backupFn: func(context.Context, *redisv1alpha1.RedisBackup) (string, error) {
			return "s3://bkt/backups/redis/b-uid", nil
		},
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "b"}}

	_, err := r.Reconcile(context.Background(), req) // adds the finalizer
	require.NoError(t, err)
	res, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	got := &redisv1alpha1.RedisBackup{}
	require.NoError(t, r.Get(context.Background(), req.NamespacedName, got))
	require.Equal(t, redisv1alpha1.BackupPhaseCompleted, got.Status.Phase)
	assert.InDelta(t, (7 * 24 * time.Hour).Seconds(), res.RequeueAfter.Seconds(), 60,
		"completion must requeue for the retention expiry, got %v", res.RequeueAfter)
}
