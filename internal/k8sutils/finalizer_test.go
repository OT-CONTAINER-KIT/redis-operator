package k8sutils

import (
	"context"
	"testing"
	"time"

	common "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redis/v1beta2"
	rcvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/rediscluster/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	ctrlcommon "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func newFinalizerTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, rvb2.AddToScheme(scheme))
	require.NoError(t, rrvb2.AddToScheme(scheme))
	require.NoError(t, rcvb2.AddToScheme(scheme))
	return scheme
}

func makePVCs(namespace string, names ...string) []client.Object {
	objs := make([]client.Object, 0, len(names))
	for _, name := range names {
		objs = append(objs, &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		})
	}
	return objs
}

func assertPVCsState(t *testing.T, cl client.Client, namespace string, names []string, wantExists bool) {
	t.Helper()
	for _, name := range names {
		err := cl.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, &corev1.PersistentVolumeClaim{})
		if wantExists {
			require.NoError(t, err, "expected PVC %s to be retained", name)
		} else {
			assert.True(t, apierrors.IsNotFound(err), "expected PVC %s to be deleted, got %v", name, err)
		}
	}
}

func TestHandleRedisFinalizerKeepAfterDelete(t *testing.T) {
	const (
		ns        = "default"
		finalizer = "redisFinalizer"
	)
	scheme := newFinalizerTestScheme(t)
	now := metav1.NewTime(time.Now())

	for _, keep := range []bool{true, false} {
		name := "redis-keep-false"
		if keep {
			name = "redis-keep-true"
		}
		t.Run(name, func(t *testing.T) {
			cr := &rvb2.Redis{
				ObjectMeta: metav1.ObjectMeta{
					Name:              name,
					Namespace:         ns,
					Finalizers:        []string{finalizer},
					DeletionTimestamp: &now,
				},
				Spec: rvb2.RedisSpec{
					Storage: &common.Storage{KeepAfterDelete: keep},
				},
			}
			pvcNames := []string{name + "-" + name + "-0"}
			objs := append([]client.Object{cr}, makePVCs(ns, pvcNames...)...)
			cl := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()

			require.NoError(t, HandleRedisFinalizer(context.Background(), cl, cr, finalizer))
			assert.False(t, controllerutil.ContainsFinalizer(cr, finalizer))
			assertPVCsState(t, cl, ns, pvcNames, keep)
		})
	}
}

func TestHandleRedisReplicationFinalizerKeepAfterDelete(t *testing.T) {
	const (
		ns        = "default"
		finalizer = "redisReplicationFinalizer"
	)
	scheme := newFinalizerTestScheme(t)
	now := metav1.NewTime(time.Now())

	for _, keep := range []bool{true, false} {
		name := "repl-keep-false"
		if keep {
			name = "repl-keep-true"
		}
		t.Run(name, func(t *testing.T) {
			cr := &rrvb2.RedisReplication{
				ObjectMeta: metav1.ObjectMeta{
					Name:              name,
					Namespace:         ns,
					Finalizers:        []string{finalizer},
					DeletionTimestamp: &now,
				},
				Spec: rrvb2.RedisReplicationSpec{
					Size:    ptr.To(int32(3)),
					Storage: &common.Storage{KeepAfterDelete: keep},
				},
			}
			pvcNames := []string{name + "-" + name + "-0", name + "-" + name + "-1", name + "-" + name + "-2"}
			objs := append([]client.Object{cr}, makePVCs(ns, pvcNames...)...)
			cl := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()

			require.NoError(t, HandleRedisReplicationFinalizer(context.Background(), cl, cr, finalizer))
			assert.False(t, controllerutil.ContainsFinalizer(cr, finalizer))
			assertPVCsState(t, cl, ns, pvcNames, keep)
		})
	}
}

func TestHandleRedisClusterFinalizerKeepAfterDelete(t *testing.T) {
	const (
		ns        = "default"
		finalizer = "redisClusterFinalizer"
	)
	scheme := newFinalizerTestScheme(t)
	now := metav1.NewTime(time.Now())

	for _, keep := range []bool{true, false} {
		name := "cluster-keep-false"
		if keep {
			name = "cluster-keep-true"
		}
		t.Run(name, func(t *testing.T) {
			cr := &rcvb2.RedisCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:              name,
					Namespace:         ns,
					Finalizers:        []string{finalizer},
					DeletionTimestamp: &now,
				},
				Spec: rcvb2.RedisClusterSpec{
					ClusterSize: ptr.To(int32(2)),
					Storage: &rcvb2.ClusterStorage{
						NodeConfVolume: true,
						Storage:        common.Storage{KeepAfterDelete: keep},
					},
				},
			}
			pvcNames := []string{
				name + "-leader-" + name + "-leader-0",
				name + "-leader-" + name + "-leader-1",
				name + "-follower-" + name + "-follower-0",
				name + "-follower-" + name + "-follower-1",
				"node-conf-" + name + "-leader-0",
				"node-conf-" + name + "-leader-1",
				"node-conf-" + name + "-follower-0",
				"node-conf-" + name + "-follower-1",
			}
			objs := append([]client.Object{cr}, makePVCs(ns, pvcNames...)...)
			cl := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()

			require.NoError(t, HandleRedisClusterFinalizer(context.Background(), cl, cr, finalizer))
			assert.False(t, controllerutil.ContainsFinalizer(cr, finalizer))
			assertPVCsState(t, cl, ns, pvcNames, keep)
		})
	}
}

func TestFinalizeClusterDeletesRetainedClaimsByNamespaceAndRole(t *testing.T) {
	cr := redisCommandTestCluster("cache", 1, nil)
	cr.Spec.Storage = &rcvb2.ClusterStorage{NodeConfVolume: true}
	var claims []client.Object
	for _, role := range []string{"leader", "follower"} {
		sts := "cache-" + role
		higher := makePVCs(cr.Namespace, "node-conf-"+sts+"-4", sts+"-"+sts+"-4")
		for _, pvc := range higher {
			pvc.SetLabels(ctrlcommon.GetRedisStableLabels(sts, ctrlcommon.SetupTypeCluster, role))
		}
		claims = append(claims, higher...)
	}
	unrelated := makePVCs(cr.Namespace, "unrelated")
	unrelated[0].SetLabels(ctrlcommon.GetRedisStableLabels("cache-follower", ctrlcommon.SetupTypeReplication, "follower"))
	otherNamespace := makePVCs("elsewhere", claims[0].GetName())
	otherNamespace[0].SetLabels(claims[0].GetLabels())
	cl := clientfake.NewClientBuilder().WithScheme(newFinalizerTestScheme(t)).WithObjects(claims...).WithObjects(unrelated...).WithObjects(otherNamespace...).Build()
	require.NoError(t, finalizeRedisClusterPVC(t.Context(), cl, cr))
	for _, claim := range claims {
		assertPVCsState(t, cl, cr.Namespace, []string{claim.GetName()}, false)
	}
	assertPVCsState(t, cl, cr.Namespace, []string{"unrelated"}, true)
	assertPVCsState(t, cl, "elsewhere", []string{claims[0].GetName()}, true)
}
