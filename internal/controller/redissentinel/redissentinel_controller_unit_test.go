package redissentinel

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rcvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/rediscluster/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	rsvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redissentinel/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	redischecker "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/redis"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestReconcileSentinelRequeuesWithoutTouchingSentinelsWhenNoReachableMaster(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, rrvb2.AddToScheme(scheme))

	rr := &rrvb2.RedisReplication{
		ObjectMeta: metav1.ObjectMeta{Name: "example-replication", Namespace: "default"},
		Spec:       rrvb2.RedisReplicationSpec{Size: ptr.To(int32(3))},
	}
	instance := &rsvb2.RedisSentinel{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "default"},
		Spec: rsvb2.RedisSentinelSpec{
			Size: ptr.To(int32(3)),
			RedisSentinelConfig: &rsvb2.RedisSentinelConfig{
				RedisSentinelConfig: commonapi.RedisSentinelConfig{
					RedisReplicationName: rr.Name,
					MasterGroupName:      "myMaster",
				},
			},
		},
	}
	healer := &fakeHealer{}
	r := &RedisSentinelReconciler{
		Client:    clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(rr).Build(),
		K8sClient: fake.NewSimpleClientset(),
		Checker:   &fakeChecker{},
		Healer:    healer,
	}

	result, err := r.reconcileSentinel(context.Background(), instance)

	require.NoError(t, err)
	assert.Equal(t, 10*time.Second, result.RequeueAfter)
	assert.Empty(t, healer.monitoredMasters)
}

func failoverInProgressSentinelReconciler(t *testing.T, checker *fakeChecker, healer *fakeHealer) (*RedisSentinelReconciler, *rsvb2.RedisSentinel) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, rrvb2.AddToScheme(scheme))
	rr := &rrvb2.RedisReplication{
		ObjectMeta: metav1.ObjectMeta{Name: "example-replication", Namespace: "default"},
		Spec:       rrvb2.RedisReplicationSpec{Size: ptr.To(int32(3))},
	}
	instance := &rsvb2.RedisSentinel{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "default"},
		Spec: rsvb2.RedisSentinelSpec{
			Size: ptr.To(int32(3)),
			RedisSentinelConfig: &rsvb2.RedisSentinelConfig{
				RedisSentinelConfig: commonapi.RedisSentinelConfig{
					RedisReplicationName: rr.Name,
					MasterGroupName:      "myMaster",
				},
			},
		},
	}
	return &RedisSentinelReconciler{
		Client:    clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(rr).Build(),
		K8sClient: fake.NewSimpleClientset(),
		Checker:   checker,
		Healer:    healer,
	}, instance
}

func podWithIP(name, ip string) corev1.Pod {
	return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Status: corev1.PodStatus{PodIP: ip}}
}

// Right after a Sentinel failover the old master may still have replicas
// attached while the promoted pod has none: the controller must keep the
// Sentinels on the master they elected instead of re-pointing them.
func TestReconcileSentinelKeepsMonitoringTheMasterElectedBySentinel(t *testing.T) {
	healer := &fakeHealer{}
	r, instance := failoverInProgressSentinelReconciler(t, &fakeChecker{
		master:        podWithIP("example-replication-2", "10.0.0.12"),
		electedMaster: podWithIP("example-replication-0", "10.0.0.10"),
	}, healer)

	_, err := r.reconcileSentinel(context.Background(), instance)

	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.10"}, healer.monitoredMasters)
}

func TestReconcileSentinelFallsBackToTheMasterWithReplicasWithoutSentinelQuorum(t *testing.T) {
	healer := &fakeHealer{}
	r, instance := failoverInProgressSentinelReconciler(t, &fakeChecker{
		master: podWithIP("example-replication-2", "10.0.0.12"),
	}, healer)

	_, err := r.reconcileSentinel(context.Background(), instance)

	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.12"}, healer.monitoredMasters)
}

func TestReconcileSentinelFallsBackToTheMasterWithReplicasWhenSentinelCannotBeAsked(t *testing.T) {
	healer := &fakeHealer{}
	r, instance := failoverInProgressSentinelReconciler(t, &fakeChecker{
		master:     podWithIP("example-replication-2", "10.0.0.12"),
		electedErr: errors.New("dial tcp: i/o timeout"),
	}, healer)

	_, err := r.reconcileSentinel(context.Background(), instance)

	require.NoError(t, err)
	assert.Equal(t, []string{"10.0.0.12"}, healer.monitoredMasters)
}

type fakeChecker struct {
	configured, expected int
	monitoringErr        error
	master               corev1.Pod
	electedMaster        corev1.Pod
	electedErr           error
	fallbackCalls        int
}

func (f *fakeChecker) GetMasterFromReplication(context.Context, *rrvb2.RedisReplication) (corev1.Pod, error) {
	f.fallbackCalls++
	return f.master, nil
}

func (f *fakeChecker) SentinelsMonitoring(context.Context, *rsvb2.RedisSentinel, corev1.Pod) (int, int, error) {
	return f.configured, f.expected, f.monitoringErr
}

func (f *fakeChecker) GetSentinelElectedMaster(context.Context, *rsvb2.RedisSentinel, *rrvb2.RedisReplication) (corev1.Pod, error) {
	return f.electedMaster, f.electedErr
}

func (f *fakeChecker) GetPassword(context.Context, string, *commonapi.ExistingPasswordSecret) (string, error) {
	return "", nil
}

func (f *fakeChecker) GetClusterSlotsAssigned(context.Context, *rcvb2.RedisCluster) (int, error) {
	return 16384, nil
}

func (f *fakeChecker) GetReplicationKeyCounts(context.Context, *rrvb2.RedisReplication, []string) (map[string]int64, error) {
	return nil, nil
}

type fakeHealer struct {
	sets, resets                 int
	monitorErr, setErr, resetErr error
	monitoredMasters             []string
}

func (f *fakeHealer) SentinelMonitor(_ context.Context, _ *rsvb2.RedisSentinel, master corev1.Pod) error {
	f.monitoredMasters = append(f.monitoredMasters, master.Status.PodIP)
	return f.monitorErr
}

func (f *fakeHealer) SentinelSet(context.Context, *rsvb2.RedisSentinel, string) error {
	f.sets++
	return f.setErr
}

func (f *fakeHealer) SentinelReset(context.Context, *rsvb2.RedisSentinel, *rrvb2.RedisReplication) error {
	f.resets++
	return f.resetErr
}

func (f *fakeHealer) UpdateRedisRoleLabel(context.Context, string, map[string]string, *commonapi.ExistingPasswordSecret, *commonapi.TLSConfig, string) error {
	return nil
}

// Commands sent to the Sentinels while one of them runs a failover can abort
// it (SENTINEL RESET) or point them back at the old master.
func TestReconcileSentinelLeavesTheSentinelsAloneDuringAFailover(t *testing.T) {
	healer := &fakeHealer{}
	r, instance := failoverInProgressSentinelReconciler(t, &fakeChecker{
		master:     podWithIP("example-replication-0", "10.0.0.10"),
		electedErr: redischecker.ErrSentinelUnconverged,
	}, healer)

	result, err := r.reconcileSentinel(context.Background(), instance)

	require.NoError(t, err)
	assert.Equal(t, 5*time.Second, result.RequeueAfter)
	assert.Empty(t, healer.monitoredMasters)
}

func TestReconcileSentinelDefersWhenElectedMasterProbeTimesOut(t *testing.T) {
	checker := &fakeChecker{
		master:     podWithIP("old", "10.0.0.12"),
		electedErr: fmt.Errorf("%w: %w", redischecker.ErrElectedMasterUnverified, context.DeadlineExceeded),
	}
	healer := &fakeHealer{}
	r, rs := failoverInProgressSentinelReconciler(t, checker, healer)
	result, err := r.reconcileSentinel(context.Background(), rs)
	require.NoError(t, err)
	assert.Equal(t, 5*time.Second, result.RequeueAfter)
	assert.Zero(t, checker.fallbackCalls)
	assert.Empty(t, healer.monitoredMasters)
	assert.Zero(t, healer.resets)
}

type electionClient struct {
	keysByHost     map[string]int64
	knownReplicas  int
	reports        map[string]string
	redisIP        string
	fallbackProbes int
}

func (c *electionClient) Connect(conn *redis.ConnectionInfo) redis.Service {
	return &electionService{client: c, host: conn.Host}
}

type electionService struct {
	redis.Service
	client *electionClient
	host   string
}

func (s *electionService) SentinelMaster(context.Context, string) (map[string]string, error) {
	if master := s.client.reports[s.host]; master != "" {
		return map[string]string{
			"ip": master, "config-epoch": "1", "flags": "master", "port": "6379",
			"num-slaves": strconv.Itoa(s.client.knownReplicas),
		}, nil
	}
	return nil, nil
}

func (s *electionService) IsMaster(context.Context) (bool, error) {
	return s.host == s.client.redisIP, nil
}

func (s *electionService) GetAttachedReplicaCount(context.Context) (int, error) {
	s.client.fallbackProbes++
	return 0, nil
}

func (s *electionService) GetKeyCount(context.Context) (int64, error) {
	return s.client.keysByHost[s.host], nil
}

func TestReconcileSentinelRepairsMonitoring(t *testing.T) {
	const redisIP = "10.0.0.11"
	for _, tc := range []struct {
		name           string
		reports        map[string]string
		fallbackProbes int
		retry          time.Duration
	}{
		{"one initialized voter", map[string]string{"10.0.1.10": redisIP}, 0, 30 * time.Second},
		{"retired master IP", map[string]string{"10.0.1.10": "10.0.0.9", "10.0.1.11": "10.0.0.9", "10.0.1.12": "10.0.0.9"}, 1, 30 * time.Second},
		{"unverified minority", map[string]string{"10.0.1.10": "10.0.0.9"}, 0, 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			healer := &fakeHealer{}
			r, rs := failoverInProgressSentinelReconciler(t, nil, healer)
			c := &electionClient{reports: tc.reports, redisIP: redisIP}
			installElectionPods(t, r, rs, c)
			result, err := r.reconcileSentinel(context.Background(), rs)
			require.NoError(t, err)
			require.Equal(t, tc.retry, result.RequeueAfter)
			require.Equal(t, tc.fallbackProbes, c.fallbackProbes)
			if tc.retry == 30*time.Second {
				require.Equal(t, []string{redisIP}, healer.monitoredMasters)
			} else {
				require.Empty(t, healer.monitoredMasters)
			}
		})
	}
}

func installElectionPods(t *testing.T, r *RedisSentinelReconciler, rs *rsvb2.RedisSentinel, c *electionClient) {
	t.Helper()
	ctx := context.Background()
	rr := &rrvb2.RedisReplication{ObjectMeta: metav1.ObjectMeta{Name: rs.Spec.RedisSentinelConfig.RedisReplicationName, Namespace: rs.Namespace}}
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(rr), rr))
	rr.Spec.Size = ptr.To(int32(1))
	require.NoError(t, r.Update(ctx, rr))
	redisLabels := map[string]string{"app": rr.Name}
	pod := podWithIP(rr.Name+"-0", c.redisIP)
	pod.Labels = redisLabels
	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	objects := []runtime.Object{pod.DeepCopy(), &appsv1.StatefulSet{
		ObjectMeta: rr.ObjectMeta,
		Spec:       appsv1.StatefulSetSpec{Replicas: rr.Spec.Size, Selector: &metav1.LabelSelector{MatchLabels: redisLabels}},
	}}
	pod.Labels = common.GetRedisLabels(rs.GetStatefulSetName(), common.SetupTypeSentinel, "sentinel", nil)
	for i, ip := range []string{"10.0.1.10", "10.0.1.11", "10.0.1.12"} {
		pod.Name = fmt.Sprintf("%s-%d", rs.GetStatefulSetName(), i)
		pod.Status.PodIP = ip
		objects = append(objects, pod.DeepCopy())
	}
	r.K8sClient = fake.NewSimpleClientset(objects...)
	r.Checker = redischecker.NewCheckerWithRedisClient(r.K8sClient, c)
}

func TestConfigureSentinelsPeriodicResyncAndResetInputs(t *testing.T) {
	master := podWithIP("redis-0", "10.0.0.10")
	healer := &fakeHealer{}
	checker := &fakeChecker{configured: 3, expected: 3}
	r, rs := failoverInProgressSentinelReconciler(t, checker, healer)
	rr := &rrvb2.RedisReplication{}
	reconcile := func(wantResets int) {
		t.Helper()
		result, err := r.configureSentinels(context.Background(), rs, rr, master)
		require.NoError(t, err)
		require.Equal(t, 30*time.Second, result.RequeueAfter)
		require.Equal(t, wantResets, healer.resets)
	}
	reconcile(1)
	reconcile(1)
	rs.Generation++
	reconcile(2)
	rr.ResourceVersion = "2"
	reconcile(3)
	master.Status.PodIP = "10.0.0.11"
	reconcile(4)
	require.Len(t, healer.monitoredMasters, 5)
	require.Equal(t, 5, healer.sets)
}

func TestConfigureSentinelsRetriesUntilConverged(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configured int
		checkErr   error
	}{
		{"missing voter", 2, nil}, {"check failed", 0, errors.New("sentinel master failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checker := &fakeChecker{configured: tc.configured, expected: 3, monitoringErr: tc.checkErr}
			healer := &fakeHealer{}
			r, rs := failoverInProgressSentinelReconciler(t, checker, healer)
			rr := &rrvb2.RedisReplication{}
			master := podWithIP("redis-0", "10.0.0.10")
			for _, wantResets := range []int{1, 2, 2} {
				result, err := r.configureSentinels(context.Background(), rs, rr, master)
				require.NoError(t, err)
				assert.Equal(t, 30*time.Second, result.RequeueAfter)
				assert.Equal(t, wantResets, healer.resets)
				checker.configured, checker.monitoringErr = 3, nil
			}
		})
	}
}

func TestConfigureSentinelsAttemptsAllOperationsAfterErrors(t *testing.T) {
	healer := &fakeHealer{monitorErr: errors.New("pod-0 monitor failed"), setErr: errors.New("pod-0 set failed"), resetErr: errors.New("pod-0 reset failed")}
	r, rs := failoverInProgressSentinelReconciler(t, &fakeChecker{configured: 3, expected: 3}, healer)
	rr := &rrvb2.RedisReplication{}
	master := podWithIP("redis-0", "10.0.0.10")
	_, err := r.configureSentinels(context.Background(), rs, rr, master)
	require.ErrorIs(t, err, healer.monitorErr)
	require.ErrorIs(t, err, healer.setErr)
	require.ErrorIs(t, err, healer.resetErr)
	assert.Equal(t, 1, healer.sets)
	assert.Equal(t, 1, healer.resets)
	healer.monitorErr, healer.setErr, healer.resetErr = nil, nil, nil
	result, err := r.configureSentinels(context.Background(), rs, rr, master)
	require.NoError(t, err)
	assert.Equal(t, 30*time.Second, result.RequeueAfter)
	assert.Equal(t, 2, healer.resets)
}
