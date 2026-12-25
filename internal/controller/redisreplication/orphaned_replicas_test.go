package redisreplication

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	rsvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redissentinel/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	masterIP = "10.0.0.11"
	oldIP    = "10.0.0.5"
)

type recoveryFixture struct {
	*Reconciler
	inst       *rrvb2.RedisReplication
	sentinel   map[string]map[string]string
	info       map[string]map[string]string
	probes     int
	writes     [][]string
	configured []string
}

func (f *recoveryFixture) ReplicationInfo(_ context.Context, conn redis.ConnectionInfo) (map[string]string, error) {
	f.probes++
	info, ok := f.info[conn.Host]
	if !ok {
		return nil, errors.New("redis unavailable")
	}
	return info, nil
}

func newRecoveryFixture(t *testing.T) *recoveryFixture {
	t.Helper()
	inst := newSentinelReplicationInstanceForTest()
	inst.UID = "replication-uid"
	inst.Finalizers = []string{RedisReplicationFinalizer}
	require.NoError(t, rrvb2.AddToScheme(scheme.Scheme))
	master := inst.Name + "-1"
	replicas := []string{inst.Name + "-0", inst.Name + "-2"}
	f := &recoveryFixture{inst: inst, sentinel: map[string]map[string]string{}, info: map[string]map[string]string{}}
	labels := common.GetRedisLabels(inst.SentinelStatefulSet(), common.SetupTypeSentinel, "sentinel", inst.GetLabels())
	redisLabels := common.GetRedisLabels(inst.Name, common.SetupTypeReplication, "replication", inst.GetLabels())
	pods := []runtime.Object{replicationSTS(inst), embeddedSentinelSTS(inst)}
	for i := 0; i < 3; i++ {
		name := fmt.Sprintf("%s-%d", inst.Name, i)
		ip := fmt.Sprintf("10.0.0.%d", 10+i)
		pods = append(pods, newRunningPodForTest(inst.Namespace, name, ip, redisLabels, true))
		f.info[ip] = map[string]string{"role": "slave", "master_host": oldIP, "master_link_status": "down"}
		ip = fmt.Sprintf("10.0.1.%d", 10+i)
		pods = append(pods, newRunningPodForTest(inst.Namespace, fmt.Sprintf("%s-%d", inst.SentinelStatefulSet(), i), ip, labels, true))
		f.sentinel[ip] = map[string]string{"name": rrvb2.DefaultSentinelMasterName, "ip": masterIP, "port": "6379", "flags": "master", "config-epoch": "1"}
	}
	f.info[masterIP] = map[string]string{"role": "master", "connected_slaves": "0"}
	f.Reconciler = &Reconciler{
		Client:                     clientfake.NewClientBuilder().WithScheme(scheme.Scheme).WithStatusSubresource(inst).WithObjects(inst.DeepCopy()).Build(),
		K8sClient:                  fake.NewSimpleClientset(pods...),
		StatefulSet:                &fakeStatefulSetService{},
		Healer:                     &fakeHealer{},
		recoveryProbe:              f,
		Checker:                    keyCountsOf(map[string]int64{master: 0, replicas[0]: 0, replicas[1]: 0}),
		RedisReplicationTopology:   topologyOf([]string{master}, replicas, nil),
		RedisReplicationRealMaster: func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string { return "" },
		sentinelClient:             &fakeSentinelInfoClient{infoByHost: f.sentinel},
		CreateRedisReplicationLink: func(_ context.Context, _ kubernetes.Interface, _ *rrvb2.RedisReplication, pods []string, target string) error {
			require.Equal(t, master, target)
			f.writes = append(f.writes, pods)
			return nil
		},
		ConfigureSentinel: func(_ context.Context, _ *rrvb2.RedisReplication, target string) error {
			f.configured = append(f.configured, target)
			for host := range f.sentinel {
				f.sentinel[host] = map[string]string{"name": rrvb2.DefaultSentinelMasterName, "ip": masterIP, "port": "6379", "flags": "master", "config-epoch": "1"}
			}
			return nil
		},
	}
	return f
}

func (f *recoveryFixture) reconcile(t *testing.T) time.Duration {
	t.Helper()
	result, err := f.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.inst)})
	require.NoError(t, err)
	return result.RequeueAfter
}

func (f *recoveryFixture) setAttachedSlaves(t *testing.T, count int) {
	t.Helper()
	f.info[masterIP]["connected_slaves"] = strconv.Itoa(count)
	reads := 0
	f.RedisReplicationAttachedSlaves = func(_ context.Context, _ kubernetes.Interface, _ *rrvb2.RedisReplication, master string) int {
		require.Equal(t, pod1, master)
		reads++
		return count
	}
	t.Cleanup(func() { require.Equal(t, 1, reads) })
}

func (f *recoveryFixture) useStandaloneSentinel(t *testing.T) {
	t.Helper()
	f.inst.Spec.Sentinel = nil
	rs := newStandaloneSentinelForTest("sentinel", f.inst.Name)
	require.NoError(t, rsvb2.AddToScheme(f.Scheme()))
	f.Client = clientfake.NewClientBuilder().WithScheme(f.Scheme()).WithStatusSubresource(f.inst).WithObjects(f.inst.DeepCopy(), rs).Build()
	master := newRunningPodForTest(f.inst.Namespace, pod1, masterIP, map[string]string{"app": f.inst.Name}, true)
	f.K8sClient = fake.NewSimpleClientset(append(standaloneSentinelObjects(rs), master)...)
	for _, report := range f.sentinel {
		report["name"] = rs.Spec.RedisSentinelConfig.MasterGroupName
	}
}

func TestReconcilePartiallyDisconnectedReplicas(t *testing.T) {
	for _, tc := range []struct {
		name       string
		standalone bool
		upstream   string
		orphanKeys int64
		wantWrite  bool
		retry      time.Duration
	}{
		{"embedded Sentinel with orphan", false, oldIP, 0, true, 30 * time.Second},
		{"embedded Sentinel with reconnecting replica", false, masterIP, 0, false, 30 * time.Second},
		{"standalone Sentinel with orphan", true, oldIP, 0, true, 30 * time.Second},
		{"standalone Sentinel with empty master and orphan holding data", true, oldIP, 100, false, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			if tc.standalone {
				f.useStandaloneSentinel(t)
			}
			f.setAttachedSlaves(t, 1)
			f.info["10.0.0.10"]["master_host"] = masterIP
			f.info["10.0.0.10"]["master_link_status"] = "up"
			f.info["10.0.0.12"]["master_host"] = tc.upstream
			f.Checker = keyCountsOf(map[string]int64{pod1: 0, pod2: tc.orphanKeys})

			require.Equal(t, tc.retry, f.reconcile(t))
			require.Len(t, f.sentinelClient.(*fakeSentinelInfoClient).connections, 6)
			require.Equal(t, 3, f.probes)
			require.Empty(t, f.configured)
			if tc.wantWrite {
				require.Equal(t, [][]string{{pod2, pod1}}, f.writes)
			} else {
				require.Empty(t, f.writes)
			}
		})
	}
}

func TestReconcileSkipsRecoveryWhenAllReplicasAreAttached(t *testing.T) {
	f := newRecoveryFixture(t)
	f.setAttachedSlaves(t, 2)
	for _, host := range []string{"10.0.0.10", "10.0.0.12"} {
		f.info[host]["master_host"] = masterIP
		f.info[host]["master_link_status"] = "up"
	}

	require.Equal(t, 30*time.Second, f.reconcile(t))
	require.Len(t, f.sentinelClient.(*fakeSentinelInfoClient).connections, 3)
	require.Zero(t, f.probes)
	require.Empty(t, f.writes)
}

func TestReconcileRepairsOnlyOrphanedReplicas(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		firstUpstream, firstLink string
		wantBoth                 bool
	}{
		{"both follow the old IP", oldIP, "down", true},
		{"one is reconnecting to the master", masterIP, "down", false},
		{"one link is up", oldIP, "up", false},
		{"one follows a hostname", "redis.example", "down", false},
		{"one follows another current pod", "10.0.0.12", "down", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			f.sentinel["10.0.1.12"] = nil
			f.info["10.0.0.10"]["master_host"] = tc.firstUpstream
			f.info["10.0.0.10"]["master_link_status"] = tc.firstLink
			require.Equal(t, 30*time.Second, f.reconcile(t))
			require.Len(t, f.writes, 1)
			want := []string{f.inst.Name + "-1", f.inst.Name + "-2"}
			if tc.wantBoth {
				want = append(want, f.inst.Name+"-0")
			}
			require.ElementsMatch(t, want, f.writes[0])
			require.Empty(t, f.configured)
		})
	}
}

func TestReconcileWaitsForStableSentinels(t *testing.T) {
	for _, tc := range []struct {
		name   string
		retry  time.Duration
		reads  int
		change func(*recoveryFixture)
	}{
		{"leader is failing over", 5 * time.Second, 3, func(f *recoveryFixture) {
			f.sentinel["10.0.1.12"]["flags"] = "master,failover_in_progress,force_failover"
		}},
		{"minority monitors the candidate", 30 * time.Second, 6, func(f *recoveryFixture) { f.sentinel["10.0.1.11"]["ip"] = oldIP; f.sentinel["10.0.1.12"]["ip"] = oldIP }},
		{"one sentinel dissents", 30 * time.Second, 6, func(f *recoveryFixture) { f.sentinel["10.0.1.12"]["ip"] = oldIP }},
		{"monitored voters disagree", 5 * time.Second, 3, func(f *recoveryFixture) { f.sentinel["10.0.1.11"]["ip"] = oldIP; f.sentinel["10.0.1.12"] = nil }},
		{"one sentinel cannot be checked", 5 * time.Second, 6, func(f *recoveryFixture) {
			f.sentinelClient.(*fakeSentinelInfoClient).errByHost = map[string]error{"10.0.1.12": errors.New("sentinel unavailable")}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			tc.change(f)
			for round := 0; round < 2; round++ {
				reads := len(f.sentinelClient.(*fakeSentinelInfoClient).connections)
				require.Equal(t, tc.retry, f.reconcile(t))
				require.Len(t, f.sentinelClient.(*fakeSentinelInfoClient).connections, reads+tc.reads)
				require.Empty(t, f.configured)
				require.Empty(t, f.writes)
			}
		})
	}
}

func TestReconcileSkipsRecoveryWithoutRedisEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*recoveryFixture)
		retry  time.Duration
	}{
		{"incomplete topology", func(f *recoveryFixture) {
			for ip := range f.sentinel {
				f.sentinel[ip] = nil
			}
			f.RedisReplicationTopology = topologyOf([]string{f.inst.Name + "-1"}, []string{f.inst.Name + "-0"}, []string{f.inst.Name + "-2"})
		}, 30 * time.Second},
		{"all replicas already attached", func(f *recoveryFixture) { f.info[masterIP]["connected_slaves"] = "2" }, 30 * time.Second},
		{"redis role changed", func(f *recoveryFixture) { f.info["10.0.0.12"]["role"] = "master" }, 30 * time.Second},
		{"empty master and replica holds data", func(f *recoveryFixture) {
			f.Checker = keyCountsOf(map[string]int64{f.inst.Name + "-1": 0, f.inst.Name + "-0": 100, f.inst.Name + "-2": 0})
		}, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			tc.change(f)
			require.Equal(t, tc.retry, f.reconcile(t))
			require.Empty(t, f.configured)
			require.Empty(t, f.writes)
		})
	}
}

func TestReconcileRetriesSoonWhenOrphanRecoveryLinkFails(t *testing.T) {
	f := newRecoveryFixture(t)
	f.CreateRedisReplicationLink = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string, string) error {
		return errors.New("dial tcp 10.0.0.11:6379: i/o timeout")
	}

	require.Equal(t, 10*time.Second, f.reconcile(t))
	require.Empty(t, f.configured)
}

func TestSentinelConfirmsMasterUsesConfiguredGroupName(t *testing.T) {
	inst := &rrvb2.RedisReplication{
		ObjectMeta: metav1.ObjectMeta{Name: "rr", Namespace: "ns"},
		Spec: rrvb2.RedisReplicationSpec{
			Sentinel: &rrvb2.Sentinel{MasterGroupName: "cache-primary"},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "rr-0", Namespace: "ns"},
		Status:     corev1.PodStatus{PodIP: "10.0.0.10"},
	}
	report := func(name string) map[string]string {
		return map[string]string{"name": name, "ip": "10.0.0.10", "port": "6379", "flags": "master"}
	}
	assert.True(t, sentinelConfirmsMaster(report("cache-primary"), inst, pod))
	assert.False(t, sentinelConfirmsMaster(report("mymaster"), inst, pod))
}
