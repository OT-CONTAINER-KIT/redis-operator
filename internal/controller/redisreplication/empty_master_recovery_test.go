package redisreplication

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	redishealer "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common/redis"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	pod0IP        = "10.0.0.10"
	pod2IP        = "10.0.0.12"
	lostStream    = "4610737d8e8c75bfd5e22b2e90a32bc33df5290d"
	restartStream = "93495113e33d52a214d8082fe7f5d807cf9de6e3"
	promoteStream = "2bafdb9a3eb49e3598c2c12aa113b43b555fe8ec"
	noStream      = "0000000000000000000000000000000000000000"
)

type replicationLink struct {
	pods   []string
	master string
}

// emptyMasterFixture is a replication whose master pod1 restarted empty while
// pod0 and pod2 still hold the dataset of the lost master.
type emptyMasterFixture struct {
	*recoveryFixture
	promoted []string
	links    []replicationLink
}

func replicaInfo(offset int64) map[string]string {
	return map[string]string{
		"role": "slave", "master_host": oldIP, "master_link_status": "down", "connected_slaves": "0",
		"master_replid": lostStream, "master_repl_offset": strconv.FormatInt(offset, 10),
		"master_replid2": noStream, "second_repl_offset": "-1",
	}
}

func restartedMasterInfo() map[string]string {
	return map[string]string{
		"role": "master", "connected_slaves": "0",
		"master_replid": restartStream, "master_repl_offset": "0",
		"master_replid2": noStream, "second_repl_offset": "-1",
	}
}

func promotedInfo(before map[string]string) map[string]string {
	offset, _ := strconv.ParseInt(before["master_repl_offset"], 10, 64)
	return map[string]string{
		"role": "master", "connected_slaves": "0",
		"master_replid": promoteStream, "master_repl_offset": before["master_repl_offset"],
		"master_replid2": before["master_replid"], "second_repl_offset": strconv.FormatInt(offset+1, 10),
	}
}

func newEmptyMasterFixture(t *testing.T, standalone bool) *emptyMasterFixture {
	t.Helper()
	f := &emptyMasterFixture{recoveryFixture: newRecoveryFixture(t)}
	if standalone {
		f.useStandaloneSentinel(t)
	}
	f.Checker = keyCountsOf(map[string]int64{pod0: 100, pod1: 0, pod2: 100})
	f.info[pod0IP] = replicaInfo(500)
	f.info[masterIP] = restartedMasterInfo()
	f.info[pod2IP] = replicaInfo(500)
	for _, report := range f.sentinel {
		report["num-slaves"] = "0"
	}
	f.promoter = f
	f.CreateRedisReplicationLink = func(_ context.Context, _ kubernetes.Interface, _ *rrvb2.RedisReplication, pods []string, master string) error {
		f.links = append(f.links, replicationLink{pods: pods, master: master})
		var replicas []string
		for _, pod := range []string{pod0, pod1, pod2} {
			if pod != master {
				replicas = append(replicas, pod)
			}
		}
		f.RedisReplicationTopology = topologyOf([]string{master}, replicas, nil)
		f.RedisReplicationRealMaster = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string { return master }
		return nil
	}
	f.ConfigureSentinel = func(_ context.Context, _ *rrvb2.RedisReplication, master string) error {
		f.configured = append(f.configured, master)
		return nil
	}
	return f
}

func (f *emptyMasterFixture) PromoteToMaster(_ context.Context, conn redis.ConnectionInfo) error {
	f.promoted = append(f.promoted, conn.Host)
	f.info[conn.Host] = promotedInfo(f.info[conn.Host])
	if conn.Host == pod0IP {
		f.RedisReplicationTopology = topologyOf([]string{pod1, pod0}, []string{pod2}, nil)
	} else {
		f.RedisReplicationTopology = topologyOf([]string{pod1, pod2}, []string{pod0}, nil)
	}
	return nil
}

// interruptedPromotion leaves pod0 promoted with no pod attached to it.
func (f *emptyMasterFixture) interruptedPromotion() {
	f.info[pod0IP] = promotedInfo(f.info[pod0IP])
	f.RedisReplicationTopology = topologyOf([]string{pod1, pod0}, []string{pod2}, nil)
}

func (f *emptyMasterFixture) withoutSentinel(t *testing.T) {
	t.Helper()
	f.inst.Spec.Sentinel = nil
	f.Client = clientfake.NewClientBuilder().WithScheme(f.Scheme()).WithStatusSubresource(f.inst).WithObjects(f.inst.DeepCopy()).Build()
}

func (f *emptyMasterFixture) uninitializeSentinels() {
	for host := range f.sentinel {
		f.sentinel[host] = nil
	}
}

func (f *emptyMasterFixture) recordedMaster(t *testing.T) string {
	t.Helper()
	var inst rrvb2.RedisReplication
	require.NoError(t, f.Get(context.Background(), client.ObjectKeyFromObject(f.inst), &inst))
	return inst.Status.MasterNode
}

func (f *emptyMasterFixture) requireUntouched(t *testing.T) {
	t.Helper()
	require.Empty(t, f.promoted)
	require.Empty(t, f.links)
	require.Empty(t, f.configured)
}

func TestEmptyMasterRecoveryPromotesThenAttaches(t *testing.T) {
	allPods := []string{pod1, pod0, pod2}
	for _, tc := range []struct {
		name           string
		prepare        func(*testing.T, *emptyMasterFixture)
		standalone     bool
		wantConfigured []string
	}{
		{"embedded Sentinels watch the empty master", func(*testing.T, *emptyMasterFixture) {}, false, []string{pod0}},
		{"standalone Sentinels watch the empty master", func(*testing.T, *emptyMasterFixture) {}, true, nil},
		{"standalone Sentinels monitor nothing", func(_ *testing.T, f *emptyMasterFixture) { f.uninitializeSentinels() }, true, nil},
		{"two Sentinels watch the empty master and one monitors nothing", func(_ *testing.T, f *emptyMasterFixture) { f.sentinel["10.0.1.12"] = nil }, true, nil},
		{"no Sentinel is linked", func(t *testing.T, f *emptyMasterFixture) {
			t.Helper()
			f.withoutSentinel(t)
		}, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEmptyMasterFixture(t, tc.standalone)
			tc.prepare(t, f)

			require.Equal(t, promotedMasterRecheckInterval, f.reconcile(t))
			require.Equal(t, []string{pod0IP}, f.promoted)
			require.Empty(t, f.links, "the promoted pod is verified by the next pass before any pod is attached")
			require.Equal(t, pod0, f.recordedMaster(t))

			require.Equal(t, 30*time.Second, f.reconcile(t))
			require.Equal(t, []string{pod0IP}, f.promoted)
			require.Equal(t, []replicationLink{{pods: allPods, master: pod0}}, f.links)
			require.Equal(t, tc.wantConfigured, f.configured)
			require.Equal(t, pod0, f.recordedMaster(t))

			require.Equal(t, 30*time.Second, f.reconcile(t))
			require.Len(t, f.promoted, 1)
			require.Len(t, f.links, 1)
		})
	}
}

func TestEmptyMasterRecoveryPromotesThePodEveryOtherCanContinueFrom(t *testing.T) {
	f := newEmptyMasterFixture(t, true)
	f.info[pod2IP] = replicaInfo(700)

	require.Equal(t, promotedMasterRecheckInterval, f.reconcile(t))
	require.Equal(t, []string{pod2IP}, f.promoted)
	require.Equal(t, pod2, f.recordedMaster(t))
}

func TestEmptyMasterRecoveryResumesAPromotionThatWasNotRecorded(t *testing.T) {
	for _, standalone := range []bool{false, true} {
		f := newEmptyMasterFixture(t, standalone)
		f.interruptedPromotion()

		require.Equal(t, 30*time.Second, f.reconcile(t))
		require.Empty(t, f.promoted, "the pod that already is a master is kept")
		require.Equal(t, []replicationLink{{pods: []string{pod1, pod0, pod2}, master: pod0}}, f.links)
		require.Equal(t, pod0, f.recordedMaster(t))
	}
}

// A master that was flushed on purpose keeps its replication offset, and loses
// its replication ID once repl-backlog-ttl passes without a replica.
func TestEmptyMasterRecoveryKeepsRefusingAFlushedMaster(t *testing.T) {
	for name, change := range map[string]func(map[string]string){
		"same stream, ahead of the replicas": func(info map[string]string) {
			info["master_replid"], info["master_repl_offset"] = lostStream, "900"
		},
		"replication ID rotated after repl-backlog-ttl": func(info map[string]string) { info["master_repl_offset"] = "900" },
		"restarted from a dump of the flushed dataset": func(info map[string]string) {
			info["master_replid2"], info["second_repl_offset"] = lostStream, "901"
		},
		"a replica is attached to it": func(info map[string]string) { info["connected_slaves"] = "1" },
	} {
		t.Run(name, func(t *testing.T) {
			for _, standalone := range []bool{false, true} {
				f := newEmptyMasterFixture(t, standalone)
				change(f.info[masterIP])

				require.Equal(t, emptyMasterRetryInterval, f.reconcile(t))
				f.requireUntouched(t)
			}
		})
	}
}

// lateFailingSentinel answers the first passes over the Sentinels and then
// stops answering on one of them, as a Sentinel that goes away mid-reconcile.
type lateFailingSentinel struct {
	redis.Client
	host      string
	answering int
}

type unreachableSentinel struct{ redis.Service }

func (unreachableSentinel) SentinelMaster(context.Context, string) (map[string]string, error) {
	return nil, errors.New("i/o timeout")
}

func (c *lateFailingSentinel) Connect(info *redis.ConnectionInfo) redis.Service {
	if info.Host != c.host {
		return c.Client.Connect(info)
	}
	if c.answering > 0 {
		c.answering--
		return c.Client.Connect(info)
	}
	return unreachableSentinel{c.Client.Connect(info)}
}

func TestEmptyMasterRecoveryNeverPromotesWhileASentinelCannotBeAsked(t *testing.T) {
	for _, standalone := range []bool{false, true} {
		f := newEmptyMasterFixture(t, standalone)
		// The Sentinel answers the two observations that lead to the refusal
		// and fails the one taken right before a promotion, and from then on.
		f.sentinelClient = &lateFailingSentinel{Client: f.sentinelClient, host: "10.0.1.12", answering: 2}

		require.Equal(t, emptyMasterRetryInterval, f.reconcile(t))
		for range 20 {
			f.reconcile(t)
		}
		f.requireUntouched(t)
	}
}

func TestEmptyMasterRecoveryLeavesTheReplicationToSentinelsThatCanAct(t *testing.T) {
	for name, change := range map[string]func(*emptyMasterFixture){
		"the Sentinels know a replica": func(f *emptyMasterFixture) {
			for _, report := range f.sentinel {
				report["num-slaves"] = "2"
			}
		},
		"one Sentinel knows a replica": func(f *emptyMasterFixture) { f.sentinel["10.0.1.11"]["num-slaves"] = "1" },
		"the Sentinels still watch the address of the lost master": func(f *emptyMasterFixture) {
			setSentinelIP(f.recoveryFixture, oldIP)
		},
		"a Sentinel sees the empty master as down": func(f *emptyMasterFixture) { f.sentinel["10.0.1.10"]["flags"] = "s_down,master" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newEmptyMasterFixture(t, true)
			change(f)

			require.Equal(t, emptyMasterRetryInterval, f.reconcile(t))
			f.requireUntouched(t)
		})
	}
}

func TestEmptyMasterRecoveryDoesNotAttachToAPromotedPodThatFailsTheRecheck(t *testing.T) {
	for name, change := range map[string]func(*emptyMasterFixture){
		"a peer holds writes the promoted pod never saw": func(f *emptyMasterFixture) { f.info[pod2IP] = replicaInfo(600) },
		"a peer follows another stream":                  func(f *emptyMasterFixture) { f.info[pod2IP]["master_replid"] = restartStream },
		"the promoted pod cannot be probed":              func(f *emptyMasterFixture) { delete(f.info, pod0IP) },
		"a second pod holding data became a master": func(f *emptyMasterFixture) {
			f.info[pod2IP] = promotedInfo(f.info[pod2IP])
			f.RedisReplicationTopology = topologyOf([]string{pod1, pod0, pod2}, nil, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEmptyMasterFixture(t, true)
			f.interruptedPromotion()
			change(f)

			f.reconcile(t)
			f.requireUntouched(t)
		})
	}
}

func TestEmptyMasterRecoveryNeedsEveryPodAccountedFor(t *testing.T) {
	for name, change := range map[string]func(*emptyMasterFixture){
		"the pods holding data follow different streams": func(f *emptyMasterFixture) {
			f.info[pod2IP]["master_replid"] = promoteStream
		},
		"a replication state cannot be read":   func(f *emptyMasterFixture) { delete(f.info, pod2IP) },
		"a replication state is incomplete":    func(f *emptyMasterFixture) { delete(f.info[pod2IP], "master_repl_offset") },
		"the key count of a replica is unread": func(f *emptyMasterFixture) { f.Checker = keyCountsOf(map[string]int64{pod0: 100, pod1: 0}) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newEmptyMasterFixture(t, true)
			change(f)

			f.reconcile(t)
			f.requireUntouched(t)
		})
	}
}

func TestEmptyMasterRecoveryDoesNotSurveyAnIncompleteTopology(t *testing.T) {
	f := newEmptyMasterFixture(t, true)
	topology := k8sutils.RedisReplicationTopology{Masters: []string{pod1}, Slaves: []string{pod0}, Unobserved: []string{pod2}}

	_, err := f.surveyReplication(context.Background(), f.inst, topology)
	require.Error(t, err)
}

func TestNeedsDetachedDataRecovery(t *testing.T) {
	twoMasters := k8sutils.RedisReplicationTopology{Masters: []string{pod0, pod1}, Slaves: []string{pod2}}
	oneMaster := k8sutils.RedisReplicationTopology{Masters: []string{pod1}, Slaves: []string{pod0, pod2}}
	for _, tc := range []struct {
		name     string
		topology k8sutils.RedisReplicationTopology
		master   string
		err      error
		want     bool
	}{
		{"the repair refused an empty master", oneMaster, pod1, &emptyMasterError{master: pod1}, true},
		{"the repair failed otherwise", twoMasters, "", errors.New("dial timeout"), false},
		{"several masters and none chosen", twoMasters, "", nil, true},
		{"several masters and one chosen", twoMasters, pod0, nil, false},
		{"one master and none chosen", oneMaster, "", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, needsDetachedDataRecovery(tc.topology, tc.master, tc.err))
		})
	}
}

func observeForTest(t *testing.T, f *emptyMasterFixture) *redishealer.SentinelObservation {
	t.Helper()
	obs, err := f.observeSentinels(context.Background(), f.inst, false)
	require.NoError(t, err)
	return obs
}

func TestSentinelsCannotAct(t *testing.T) {
	emptyMaster := newRunningPodForTest("default", pod1, masterIP, nil, true)
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *emptyMasterFixture)
		want   bool
	}{
		{"every Sentinel watches the lone empty master", func(*testing.T, *emptyMasterFixture) {}, true},
		{"no Sentinel monitors the group", func(_ *testing.T, f *emptyMasterFixture) { f.uninitializeSentinels() }, true},
		{"a quorum watches the empty master, the rest monitors nothing", func(_ *testing.T, f *emptyMasterFixture) { f.sentinel["10.0.1.10"] = nil }, true},
		{"a Sentinel does not answer", func(_ *testing.T, f *emptyMasterFixture) {
			f.sentinelClient.(*fakeSentinelInfoClient).errByHost = map[string]error{"10.0.1.11": errors.New("timeout")}
		}, false},
		{"a Sentinel pod is not ready", func(t *testing.T, f *emptyMasterFixture) {
			t.Helper()
			markPodUnready(t, f.recoveryFixture, f.inst.SentinelStatefulSet()+"-2")
		}, false},
		{"a failover is in progress", func(_ *testing.T, f *emptyMasterFixture) {
			f.sentinel["10.0.1.10"]["flags"] = "master,failover_in_progress"
		}, false},
		{"a single Sentinel monitors the group", func(_ *testing.T, f *emptyMasterFixture) {
			f.sentinel["10.0.1.10"], f.sentinel["10.0.1.11"] = nil, nil
		}, false},
		{"the Sentinels disagree on the master", func(_ *testing.T, f *emptyMasterFixture) { f.sentinel["10.0.1.12"]["ip"] = oldIP }, false},
		{"a Sentinel knows a replica", func(_ *testing.T, f *emptyMasterFixture) { f.sentinel["10.0.1.12"]["num-slaves"] = "1" }, false},
		{"the Sentinels watch another address", func(_ *testing.T, f *emptyMasterFixture) { setSentinelIP(f.recoveryFixture, pod0IP) }, false},
		{"a Sentinel sees the master as down", func(_ *testing.T, f *emptyMasterFixture) { f.sentinel["10.0.1.12"]["flags"] = "s_down,master" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEmptyMasterFixture(t, false)
			tc.change(t, f)
			require.Equal(t, tc.want, sentinelsCannotAct(observeForTest(t, f), "default", []*corev1.Pod{emptyMaster}))
		})
	}

	require.True(t, sentinelsCannotAct(nil, "default", []*corev1.Pod{emptyMaster}), "no linked Sentinel")
	require.False(t, sentinelsCannotAct(&redishealer.SentinelObservation{FailoverInProgress: true}, "default", []*corev1.Pod{emptyMaster}))
}

func TestSentinelsCannotActNeedsThemToAgreeOnOneEmptyMaster(t *testing.T) {
	emptyMasters := []*corev1.Pod{
		newRunningPodForTest("default", pod1, masterIP, nil, true),
		newRunningPodForTest("default", pod0, pod0IP, nil, true),
	}
	f := newEmptyMasterFixture(t, false)
	require.True(t, sentinelsCannotAct(observeForTest(t, f), "default", emptyMasters))

	f.sentinel["10.0.1.12"]["ip"] = pod0IP
	require.False(t, sentinelsCannotAct(observeForTest(t, f), "default", emptyMasters))
}

func TestRecoveryStepNeedsAnEmptyMaster(t *testing.T) {
	stream := redis.ReplicationState{Role: "slave", ReplID: lostStream, Offset: 500}
	fresh := redis.ReplicationState{Role: "master", ReplID: "fresh", ReplID2: "0000000000000000000000000000000000000000", SecondOffset: -1}
	holder := func(name string, state redis.ReplicationState) surveyedPod {
		return surveyedPod{pod: newRunningPodForTest("default", name, "", nil, true), keys: 100, state: state}
	}
	promoted := redis.ReplicationState{Role: "master", ReplID: "promoted", Offset: 500, ReplID2: lostStream, SecondOffset: 501}
	emptyMaster := surveyedPod{pod: newRunningPodForTest("default", pod1, "", nil, true), state: fresh}
	emptyReplica := surveyedPod{pod: newRunningPodForTest("default", pod1, "", nil, true), state: redis.ReplicationState{Role: "slave", ReplID: "other"}}

	promote, master, err := replicationSurvey{emptyMaster, holder(pod0, stream), holder(pod2, stream)}.recoveryStep()
	require.NoError(t, err)
	require.Nil(t, master)
	require.Equal(t, pod0, promote.Name)

	_, _, err = replicationSurvey{emptyReplica, holder(pod0, stream), holder(pod2, stream)}.recoveryStep()
	require.ErrorContains(t, err, "no empty master")

	withDataMaster := replicationSurvey{emptyMaster, holder(pod0, promoted), holder(pod2, stream)}
	empty := withDataMaster.emptyMasters()
	require.Len(t, empty, 1)
	require.Equal(t, pod1, empty[0].Name)
}
