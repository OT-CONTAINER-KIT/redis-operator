package redisreplication

import (
	"context"
	"errors"
	"testing"
	"time"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func reconcileRolling(t *testing.T, f *recoveryFixture) ctrl.Result {
	t.Helper()
	var inst rrvb2.RedisReplication
	require.NoError(t, f.Get(context.Background(), client.ObjectKeyFromObject(f.inst), &inst))
	res, err := f.reconcileReplication(context.Background(), &inst)
	require.NoError(t, err)
	return res
}

func setStatefulSetState(t *testing.T, f *recoveryFixture, name string, strategy appsv1.StatefulSetUpdateStrategy, gen int64, status appsv1.StatefulSetStatus) {
	t.Helper()
	stsClient := f.K8sClient.AppsV1().StatefulSets(f.inst.Namespace)
	sts, err := stsClient.Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	sts.Generation = gen
	sts.Spec.UpdateStrategy = strategy
	sts.Status = status
	_, err = stsClient.Update(context.Background(), sts, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.StatefulSet = k8sutils.NewStatefulSetService(f.K8sClient)
}

func setPodIP(t *testing.T, f *recoveryFixture, name, ip string) {
	t.Helper()
	pods := f.K8sClient.CoreV1().Pods(f.inst.Namespace)
	pod, err := pods.Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	pod.Status.PodIP = ip
	_, err = pods.UpdateStatus(context.Background(), pod, metav1.UpdateOptions{})
	require.NoError(t, err)
}

func rollingStatus(obsGen int64, replicas, ready, updated int32, curRev, updRev string) appsv1.StatefulSetStatus {
	return appsv1.StatefulSetStatus{
		ObservedGeneration: obsGen,
		Replicas:           replicas,
		ReadyReplicas:      ready,
		UpdatedReplicas:    updated,
		CurrentRevision:    curRev,
		UpdateRevision:     updRev,
	}
}

func newRollingUpdateFixture(t *testing.T) *recoveryFixture {
	t.Helper()
	f := newRecoveryFixture(t)
	rolling := appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType}
	setStatefulSetState(t, f, f.inst.SentinelStatefulSet(), rolling, 1, rollingStatus(1, 3, 3, 3, "s-1", "s-1"))
	setStatefulSetState(t, f, f.inst.RedisStatefulSet(), rolling, 2, rollingStatus(2, 3, 3, 1, "r-1", "r-2"))

	// pod0 (10.0.0.10) is the Sentinel-elected primary; pod1 (10.0.0.11) is an attached replica;
	// pod2 was recreated by Kubernetes with a new IP (10.0.0.22) and booted as standalone master.
	setSentinelIP(f, "10.0.0.10")
	f.sentinelClient.(*fakeSentinelInfoClient).replicasByHost = map[string][]string{
		"10.0.1.10": {"10.0.0.11:6379", "10.0.0.12:6379"},
		"10.0.1.11": {"10.0.0.11:6379", "10.0.0.12:6379"},
		"10.0.1.12": {"10.0.0.11:6379", "10.0.0.12:6379"},
	}
	setPodIP(t, f, pod2, "10.0.0.22")

	f.Checker = keyCountsOf(map[string]int64{pod0: 100, pod1: 100, pod2: 0})
	f.RedisReplicationTopology = topologyOf([]string{pod0, pod2}, []string{pod1}, nil)
	f.RedisReplicationRealMaster = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string {
		return pod0
	}
	f.CreateRedisReplicationLink = func(_ context.Context, _ kubernetes.Interface, _ *rrvb2.RedisReplication, targets []string, master string) error {
		f.writes = append(f.writes, append([]string{master}, targets...))
		return nil
	}
	f.ConfigureSentinel = func(_ context.Context, _ *rrvb2.RedisReplication, target string) error {
		f.configured = append(f.configured, target)
		return nil
	}
	return f
}

func TestRollingUpdateReattachesDetachedReplicaMidRollout(t *testing.T) {
	f := newRollingUpdateFixture(t)

	// Mid-rollout: pod2 restarted with a new IP while UpdatedReplicas < 3 and CurrentRevision != UpdateRevision.
	require.Equal(t, rollingUpdateRequeueInterval, reconcileRolling(t, f).RequeueAfter)
	require.Len(t, f.writes, 1)
	require.Equal(t, pod0, f.writes[0][0])
	require.ElementsMatch(t, []string{pod0, pod2}, f.writes[0][1:])
	require.Equal(t, []string{pod0}, f.configured)
	require.Equal(t, pod0, f.Healer.(*fakeHealer).master)

	var updated rrvb2.RedisReplication
	require.NoError(t, f.Get(context.Background(), client.ObjectKeyFromObject(f.inst), &updated))
	require.Equal(t, pod0, updated.Status.MasterNode)
}

func TestRollingUpdateReattachesOldPrimaryDuringFinalMinReadyWindow(t *testing.T) {
	f := newRollingUpdateFixture(t)
	rolling := appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType}

	// Final pod (old primary pod0) failed over to pod1 and restarted with a new IP while
	// UpdatedReplicas == 3 and ReadyReplicas == 3, but CurrentRevision still trails UpdateRevision.
	setStatefulSetState(t, f, f.inst.RedisStatefulSet(), rolling, 2, rollingStatus(2, 3, 3, 3, "r-1", "r-2"))
	setPodIP(t, f, pod0, "10.0.0.20")
	for _, fields := range f.sentinel {
		fields["ip"] = masterIP
		fields["config-epoch"] = "2"
	}
	f.sentinelClient.(*fakeSentinelInfoClient).replicasByHost = map[string][]string{
		"10.0.1.10": {"10.0.0.22:6379", "10.0.0.10:6379"},
		"10.0.1.11": {"10.0.0.22:6379", "10.0.0.10:6379"},
		"10.0.1.12": {"10.0.0.22:6379", "10.0.0.10:6379"},
	}
	f.Checker = keyCountsOf(map[string]int64{pod0: 0, pod1: 100, pod2: 100})
	f.RedisReplicationTopology = topologyOf([]string{pod0, pod1}, []string{pod2}, nil)
	f.RedisReplicationRealMaster = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string {
		return pod1
	}

	require.Equal(t, rollingUpdateRequeueInterval, reconcileRolling(t, f).RequeueAfter)
	require.Len(t, f.writes, 1)
	require.Equal(t, pod1, f.writes[0][0])
	require.ElementsMatch(t, []string{pod0, pod1}, f.writes[0][1:])
	require.Equal(t, []string{pod1}, f.configured)
	require.Equal(t, pod1, f.Healer.(*fakeHealer).master)

	// Once CurrentRevision catches up, steady-state reconciliation resumes (no early requeue).
	f.writes = nil
	setStatefulSetState(t, f, f.inst.RedisStatefulSet(), rolling, 2, rollingStatus(2, 3, 3, 3, "r-2", "r-2"))
	f.RedisReplicationTopology = topologyOf([]string{pod1}, []string{pod0, pod2}, nil)
	f.RedisReplicationAttachedSlaves = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, string) int {
		return 2
	}

	require.Zero(t, reconcileRolling(t, f))
	require.Empty(t, f.writes)
}

func TestRollingUpdatePartitionedReattachesAndReturnsToSteadyState(t *testing.T) {
	f := newRollingUpdateFixture(t)
	partitioned := appsv1.StatefulSetUpdateStrategy{
		Type:          appsv1.RollingUpdateStatefulSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To[int32](1)},
	}
	setStatefulSetState(t, f, f.inst.RedisStatefulSet(), partitioned, 2, rollingStatus(2, 3, 3, 1, "r-1", "r-2"))

	require.Equal(t, rollingUpdateRequeueInterval, reconcileRolling(t, f).RequeueAfter)
	require.Len(t, f.writes, 1)
	require.Equal(t, pod0, f.writes[0][0])
	require.ElementsMatch(t, []string{pod0, pod2}, f.writes[0][1:])

	// Partition target reached (UpdatedReplicas == 2 == replicas - partition): IsStatefulSetReady is true.
	f.writes = nil
	setStatefulSetState(t, f, f.inst.RedisStatefulSet(), partitioned, 2, rollingStatus(2, 3, 3, 2, "r-1", "r-2"))
	f.RedisReplicationTopology = topologyOf([]string{pod0}, []string{pod1, pod2}, nil)
	f.RedisReplicationAttachedSlaves = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, string) int {
		return 2
	}

	require.Zero(t, reconcileRolling(t, f))
	require.Empty(t, f.writes)
}

func TestRollingUpdateRequeuesQuicklyWhilePodIsRestarting(t *testing.T) {
	rolling := appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType}
	for _, tc := range []struct {
		name   string
		gen    int64
		status appsv1.StatefulSetStatus
	}{
		{"pod terminating or starting", 2, rollingStatus(2, 3, 2, 1, "r-1", "r-2")},
		{"spec updated before controller advances ObservedGeneration", 2, rollingStatus(1, 3, 3, 3, "r-1", "r-1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRollingUpdateFixture(t)
			setStatefulSetState(t, f, f.inst.RedisStatefulSet(), rolling, tc.gen, tc.status)

			require.Equal(t, rollingUpdateRequeueInterval, reconcileRolling(t, f).RequeueAfter)
			require.Empty(t, f.writes)
			require.Empty(t, f.configured)
		})
	}
}

func TestRollingUpdateReattachesWhenSentinelStatefulSetAlsoRolls(t *testing.T) {
	f := newRollingUpdateFixture(t)
	rolling := appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType}
	setStatefulSetState(t, f, f.inst.SentinelStatefulSet(), rolling, 2, rollingStatus(2, 3, 3, 1, "s-1", "s-2"))
	// Newly restarted Sentinel pod is uninitialized while the remaining quorum agrees on pod0.
	f.sentinel["10.0.1.12"] = nil

	require.Equal(t, rollingUpdateRequeueInterval, reconcileRolling(t, f).RequeueAfter)
	require.Len(t, f.writes, 1)
	require.Equal(t, pod0, f.writes[0][0])
	require.ElementsMatch(t, []string{pod0, pod2}, f.writes[0][1:])
	require.Equal(t, []string{pod0}, f.configured)
}

func TestRollingUpdateDefersDemotionForSentinelTrackedReplica(t *testing.T) {
	f := newRollingUpdateFixture(t)
	// Sentinel already tracks pod2 by hostname (announce-hostnames yes).
	f.sentinelClient.(*fakeSentinelInfoClient).replicasByHost = map[string][]string{
		"10.0.1.10": {"10.0.0.11:6379", replicationPodHostname(f.inst, pod2) + ":6379"},
		"10.0.1.11": {"10.0.0.11:6379", replicationPodHostname(f.inst, pod2) + ":6379"},
		"10.0.1.12": {"10.0.0.11:6379", replicationPodHostname(f.inst, pod2) + ":6379"},
	}

	require.Equal(t, 5*time.Second, reconcileRolling(t, f).RequeueAfter)
	require.Empty(t, f.writes)
	require.Equal(t, []string{pod0}, f.configured)
}

func TestRollingUpdateRefusesEmptyMasterHoldingZeroKeys(t *testing.T) {
	f := newRollingUpdateFixture(t)
	f.Checker = keyCountsOf(map[string]int64{pod0: 0, pod1: 0, pod2: 100})

	require.Equal(t, emptyMasterRetryInterval, reconcileRolling(t, f).RequeueAfter)
	require.Empty(t, f.writes)
	require.Empty(t, f.configured)
}

func TestRollingUpdateDefersRetiredAddressRecoveryUntilReady(t *testing.T) {
	for name, topology := range map[string]struct{ masters, slaves []string }{
		"all masters": {masters: []string{pod0, pod1, pod2}},
		"two masters": {masters: []string{pod0, pod2}, slaves: []string{pod1}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRollingUpdateFixture(t)
			// No pod holds the address the Sentinels agree on, and the recorded
			// master holds keys, so the key-count guard does not stop recovery.
			setSentinelIP(f, "10.0.0.99")
			f.inst.Status.MasterNode = pod0
			f.Checker = keyCountsOf(map[string]int64{pod0: 50, pod1: 100, pod2: 100})
			f.RedisReplicationTopology = topologyOf(topology.masters, topology.slaves, nil)

			require.Equal(t, rollingUpdateRequeueInterval, reconcileRolling(t, f).RequeueAfter)
			require.Empty(t, f.writes)
			require.Empty(t, f.configured)

			rolling := appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType}
			setStatefulSetState(t, f, f.inst.RedisStatefulSet(), rolling, 2, rollingStatus(2, 3, 3, 3, "r-2", "r-2"))
			reconcileRolling(t, f)
			require.Len(t, f.writes, 1)
		})
	}
}

func TestRollingUpdateRefusesAddressRetiredBeforeRecheck(t *testing.T) {
	for name, topology := range map[string]struct{ masters, slaves []string }{
		"all masters": {masters: []string{pod0, pod1, pod2}},
		"two masters": {masters: []string{pod0, pod2}, slaves: []string{pod1}},
		"sole master": {masters: []string{pod0}, slaves: []string{pod1, pod2}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRollingUpdateFixture(t)
			f.Checker = keyCountsOf(map[string]int64{pod0: 50, pod1: 100, pod2: 100})
			f.RedisReplicationAttachedSlaves = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, string) int {
				return 0
			}
			observed := topologyOf(topology.masters, topology.slaves, nil)
			f.RedisReplicationTopology = func(ctx context.Context, c kubernetes.Interface, rr *rrvb2.RedisReplication) (k8sutils.RedisReplicationTopology, error) {
				// The readiness gate has passed; the elected pod is replaced now.
				setSentinelIP(f, "10.0.0.99")
				return observed(ctx, c, rr)
			}

			require.NotZero(t, reconcileRolling(t, f).RequeueAfter)
			require.Empty(t, f.writes)
			require.Empty(t, f.configured)
		})
	}
}

func TestRollingUpdatePreservesSentinelSafetyGuards(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*recoveryFixture)
		retry  time.Duration
	}{
		{
			name: "uninitialized sentinels even when revisions differ",
			change: func(f *recoveryFixture) {
				for ip := range f.sentinel {
					f.sentinel[ip] = nil
				}
			},
			retry: rollingUpdateRequeueInterval,
		},
		{
			name: "active sentinel failover",
			change: func(f *recoveryFixture) {
				f.sentinel["10.0.1.12"]["flags"] = "master,failover_in_progress"
			},
			retry: 5 * time.Second,
		},
		{
			name: "disputed sentinel election",
			change: func(f *recoveryFixture) {
				f.sentinel["10.0.1.10"]["ip"], f.sentinel["10.0.1.10"]["config-epoch"] = masterIP, "2"
				f.sentinel["10.0.1.11"]["ip"], f.sentinel["10.0.1.11"]["config-epoch"] = masterIP, "2"
			},
			retry: rollingUpdateRequeueInterval,
		},
		{
			name: "incomplete sentinel observation",
			change: func(f *recoveryFixture) {
				f.sentinelClient.(*fakeSentinelInfoClient).errByHost = map[string]error{"10.0.1.12": errors.New("timeout")}
			},
			retry: rollingUpdateRequeueInterval,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRollingUpdateFixture(t)
			tc.change(f)

			require.Equal(t, tc.retry, reconcileRolling(t, f).RequeueAfter)
			require.Empty(t, f.writes)
			require.Empty(t, f.configured)
		})
	}
}

func TestRollingUpdatePreservesStatefulSetSafetyGuards(t *testing.T) {
	rolling := appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType}
	onDelete := appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}

	for _, tc := range []struct {
		name           string
		targetSentinel bool
		clearSentinels bool
		strategy       appsv1.StatefulSetUpdateStrategy
		gen            int64
		status         appsv1.StatefulSetStatus
		retry          time.Duration
	}{
		{"fresh bootstrap with unready pods and uninitialized sentinels", false, true, rolling, 1, rollingStatus(1, 3, 2, 3, "r-1", "r-1"), 30 * time.Second},
		{"OnDelete data StatefulSet stays blocked", false, false, onDelete, 2, rollingStatus(2, 3, 3, 1, "r-1", "r-2"), 30 * time.Second},
		{"OnDelete sentinel StatefulSet stays blocked", true, false, onDelete, 2, rollingStatus(2, 3, 3, 1, "s-1", "s-2"), 30 * time.Second},
		{"scale-down with template change waits for surplus pods", false, false, rolling, 2, rollingStatus(2, 4, 3, 1, "r-1", "r-2"), rollingUpdateRequeueInterval},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRollingUpdateFixture(t)
			if tc.clearSentinels {
				for ip := range f.sentinel {
					f.sentinel[ip] = nil
				}
			}
			stsName := f.inst.RedisStatefulSet()
			if tc.targetSentinel {
				stsName = f.inst.SentinelStatefulSet()
			}
			setStatefulSetState(t, f, stsName, tc.strategy, tc.gen, tc.status)

			require.Equal(t, tc.retry, reconcileRolling(t, f).RequeueAfter)
			require.Empty(t, f.writes)
			require.Empty(t, f.configured)
		})
	}
}

func TestRollingUpdateSkipsDynamicConfigUntilStatefulSetIsReady(t *testing.T) {
	f := newRollingUpdateFixture(t)
	var live rrvb2.RedisReplication
	require.NoError(t, f.Get(context.Background(), client.ObjectKeyFromObject(f.inst), &live))
	live.Spec.RedisConfig = &commonapi.RedisConfig{
		DynamicConfig: []string{"maxmemory-policy allkeys-lru"},
	}
	live.Spec.KubernetesConfig.ExistingPasswordSecret = &commonapi.ExistingPasswordSecret{
		Name: ptr.To("dynamic-config-secret"),
		Key:  ptr.To("password"),
	}
	require.NoError(t, f.Update(context.Background(), &live))

	secretReads := 0
	f.K8sClient.(*fake.Clientset).PrependReactor("get", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.GetAction).GetName() == "dynamic-config-secret" {
			secretReads++
		}
		return false, nil, nil
	})

	require.Equal(t, rollingUpdateRequeueInterval, reconcileRolling(t, f).RequeueAfter)
	require.Len(t, f.writes, 1)
	assert.Zero(t, secretReads, "dynamic config must not run while StatefulSet is not ready")
}

func TestRollingUpdateDefersRepairWhilePrimaryPodIsTerminating(t *testing.T) {
	f := newRollingUpdateFixture(t)
	pods := f.K8sClient.CoreV1().Pods(f.inst.Namespace)
	primary, err := pods.Get(context.Background(), pod0, metav1.GetOptions{})
	require.NoError(t, err)
	now := metav1.Now()
	primary.DeletionTimestamp = &now
	_, err = pods.Update(context.Background(), primary, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.Equal(t, rollingUpdateRequeueInterval, reconcileRolling(t, f).RequeueAfter)
	require.Empty(t, f.writes)
	require.Empty(t, f.configured)
}

type flippingStatefulSetService struct {
	ready bool
}

func (f *flippingStatefulSetService) IsStatefulSetReady(context.Context, string, string) bool {
	return f.ready
}

func (f *flippingStatefulSetService) GetStatefulSetReplicas(context.Context, string, string) int32 {
	return 3
}

func TestRollingUpdateHandlesSentinelBecomingReadyBetweenReads(t *testing.T) {
	f := newRollingUpdateFixture(t)
	// Simulate IsStatefulSetReady returning false right before the Sentinel StatefulSet snapshot is already Ready.
	f.StatefulSet = &flippingStatefulSetService{ready: false}

	require.Equal(t, rollingUpdateRequeueInterval, reconcileRolling(t, f).RequeueAfter)
	require.Len(t, f.writes, 1)
	require.Equal(t, pod0, f.writes[0][0])
	require.ElementsMatch(t, []string{pod0, pod2}, f.writes[0][1:])
}

func TestStandaloneSentinelFastRequeuesDuringRollingUpdate(t *testing.T) {
	f := newRollingUpdateFixture(t)
	f.useStandaloneSentinel(t)
	rolling := appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType}
	setStatefulSetState(t, f, f.inst.RedisStatefulSet(), rolling, 2, rollingStatus(2, 3, 3, 1, "r-1", "r-2"))
	setPodIP(t, f, pod2, "10.0.0.22")
	setSentinelIP(f, "10.0.0.10")

	require.Equal(t, rollingUpdateRequeueInterval, reconcileRolling(t, f).RequeueAfter)
	require.Len(t, f.writes, 1)
	require.Equal(t, pod0, f.writes[0][0])
	require.ElementsMatch(t, []string{pod0, pod2}, f.writes[0][1:])
}

func TestClassifyStatefulSetRollout(t *testing.T) {
	rolling := appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType}
	onDelete := appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	partitioned := appsv1.StatefulSetUpdateStrategy{
		Type:          appsv1.RollingUpdateStatefulSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To[int32](1)},
	}
	makeSTS := func(gen int64, strategy appsv1.StatefulSetUpdateStrategy, status appsv1.StatefulSetStatus) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Generation: gen},
			Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To[int32](3), UpdateStrategy: strategy},
			Status:     status,
		}
	}
	for _, tc := range []struct {
		name string
		sts  *appsv1.StatefulSet
		want statefulSetRolloutState
	}{
		{"nil statefulset", nil, statefulSetUnready},
		{"OnDelete strategy", makeSTS(2, onDelete, rollingStatus(2, 3, 3, 1, "r-1", "r-2")), statefulSetUnready},
		{"fresh creation unobserved generation", makeSTS(1, rolling, appsv1.StatefulSetStatus{}), statefulSetUnready},
		{"existing statefulset awaiting ObservedGeneration", makeSTS(2, rolling, rollingStatus(1, 3, 3, 3, "r-1", "r-1")), statefulSetRollingPodsUnready},
		{"same revision pod crash is not a rollout", makeSTS(1, rolling, rollingStatus(1, 3, 2, 3, "r-1", "r-1")), statefulSetUnready},
		{"rolling update with all pods ready", makeSTS(2, rolling, rollingStatus(2, 3, 3, 1, "r-1", "r-2")), statefulSetRollingPodsReady},
		{"rolling update with pod restarting", makeSTS(2, rolling, rollingStatus(2, 3, 2, 1, "r-1", "r-2")), statefulSetRollingPodsUnready},
		{"partitioned rollout still updating", makeSTS(2, partitioned, rollingStatus(2, 3, 3, 1, "r-1", "r-2")), statefulSetRollingPodsReady},
		{"partitioned rollout completed with later unready pod", makeSTS(2, partitioned, rollingStatus(2, 3, 2, 2, "r-1", "r-2")), statefulSetUnready},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, classifyStatefulSetRollout(tc.sts))
		})
	}
}
