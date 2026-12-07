package redissentinel

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	redischecker "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/redis"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

func TestReconcileSentinelRepairsMonitoringWithSoleMasterZeroSlaves(t *testing.T) {
	const masterIP = "10.0.0.21"
	healer := &fakeHealer{}
	r, rs := failoverInProgressSentinelReconciler(t, nil, healer)

	c := &electionClient{
		reports: map[string]string{
			"10.0.1.10": "10.0.0.9",
			"10.0.1.11": "10.0.0.9",
			"10.0.1.12": "10.0.0.9",
		},
		redisIP: masterIP,
	}

	redisLabels := map[string]string{"app": rs.Spec.RedisSentinelConfig.RedisReplicationName}
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: rs.Spec.RedisSentinelConfig.RedisReplicationName, Namespace: rs.Namespace},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To(int32(3)),
			Selector: &metav1.LabelSelector{MatchLabels: redisLabels},
		},
	}
	objects := []runtime.Object{sts}
	for i, ip := range []string{"10.0.0.20", masterIP, "10.0.0.22"} {
		pod := podWithIP(fmt.Sprintf("%s-%d", sts.Name, i), ip)
		pod.Labels = redisLabels
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		objects = append(objects, pod.DeepCopy())
	}
	sentinelLabels := common.GetRedisLabels(rs.GetStatefulSetName(), common.SetupTypeSentinel, "sentinel", nil)
	for i, ip := range []string{"10.0.1.10", "10.0.1.11", "10.0.1.12"} {
		pod := podWithIP(fmt.Sprintf("%s-%d", rs.GetStatefulSetName(), i), ip)
		pod.Labels = sentinelLabels
		pod.Status.Phase = corev1.PodRunning
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		objects = append(objects, pod.DeepCopy())
	}
	r.K8sClient = fake.NewSimpleClientset(objects...)
	r.Checker = redischecker.NewCheckerWithRedisClient(r.K8sClient, c)

	result, err := r.reconcileSentinel(context.Background(), rs)
	require.NoError(t, err)
	require.Equal(t, 30*time.Second, result.RequeueAfter)
	require.Equal(t, 1, c.fallbackProbes)
	require.Equal(t, []string{masterIP}, healer.monitoredMasters)
}
