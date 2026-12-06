package k8sutils

import (
	"context"
	"testing"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redis/v1beta2"
	rcvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/rediscluster/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	rsvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redissentinel/v1beta2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	k8sClientFake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

func ownedMetricsService(namespace, name string, owner metav1.OwnerReference) *corev1.Service {
	return &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Namespace:       namespace,
		Name:            name,
		UID:             types.UID(name + "-uid"),
		OwnerReferences: []metav1.OwnerReference{owner},
		Labels:          map[string]string{"app.kubernetes.io/component": "metrics"},
	}}
}

func TestReconcileRedisFollowerMetricsService(t *testing.T) {
	cr := &rcvb2.RedisCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "redis", UID: "cluster-uid"},
		Spec: rcvb2.RedisClusterSpec{
			ClusterSize:   ptr.To(int32(3)),
			RedisExporter: &commonapi.RedisExporter{Enabled: true},
		},
	}
	cr.Spec.RedisFollower.Replicas = ptr.To(int32(0))
	service := ownedMetricsService(cr.Namespace, "cache-follower-metrics", redisClusterAsOwner(cr))
	client := k8sClientFake.NewSimpleClientset(service)

	require.NoError(t, ReconcileRedisFollowerMetricsService(t.Context(), cr, client))
	require.Empty(t, client.Actions())

	cr.Spec.RedisExporter = nil
	require.NoError(t, ReconcileRedisFollowerMetricsService(t.Context(), cr, client))
	_, err := client.CoreV1().Services(cr.Namespace).Get(t.Context(), service.Name, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestMetricsServiceCleanupOnExporterDisabled(t *testing.T) {
	ctx := context.Background()
	namespace := "redis"

	assertMetricsServiceGone := func(t *testing.T, client *k8sClientFake.Clientset, name string) {
		t.Helper()
		_, err := client.CoreV1().Services(namespace).Get(ctx, name, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err), "metrics Service %q should have been deleted", name)
	}

	t.Run("RedisReplication deletes orphaned metrics Service", func(t *testing.T) {
		cr := &rrvb2.RedisReplication{
			ObjectMeta: metav1.ObjectMeta{Name: "test-replication", Namespace: namespace, UID: "replication-uid"},
		}
		metricsName := "test-replication-metrics"
		client := k8sClientFake.NewSimpleClientset(ownedMetricsService(namespace, metricsName, redisReplicationAsOwner(cr)))

		require.NoError(t, CreateReplicationService(ctx, cr, client))
		assertMetricsServiceGone(t, client, metricsName)
	})

	t.Run("standalone Redis deletes orphaned metrics Service", func(t *testing.T) {
		cr := &rvb2.Redis{
			ObjectMeta: metav1.ObjectMeta{Name: "test-standalone", Namespace: namespace, UID: "standalone-uid"},
		}
		metricsName := "test-standalone-metrics"
		client := k8sClientFake.NewSimpleClientset(ownedMetricsService(namespace, metricsName, redisAsOwner(cr)))

		require.NoError(t, CreateStandaloneService(ctx, cr, client))
		assertMetricsServiceGone(t, client, metricsName)
	})

	t.Run("RedisSentinel deletes orphaned metrics Service", func(t *testing.T) {
		cr := &rsvb2.RedisSentinel{
			ObjectMeta: metav1.ObjectMeta{Name: "test-sentinel", Namespace: namespace, UID: "sentinel-uid"},
		}
		metricsName := "test-sentinel-sentinel-metrics"
		client := k8sClientFake.NewSimpleClientset(ownedMetricsService(namespace, metricsName, redisSentinelAsOwner(cr)))

		require.NoError(t, CreateRedisSentinelService(ctx, cr, client))
		assertMetricsServiceGone(t, client, metricsName)
	})

	t.Run("RedisCluster leader deletes orphaned metrics Service", func(t *testing.T) {
		cr := &rcvb2.RedisCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: namespace, UID: "cluster-uid"},
			Spec: rcvb2.RedisClusterSpec{
				ClusterSize: ptr.To(int32(3)),
			},
		}
		cr.SetDefault()
		metricsName := "test-cluster-leader-metrics"
		client := k8sClientFake.NewSimpleClientset(ownedMetricsService(namespace, metricsName, redisClusterAsOwner(cr)))

		require.NoError(t, CreateRedisLeaderService(ctx, cr, client))
		assertMetricsServiceGone(t, client, metricsName)
	})
}
