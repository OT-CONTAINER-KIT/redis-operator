package redisreplication

import (
	"context"
	"errors"
	"testing"
	"time"

	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

func setSentinelIP(f *recoveryFixture, ip string) {
	for _, fields := range f.sentinel {
		if fields != nil {
			fields["ip"] = ip
		}
	}
}

func TestEmbeddedSentinelRecoversSoleMasterWhenSentinelsMonitorRetiredAddress(t *testing.T) {
	t.Run("reattaches all orphaned replicas and reconfigures Sentinels", func(t *testing.T) {
		f := newRecoveryFixture(t)
		setSentinelIP(f, oldIP)

		require.Equal(t, 30*time.Second, f.reconcile(t))
		require.Len(t, f.writes, 1)
		require.ElementsMatch(t, []string{pod0, pod2, pod1}, f.writes[0])
		require.Equal(t, []string{pod1}, f.configured)
		require.Equal(t, pod1, f.Healer.(*fakeHealer).master)
	})

	t.Run("reattaches partial orphan and reconfigures Sentinels", func(t *testing.T) {
		f := newRecoveryFixture(t)
		setSentinelIP(f, oldIP)
		f.setAttachedSlaves(t, 1)
		f.info["10.0.0.10"]["master_host"] = masterIP
		f.info["10.0.0.10"]["master_link_status"] = "up"

		require.Equal(t, 30*time.Second, f.reconcile(t))
		require.Equal(t, [][]string{{pod2, pod1}}, f.writes)
		require.Equal(t, []string{pod1}, f.configured)
	})

	t.Run("two Sentinels on retired IP and one uninitialized still recover", func(t *testing.T) {
		f := newRecoveryFixture(t)
		setSentinelIP(f, oldIP)
		f.sentinel["10.0.1.12"] = nil

		require.Equal(t, 30*time.Second, f.reconcile(t))
		require.Len(t, f.writes, 1)
		require.Equal(t, []string{pod1}, f.configured)
	})

	t.Run("refuses empty master holding zero keys when orphan has data", func(t *testing.T) {
		f := newRecoveryFixture(t)
		setSentinelIP(f, oldIP)
		f.Checker = keyCountsOf(map[string]int64{pod1: 0, pod0: 100, pod2: 0})
		// Everything else would allow a promotion, so the refusal stands
		// because the Sentinels still watch the address of the lost master.
		f.info[pod0IP], f.info[masterIP], f.info[pod2IP] = replicaInfo(500), restartedMasterInfo(), replicaInfo(0)
		promoter := &emptyMasterFixture{recoveryFixture: f}
		f.promoter = promoter

		require.Equal(t, time.Minute, f.reconcile(t))
		require.Empty(t, f.writes)
		require.Empty(t, f.configured)
		require.Empty(t, promoter.promoted)
	})
}

func TestEmbeddedSentinelRecoversAllMastersWhenSentinelsMonitorRetiredAddress(t *testing.T) {
	f := newRecoveryFixture(t)
	setSentinelIP(f, oldIP)
	f.RedisReplicationTopology = topologyOf([]string{pod0, pod1, pod2}, nil, nil)
	f.sentinelClient.(*fakeSentinelInfoClient).replicasByHost = map[string][]string{
		"10.0.1.10": {"10.0.0.10:6379", "10.0.0.12:6379"},
	}
	f.CreateRedisReplicationLink = func(_ context.Context, _ kubernetes.Interface, _ *rrvb2.RedisReplication, pods []string, target string) error {
		require.Equal(t, pod0, target)
		f.writes = append(f.writes, pods)
		f.RedisReplicationTopology = topologyOf([]string{pod0}, []string{pod1, pod2}, nil)
		return nil
	}

	require.Equal(t, 30*time.Second, f.reconcile(t))
	require.Len(t, f.writes, 1)
	require.ElementsMatch(t, []string{pod0, pod1, pod2}, f.writes[0])
	require.Equal(t, []string{pod0}, f.configured)
	require.Equal(t, pod0, f.Healer.(*fakeHealer).master)
}

func markPodUnready(t *testing.T, f *recoveryFixture, podName string) {
	t.Helper()
	pods := f.K8sClient.CoreV1().Pods(f.inst.Namespace)
	pod, err := pods.Get(context.Background(), podName, metav1.GetOptions{})
	require.NoError(t, err)
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	_, err = pods.UpdateStatus(context.Background(), pod, metav1.UpdateOptions{})
	require.NoError(t, err)
}

func TestRetiredAddressSafetyGuardsHold(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*recoveryFixture)
		retry  time.Duration
	}{
		{"Sentinel monitors a live slave pod in disconnected-replica state", func(f *recoveryFixture) { setSentinelIP(f, "10.0.0.12") }, 30 * time.Second},
		{"Sentinel monitors a live slave pod in multi-master state", func(f *recoveryFixture) {
			setSentinelIP(f, "10.0.0.12")
			f.RedisReplicationTopology = topologyOf([]string{pod0, pod1}, []string{pod2}, nil)
		}, 5 * time.Second},
		{"Sentinels disagree on retired vs current IP", func(f *recoveryFixture) {
			setSentinelIP(f, oldIP)
			f.sentinel["10.0.1.12"]["ip"] = masterIP
		}, 30 * time.Second},
		{"one Sentinel unreachable while others monitor retired IP", func(f *recoveryFixture) {
			setSentinelIP(f, oldIP)
			f.sentinelClient.(*fakeSentinelInfoClient).errByHost = map[string]error{"10.0.1.12": errors.New("timeout")}
		}, 5 * time.Second},
		{"failover in progress on retired IP", func(f *recoveryFixture) {
			setSentinelIP(f, oldIP)
			f.sentinel["10.0.1.12"]["flags"] = "master,failover_in_progress"
		}, 5 * time.Second},
		{"incomplete Redis topology", func(f *recoveryFixture) {
			setSentinelIP(f, oldIP)
			f.RedisReplicationTopology = topologyOf([]string{pod1}, []string{pod0}, []string{pod2})
		}, 30 * time.Second},
		{"Redis pod not ready", func(f *recoveryFixture) {
			setSentinelIP(f, oldIP)
			markPodUnready(t, f, pod2)
		}, 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			tc.change(f)

			require.Equal(t, tc.retry, f.reconcile(t))
			require.Empty(t, f.writes)
			require.Empty(t, f.configured)
		})
	}
}

func TestStandaloneSentinelRecoversWhenSentinelsMonitorRetiredAddress(t *testing.T) {
	t.Run("disconnected replicas with sole master", func(t *testing.T) {
		f := newRecoveryFixture(t)
		f.useStandaloneSentinel(t)
		setSentinelIP(f, oldIP)
		pods := f.K8sClient.CoreV1().Pods(f.inst.Namespace)
		for _, name := range []string{pod0, pod2} {
			_, err := pods.Get(context.Background(), name, metav1.GetOptions{})
			if err != nil {
				ip := "10.0.0.10"
				if name == pod2 {
					ip = "10.0.0.12"
				}
				_, err = pods.Create(context.Background(), newRunningPodForTest(f.inst.Namespace, name, ip, map[string]string{"app": f.inst.Name}, true), metav1.CreateOptions{})
				require.NoError(t, err)
			}
		}

		require.Equal(t, 30*time.Second, f.reconcile(t))
		require.Len(t, f.writes, 1)
		require.ElementsMatch(t, []string{pod0, pod1, pod2}, f.writes[0])
	})

	t.Run("all pods restarted as masters", func(t *testing.T) {
		f := newRecoveryFixture(t)
		f.useStandaloneSentinel(t)
		setSentinelIP(f, oldIP)
		f.RedisReplicationTopology = topologyOf([]string{pod0, pod1, pod2}, nil, nil)
		f.sentinelClient.(*fakeSentinelInfoClient).replicasByHost = map[string][]string{
			"10.0.1.10": {"10.0.0.10:6379"},
		}
		f.CreateRedisReplicationLink = func(_ context.Context, _ kubernetes.Interface, _ *rrvb2.RedisReplication, pods []string, target string) error {
			require.Equal(t, pod0, target)
			f.writes = append(f.writes, pods)
			return nil
		}
		pods := f.K8sClient.CoreV1().Pods(f.inst.Namespace)
		for _, p := range []struct{ name, ip string }{{pod0, "10.0.0.10"}, {pod2, "10.0.0.12"}} {
			if _, err := pods.Get(context.Background(), p.name, metav1.GetOptions{}); err != nil {
				_, err = pods.Create(context.Background(), newRunningPodForTest(f.inst.Namespace, p.name, p.ip, map[string]string{"app": f.inst.Name}, true), metav1.CreateOptions{})
				require.NoError(t, err)
			}
		}

		require.Equal(t, 30*time.Second, f.reconcile(t))
		require.Len(t, f.writes, 1)
		require.ElementsMatch(t, []string{pod0, pod1, pod2}, f.writes[0])
	})
}

func TestBootstrapReplicationMasterIgnoresDemotedStatusMasterNode(t *testing.T) {
	f := newRecoveryFixture(t)
	f.inst.Status.MasterNode = pod2
	f.RedisReplicationTopology = topologyOf([]string{pod0, pod1}, []string{pod2}, nil)
	f.RedisReplicationRealMaster = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string {
		return ""
	}
	got := f.bootstrapReplicationMaster(context.Background(), f.inst, []string{pod0, pod1})
	require.NotEqual(t, pod2, got)
	require.Contains(t, []string{pod0, pod1}, got)
}
