package redisreplication

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	rsvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redissentinel/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/k8sutils"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/service/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Right after a Sentinel failover, the promoted pod is a master with no replica
// yet, while the old master can still report role:master with replicas
// attached (for example when it was paused with CLIENT PAUSE before a
// SENTINEL FAILOVER). The operator must follow Sentinel instead of the old
// master, otherwise it undoes the failover with SLAVEOF.
func failoverInProgressReconciler(gotMaster *string) *Reconciler {
	return &Reconciler{
		Client:                   emptyCtrlClient(),
		StatefulSet:              &fakeStatefulSetService{},
		K8sClient:                fake.NewSimpleClientset(newRunningPodForTest("default", pod0, "10.0.0.10", nil, true), newRunningPodForTest("default", pod2, "10.0.0.12", nil, true)),
		RedisReplicationTopology: topologyOf([]string{"example-replication-0", "example-replication-2"}, []string{"example-replication-1"}, nil),
		// The old master example-replication-2 still has example-replication-1 attached.
		RedisReplicationRealMaster: func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string {
			return "example-replication-2"
		},
		Checker: keyCountsOf(map[string]int64{"example-replication-0": 100, "example-replication-1": 100, "example-replication-2": 100}),
		CreateRedisReplicationLink: func(_ context.Context, _ kubernetes.Interface, _ *rrvb2.RedisReplication, _ []string, realMaster string) error {
			*gotMaster = realMaster
			return nil
		},
		ConfigureSentinel: func(context.Context, *rrvb2.RedisReplication, string) error {
			return nil
		},
	}
}

func TestReconcileRedisFollowsTheMasterElectedByAStandaloneSentinel(t *testing.T) {
	var gotMaster string
	r := failoverInProgressReconciler(&gotMaster)

	result, err := r.reconcileRedis(context.Background(), newReplicationInstanceForTest(), testObservation(pod0))

	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
	assert.Equal(t, "example-replication-0", gotMaster)
}

func TestReconcileRedisFollowsTheMasterElectedByAnEmbeddedSentinel(t *testing.T) {
	var gotMaster string
	r := failoverInProgressReconciler(&gotMaster)

	result, err := r.reconcileRedis(context.Background(), newSentinelReplicationInstanceForTest(), testObservation(pod0))

	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
	assert.Equal(t, "example-replication-0", gotMaster)
}

func TestReconcileRedisKeepsTheMasterWithReplicasWhenSentinelsAreUninitialized(t *testing.T) {
	var gotMaster string
	r := failoverInProgressReconciler(&gotMaster)

	_, err := r.reconcileRedis(context.Background(), newReplicationInstanceForTest(), testObservation(""))

	require.NoError(t, err)
	assert.Equal(t, "example-replication-2", gotMaster)
}

func newStandaloneSentinelForTest(name, replication string) *rsvb2.RedisSentinel {
	return &rsvb2.RedisSentinel{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: rsvb2.RedisSentinelSpec{
			Size: ptr.To(int32(3)),
			RedisSentinelConfig: &rsvb2.RedisSentinelConfig{
				RedisSentinelConfig: commonapi.RedisSentinelConfig{
					RedisReplicationName: replication,
					MasterGroupName:      "default-master",
				},
			},
		},
	}
}

func replicationSTS(instance *rrvb2.RedisReplication) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: instance.RedisStatefulSet(), Namespace: instance.Namespace},
		Spec:       appsv1.StatefulSetSpec{Replicas: instance.Spec.Size, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": instance.Name}}},
	}
}

func standaloneSentinelObjects(rs *rsvb2.RedisSentinel) []runtime.Object {
	selector := map[string]string{"app": rs.GetStatefulSetName(), "role": "sentinel"}
	objects := []runtime.Object{
		replicationSTS(newReplicationInstanceForTest()),
		newRunningPodForTest("default", "example-replication-0", "10.0.0.10", map[string]string{"app": "example-replication"}, true),
		newRunningPodForTest("default", "example-replication-2", "10.0.0.12", map[string]string{"app": "example-replication"}, true),
		&appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: rs.GetStatefulSetName(), Namespace: "default"},
			Spec:       appsv1.StatefulSetSpec{Selector: &metav1.LabelSelector{MatchLabels: selector}},
		},
	}
	for i, ip := range []string{"10.0.1.10", "10.0.1.11", "10.0.1.12"} {
		objects = append(objects, newRunningPodForTest("default", fmt.Sprintf("%s-%d", rs.GetStatefulSetName(), i), ip, selector, true))
	}
	return objects
}

func ctrlClientWith(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, rrvb2.AddToScheme(scheme))
	require.NoError(t, rsvb2.AddToScheme(scheme))
	return clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func standaloneSentinelInfo(masterName, address string) map[string]string {
	return map[string]string{"name": masterName, "ip": address, "port": "6379", "flags": "master", "config-epoch": "1"}
}

func TestQuerySentinelMonitoredMasterAsksTheLinkedStandaloneSentinel(t *testing.T) {
	rs := newStandaloneSentinelForTest("redis-sentinel", "example-replication")
	redisClient := &fakeSentinelInfoClient{infoByHost: map[string]map[string]string{
		"10.0.1.10": standaloneSentinelInfo("default-master", "10.0.0.10:6379"),
		"10.0.1.11": standaloneSentinelInfo("default-master", replicationPodHostname(newReplicationInstanceForTest(), pod0)),
		"10.0.1.12": standaloneSentinelInfo("default-master", "10.0.0.12:6379"),
	}}
	r := &Reconciler{
		Client:    ctrlClientWith(t, rs),
		K8sClient: fake.NewSimpleClientset(standaloneSentinelObjects(rs)...),
	}

	got, err := r.querySentinelMonitoredMaster(context.Background(), redisClient, newReplicationInstanceForTest(), []string{"example-replication-0", "example-replication-2"})

	require.NoError(t, err)
	assert.Equal(t, "example-replication-0", got)
	assert.ElementsMatch(t, []string{"10.0.1.10", "10.0.1.11", "10.0.1.12"}, redisClient.connectedHosts)
}

func TestQuerySentinelMonitoredMasterUsesTheMasterGroupOfTheStandaloneSentinel(t *testing.T) {
	rs := newStandaloneSentinelForTest("redis-sentinel", "example-replication")
	redisClient := &fakeSentinelInfoClient{infoByHost: map[string]map[string]string{
		"10.0.1.10": standaloneSentinelInfo(rrvb2.DefaultSentinelMasterName, "10.0.0.10:6379"),
		"10.0.1.11": standaloneSentinelInfo(rrvb2.DefaultSentinelMasterName, "10.0.0.10:6379"),
		"10.0.1.12": standaloneSentinelInfo(rrvb2.DefaultSentinelMasterName, "10.0.0.10:6379"),
	}}
	r := &Reconciler{
		Client:    ctrlClientWith(t, rs),
		K8sClient: fake.NewSimpleClientset(standaloneSentinelObjects(rs)...),
	}

	got, err := r.querySentinelMonitoredMaster(context.Background(), redisClient, newReplicationInstanceForTest(), []string{"example-replication-0", "example-replication-2"})

	require.NoError(t, err)
	assert.Empty(t, got, "votes for another master group must not count")
}

func TestQuerySentinelMonitoredMasterIgnoresSentinelsOfAnotherReplication(t *testing.T) {
	rs := newStandaloneSentinelForTest("other-sentinel", "other-replication")
	redisClient := &fakeSentinelInfoClient{}
	r := &Reconciler{
		Client:    ctrlClientWith(t, rs),
		K8sClient: fake.NewSimpleClientset(standaloneSentinelObjects(rs)...),
	}

	got, err := r.querySentinelMonitoredMaster(context.Background(), redisClient, newReplicationInstanceForTest(), []string{"example-replication-0", "example-replication-2"})

	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Empty(t, redisClient.connectedHosts, "no sentinel is linked, none must be asked")
}

// emptyCtrlClient is the API client of a namespace without RedisSentinel:
// several observed masters make the controller look for a linked Sentinel.
func emptyCtrlClient() client.Client {
	scheme := runtime.NewScheme()
	_ = rrvb2.AddToScheme(scheme)
	_ = rsvb2.AddToScheme(scheme)
	return clientfake.NewClientBuilder().WithScheme(scheme).Build()
}

// Between SLAVEOF NO ONE and +switch-master the Sentinels still name the old
// master while the promoted pod already reports role:master: any SLAVEOF or
// SENTINEL command sent by the operator then undoes or aborts the failover.
func TestReconcileRedisLeavesTheReplicationAloneDuringASentinelFailover(t *testing.T) {
	var gotMaster string
	sentinelConfigured := false
	r := failoverInProgressReconciler(&gotMaster)
	r.ConfigureSentinel = func(context.Context, *rrvb2.RedisReplication, string) error {
		sentinelConfigured = true
		return nil
	}
	obs := testObservation(pod2)
	obs.FailoverInProgress = true
	result, err := r.reconcileRedis(context.Background(), newSentinelReplicationInstanceForTest(), obs)

	require.NoError(t, err)
	assert.Equal(t, 5*time.Second, result.RequeueAfter)
	assert.Empty(t, gotMaster, "no replication link must be created during a failover")
	assert.False(t, sentinelConfigured, "sentinel must not be reconfigured during a failover")
}

func TestQuerySentinelFailoverInProgressAsksTheLinkedStandaloneSentinel(t *testing.T) {
	rs := newStandaloneSentinelForTest("redis-sentinel", "example-replication")
	fields := standaloneSentinelInfo("default-master", "10.0.0.10")
	fields["flags"] = "master,failover_in_progress"
	redisClient := &fakeSentinelInfoClient{infoByHost: map[string]map[string]string{"10.0.1.11": fields}}
	r := &Reconciler{
		Client:    ctrlClientWith(t, rs),
		K8sClient: fake.NewSimpleClientset(standaloneSentinelObjects(rs)...),
	}

	r.sentinelClient = redisClient
	obs, err := r.observeSentinels(context.Background(), newReplicationInstanceForTest(), false)

	require.NoError(t, err)
	assert.True(t, obs.FailoverInProgress)
}

func TestQuerySentinelFailoverInProgressIsFalseWithoutLinkedSentinel(t *testing.T) {
	redisClient := &fakeSentinelInfoClient{}
	r := &Reconciler{Client: emptyCtrlClient(), K8sClient: fake.NewSimpleClientset()}

	r.sentinelClient = redisClient
	obs, err := r.observeSentinels(context.Background(), newReplicationInstanceForTest(), false)

	require.NoError(t, err)
	assert.Nil(t, obs)
	assert.Empty(t, redisClient.connectedHosts)
}

func embeddedSentinelSTS(inst *rrvb2.RedisReplication) *appsv1.StatefulSet {
	sts := newSentinelStatefulSet(inst, inst.SentinelHLService())
	return &sts
}

func (r *Reconciler) querySentinelMonitoredMaster(ctx context.Context, client redis.Client, inst *rrvb2.RedisReplication, candidates []string) (string, error) {
	r.sentinelClient = client
	obs, err := r.observeSentinels(ctx, inst, false)
	if err != nil || obs == nil || obs.ElectedHost == "" {
		return "", err
	}
	return r.electedCandidate(ctx, inst, candidates, obs.ElectedHost)
}

func TestStandaloneSentinelScaleDownRequiresLiveMajority(t *testing.T) {
	rs := newStandaloneSentinelForTest("sentinel", "example-replication")
	rs.Spec.Size = ptr.To(int32(1))
	client := &fakeSentinelInfoClient{infoByHost: map[string]map[string]string{
		"10.0.1.10": standaloneSentinelInfo("default-master", "10.0.0.10"),
		"10.0.1.11": standaloneSentinelInfo("default-master", "10.0.0.12"),
		"10.0.1.12": standaloneSentinelInfo("default-master", "10.0.0.12"),
	}}
	r := &Reconciler{Client: ctrlClientWith(t, rs), K8sClient: fake.NewSimpleClientset(standaloneSentinelObjects(rs)...)}
	got, err := r.querySentinelMonitoredMaster(context.Background(), client, newReplicationInstanceForTest(), []string{pod0, pod2})
	require.NoError(t, err)
	assert.Equal(t, pod2, got)
}

func TestLinkedStandaloneSentinelSkipsTerminatingAndRejectsAmbiguity(t *testing.T) {
	inst := newReplicationInstanceForTest()
	active := newStandaloneSentinelForTest("second", inst.Name)
	other := newStandaloneSentinelForTest("first", inst.Name)
	other.Finalizers = []string{"cleanup"}
	now := metav1.Now()
	other.DeletionTimestamp = &now
	r := &Reconciler{Client: ctrlClientWith(t, other, active)}
	rs, err := r.linkedStandaloneSentinel(context.Background(), inst)
	require.NoError(t, err)
	require.Equal(t, active.Name, rs.Name)
	other.DeletionTimestamp = nil
	r.Client = ctrlClientWith(t, other, active)
	_, err = r.reconcileReplication(context.Background(), inst)
	require.ErrorContains(t, err, "multiple active RedisSentinels")
}

func TestReplicationFailsClosedOnStandaloneSentinelCredentials(t *testing.T) {
	for _, name := range []string{"missing TLS secret", "invalid TLS secret", "missing password"} {
		t.Run(name, func(t *testing.T) {
			inst := newReplicationInstanceForTest()
			rs := newStandaloneSentinelForTest("sentinel", inst.Name)
			objects := standaloneSentinelObjects(rs)
			rs.Spec.TLS = &commonapi.TLSConfig{Secret: corev1.SecretVolumeSource{SecretName: "tls"}}
			if name == "invalid TLS secret" {
				objects = append(objects, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "tls", Namespace: inst.Namespace}})
			}
			if name == "missing password" {
				rs.Spec.KubernetesConfig.ExistingPasswordSecret = &commonapi.ExistingPasswordSecret{Name: ptr.To("auth"), Key: ptr.To("pass")}
			}
			var target string
			r := failoverInProgressReconciler(&target)
			client := &fakeSentinelInfoClient{}
			r.sentinelClient = client
			r.Client = ctrlClientWith(t, rs)
			r.K8sClient = fake.NewSimpleClientset(objects...)
			_, err := r.reconcileReplication(context.Background(), inst)
			require.Error(t, err)
			assert.Empty(t, client.connections)
			assert.Empty(t, target)
		})
	}
}

func TestReconcileDefersDemotionUntilNewestEpochConverges(t *testing.T) {
	f := newRecoveryFixture(t)
	f.RedisReplicationTopology = topologyOf([]string{pod0, pod1}, []string{pod2}, nil)
	f.RedisReplicationRealMaster = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string { return pod0 }
	for _, fields := range f.sentinel {
		fields["ip"] = "10.0.0.10"
	}
	leader := f.sentinel["10.0.1.12"]
	leader["ip"], leader["config-epoch"] = masterIP, "2"
	require.Equal(t, 5*time.Second, f.reconcile(t))
	require.Empty(t, f.writes)
	require.Empty(t, f.configured)
	f.sentinel["10.0.1.11"]["config-epoch"] = "2"
	f.sentinel["10.0.1.11"]["ip"] = masterIP
	require.Equal(t, 5*time.Second, f.reconcile(t))
	require.Empty(t, f.writes)
	require.Empty(t, f.configured)

	f.sentinel["10.0.1.10"]["ip"], f.sentinel["10.0.1.10"]["config-epoch"] = masterIP, "2"
	f.sentinelClient.(*fakeSentinelInfoClient).replicasByHost = map[string][]string{"10.0.1.12": {"10.0.0.10:6379"}}
	require.Equal(t, 5*time.Second, f.reconcile(t))
	require.Empty(t, f.writes)
	require.Equal(t, pod1, f.Healer.(*fakeHealer).master)
	require.Equal(t, []string{pod1}, f.configured)

	f.RedisReplicationTopology = topologyOf([]string{pod1}, []string{pod0, pod2}, nil)
	f.RedisReplicationRealMaster = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string { return pod1 }
	f.sentinelClient.(*fakeSentinelInfoClient).replicaErrByHost = map[string]error{"10.0.1.12": errors.New("unexpected steady-state lookup")}
	require.Equal(t, 30*time.Second, f.reconcile(t))
	require.Empty(t, f.writes)
}

func TestReconcileLinksOnlyTheUntrackedMaster(t *testing.T) {
	f := newRecoveryFixture(t)
	f.RedisReplicationTopology = topologyOf([]string{pod0, pod1, pod2}, nil, nil)
	f.sentinelClient.(*fakeSentinelInfoClient).replicasByHost = map[string][]string{
		"10.0.1.12": {replicationPodHostname(f.inst, pod0) + ":6379", "10.0.0.12:6380"},
	}
	require.Equal(t, 5*time.Second, f.reconcile(t))
	require.Len(t, f.writes, 1)
	require.ElementsMatch(t, []string{pod1, pod2}, f.writes[0])
	require.Equal(t, []string{pod1}, f.configured)
	require.Equal(t, pod1, f.Healer.(*fakeHealer).master)
	var updated rrvb2.RedisReplication
	require.NoError(t, f.Get(t.Context(), client.ObjectKeyFromObject(f.inst), &updated))
	require.Equal(t, pod1, updated.Status.MasterNode)
}

func TestReconcileKeepsDataGuardForMixedMasterRepair(t *testing.T) {
	f := newRecoveryFixture(t)
	f.RedisReplicationTopology = topologyOf([]string{pod0, pod1, pod2}, nil, nil)
	f.sentinelClient.(*fakeSentinelInfoClient).replicasByHost = map[string][]string{"10.0.1.12": {"10.0.0.10:6379"}}
	f.Checker = keyCountsOf(map[string]int64{pod0: 100, pod1: 0, pod2: 0})
	require.Equal(t, 5*time.Second, f.reconcile(t))
	require.Empty(t, f.writes)
	require.Equal(t, []string{pod1}, f.configured)
	require.Equal(t, pod1, f.Healer.(*fakeHealer).master)
}

func TestReconcileAbortsRepairWhenSentinelRecheckFails(t *testing.T) {
	for _, failure := range []string{"disagreement", "unreachable voter", "lost group", "replica lookup"} {
		t.Run(failure, func(t *testing.T) {
			f := newRecoveryFixture(t)
			sentinels := f.sentinelClient.(*fakeSentinelInfoClient)
			lookupErr := errors.New("NOPERM SENTINEL REPLICAS")
			f.RedisReplicationTopology = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication) (k8sutils.RedisReplicationTopology, error) {
				switch failure {
				case "disagreement":
					f.sentinel["10.0.1.12"]["ip"] = "10.0.0.10"
				case "unreachable voter":
					sentinels.errByHost = map[string]error{"10.0.1.12": errors.New("NOAUTH")}
				case "lost group":
					clear(f.sentinel)
				case "replica lookup":
					sentinels.replicaErrByHost = map[string]error{"10.0.1.12": lookupErr}
				}
				return k8sutils.RedisReplicationTopology{Masters: []string{pod0, pod1, pod2}}, nil
			}
			result, err := f.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.inst)})
			if failure == "replica lookup" {
				require.ErrorIs(t, err, lookupErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, 5*time.Second, result.RequeueAfter)
			}
			require.Empty(t, f.writes)
			require.Empty(t, f.configured)
		})
	}
}

func TestReconcileDefersDemotionWhenFailoverLeaderIsMissing(t *testing.T) {
	for _, reason := range []string{"unreachable", "not ready", "malformed epoch"} {
		t.Run(reason, func(t *testing.T) {
			f := newRecoveryFixture(t)
			f.RedisReplicationTopology = topologyOf([]string{pod0, pod1}, []string{pod2}, nil)
			f.RedisReplicationRealMaster = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string { return pod0 }
			for _, fields := range f.sentinel {
				fields["ip"] = "10.0.0.10"
			}
			switch reason {
			case "unreachable":
				f.sentinelClient.(*fakeSentinelInfoClient).errByHost = map[string]error{"10.0.1.12": errors.New("dial timeout")}
			case "malformed epoch":
				f.sentinel["10.0.1.12"]["config-epoch"] = "unknown"
			case "not ready":
				pods := f.K8sClient.CoreV1().Pods(f.inst.Namespace)
				pod, err := pods.Get(context.Background(), f.inst.SentinelStatefulSet()+"-2", metav1.GetOptions{})
				require.NoError(t, err)
				pod.Status.Conditions[0].Status = corev1.ConditionFalse
				_, err = pods.UpdateStatus(context.Background(), pod, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			require.Equal(t, 5*time.Second, f.reconcile(t))
			require.Empty(t, f.writes)
			require.Empty(t, f.configured)
		})
	}
}

type bootstrapSentinel struct{ fakeSentinelRedisService }

func (*bootstrapSentinel) SentinelMaster(context.Context, string) (map[string]string, error) {
	return map[string]string{"ip": "0.0.0.0", "flags": "s_down,master,disconnected", "config-epoch": "0"}, nil
}

type bootstrapSentinels map[string]*bootstrapSentinel

func (s bootstrapSentinels) Connect(conn *redis.ConnectionInfo) redis.Service {
	return s[conn.Host]
}

func TestReconcileReplicationBootstrapsWithPlaceholderMonitors(t *testing.T) {
	ctx := context.Background()
	f := newRecoveryFixture(t)
	masters := []string{pod0, pod1, pod2}
	f.RedisReplicationTopology = topologyOf(masters, nil, nil)
	var linkedMaster string
	f.CreateRedisReplicationLink = func(_ context.Context, _ kubernetes.Interface, _ *rrvb2.RedisReplication, pods []string, master string) error {
		require.ElementsMatch(t, masters, pods)
		linkedMaster = master
		return nil
	}
	sentinels := bootstrapSentinels{"10.0.1.10": {}, "10.0.1.11": {}, "10.0.1.12": {}}
	f.sentinelClient = sentinels
	f.ConfigureSentinel = nil
	require.NoError(t, f.Get(ctx, client.ObjectKeyFromObject(f.inst), f.inst))
	result, err := f.reconcileReplication(ctx, f.inst)
	require.NoError(t, err)
	require.Zero(t, result)
	require.Equal(t, pod0, linkedMaster)
	for host, sentinel := range sentinels {
		require.NotNil(t, sentinel.monitoredMaster, host)
		assert.Equal(t, "10.0.0.10", sentinel.monitoredMaster.Host, host)
	}
}

func TestStandaloneSentinelBootstrapBeforeMonitoring(t *testing.T) {
	for _, started := range []bool{false, true} {
		t.Run(fmt.Sprintf("podsStarted=%t", started), func(t *testing.T) {
			inst := newReplicationInstanceForTest()
			rs := newStandaloneSentinelForTest("sentinel", inst.Name)
			objects := standaloneSentinelObjects(rs)
			if !started {
				objects = objects[:4]
			}
			var target string
			r := failoverInProgressReconciler(&target)
			r.Client = ctrlClientWith(t, rs)
			r.sentinelClient = &fakeSentinelInfoClient{}
			r.K8sClient = fake.NewSimpleClientset(objects...)
			r.RedisReplicationTopology = topologyOf([]string{pod0, pod2}, nil, nil)
			r.RedisReplicationRealMaster = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string { return "" }
			inst.Status.MasterNode = ""
			obs, err := r.observeSentinels(context.Background(), inst, false)
			require.NoError(t, err)
			result, err := r.reconcileRedis(context.Background(), inst, obs)
			require.NoError(t, err)
			require.Zero(t, result.RequeueAfter)
			require.Equal(t, pod0, target)
		})
	}
}

func TestReconcileReplicationUpdatesHealthyMasterDuringSentinelRestart(t *testing.T) {
	for _, failure := range []string{"not ready", "timeout"} {
		t.Run(failure, func(t *testing.T) {
			f := newRecoveryFixture(t)
			ctx := context.Background()
			f.RedisReplicationTopology = topologyOf([]string{pod0}, []string{pod1, pod2}, nil)
			f.RedisReplicationRealMaster = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string { return pod0 }
			f.ConfigureSentinel = nil
			for _, fields := range f.sentinel {
				fields["ip"] = "10.0.0.10"
			}
			redisClient := f.sentinelClient.(*fakeSentinelInfoClient)
			if failure == "not ready" {
				pods := f.K8sClient.CoreV1().Pods(f.inst.Namespace)
				pod, err := pods.Get(ctx, f.inst.SentinelStatefulSet()+"-2", metav1.GetOptions{})
				require.NoError(t, err)
				pod.Status.Conditions[0].Status = corev1.ConditionFalse
				_, err = pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{})
				require.NoError(t, err)
			} else {
				redisClient.errByHost = map[string]error{"10.0.1.12": context.DeadlineExceeded}
			}
			f.useReadyRedisStatefulSet(t)
			require.NoError(t, f.Get(ctx, client.ObjectKeyFromObject(f.inst), f.inst))
			result, err := f.reconcileReplication(ctx, f.inst)
			require.NoError(t, err)
			require.Zero(t, result)
			var updated rrvb2.RedisReplication
			require.NoError(t, f.Get(ctx, client.ObjectKeyFromObject(f.inst), &updated))
			assert.Equal(t, pod0, updated.Status.MasterNode)
			assert.Equal(t, pod0, f.Healer.(*fakeHealer).master)
			assert.Empty(t, f.writes)
			expectedHosts := []string{"10.0.1.10", "10.0.1.11", "10.0.1.10", "10.0.1.11"}
			if failure == "timeout" {
				expectedHosts = append(expectedHosts, "10.0.1.12")
			}
			assert.ElementsMatch(t, expectedHosts, redisClient.connectedHosts)
		})
	}
}

func (f *recoveryFixture) useReadyRedisStatefulSet(t *testing.T) {
	t.Helper()
	stsClient := f.K8sClient.AppsV1().StatefulSets(f.inst.Namespace)
	sts, err := stsClient.Get(context.Background(), f.inst.RedisStatefulSet(), metav1.GetOptions{})
	require.NoError(t, err)
	sts.Status = appsv1.StatefulSetStatus{ReadyReplicas: 3, UpdatedReplicas: 3}
	_, err = stsClient.UpdateStatus(context.Background(), sts, metav1.UpdateOptions{})
	require.NoError(t, err)
	f.StatefulSet = k8sutils.NewStatefulSetService(f.K8sClient)
}

func TestReconcileRedisReconfiguresStaleSentinelToSoleMaster(t *testing.T) {
	f := newRecoveryFixture(t)
	f.RedisReplicationRealMaster = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string { return pod1 }
	result, err := f.reconcileRedis(context.Background(), f.inst, testObservation(pod0))
	require.NoError(t, err)
	assert.Zero(t, result)
	assert.Equal(t, []string{pod1}, f.configured)
	assert.Empty(t, f.writes)
}

func TestReconcileReplicationWaitsWhenRecordedMasterHasNoReadableElection(t *testing.T) {
	inst := newReplicationInstanceForTest()
	inst.Spec.Size = ptr.To(int32(2))
	inst.Status.MasterNode = pod0
	rs := newStandaloneSentinelForTest("sentinel", inst.Name)
	var target string
	r := failoverInProgressReconciler(&target)
	r.Client = ctrlClientWith(t, rs)
	r.K8sClient = fake.NewSimpleClientset(standaloneSentinelObjects(rs)...)
	r.sentinelClient = &fakeSentinelInfoClient{errByHost: map[string]error{
		"10.0.1.10": context.DeadlineExceeded, "10.0.1.11": context.DeadlineExceeded, "10.0.1.12": context.DeadlineExceeded,
	}}
	r.RedisReplicationTopology = topologyOf([]string{pod0, pod2}, nil, nil)
	r.RedisReplicationRealMaster = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string { return "" }
	result, err := r.reconcileReplication(context.Background(), inst)
	require.NoError(t, err)
	require.Equal(t, 5*time.Second, result.RequeueAfter)
	require.Empty(t, target)
}

func TestReconcilePartiallyInitializedSentinels(t *testing.T) {
	for _, tc := range []struct {
		name              string
		masters, replicas []string
		host              string
		initializes       bool
	}{
		{"sole matching master", []string{pod1}, []string{pod0, pod2}, masterIP, true},
		{"two masters", []string{pod0, pod1}, []string{pod2}, masterIP, false},
		{"another monitored host", []string{pod1}, []string{pod0, pod2}, oldIP, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			f.sentinel["10.0.1.10"]["ip"] = tc.host
			f.sentinel["10.0.1.11"], f.sentinel["10.0.1.12"] = nil, nil
			f.RedisReplicationTopology = topologyOf(tc.masters, tc.replicas, nil)
			if tc.initializes {
				require.Equal(t, 30*time.Second, f.reconcile(t))
				require.Equal(t, []string{pod1}, f.configured)
				require.Equal(t, pod1, f.Healer.(*fakeHealer).master)
			} else {
				require.Equal(t, 5*time.Second, f.reconcile(t))
				require.Empty(t, f.configured)
			}
			require.Empty(t, f.writes)
		})
	}
}

func TestReconcileReplicationRechecksElectionAfterRedisRoles(t *testing.T) {
	ctx := context.Background()
	f := newRecoveryFixture(t)
	for _, fields := range f.sentinel {
		fields["ip"] = "10.0.0.10"
	}
	f.RedisReplicationTopology = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication) (k8sutils.RedisReplicationTopology, error) {
		for _, fields := range f.sentinel {
			fields["ip"], fields["config-epoch"] = masterIP, "2"
		}
		return k8sutils.RedisReplicationTopology{Masters: []string{pod0, pod1}, Slaves: []string{pod2}}, nil
	}
	require.NoError(t, f.Get(ctx, client.ObjectKeyFromObject(f.inst), f.inst))
	result, err := f.reconcileReplication(ctx, f.inst)
	require.NoError(t, err)
	require.Zero(t, result)
	require.Len(t, f.writes, 1)
	require.Equal(t, []string{pod1}, f.configured)
	require.Equal(t, pod1, f.Healer.(*fakeHealer).master)
}

func TestReconcileReplicationUpdatesStatusWhenSentinelSettingsFail(t *testing.T) {
	ctx := context.Background()
	f := newRecoveryFixture(t)
	require.NoError(t, f.Get(ctx, client.ObjectKeyFromObject(f.inst), f.inst))
	require.NoError(t, f.UpdateRedisReplicationMaster(ctx, f.inst, pod0, false))
	require.NoError(t, f.Get(ctx, client.ObjectKeyFromObject(f.inst), f.inst))
	configErr := errors.New("SENTINEL SET failed")
	f.RedisReplicationRealMaster = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string { return pod1 }
	f.ConfigureSentinel = func(_ context.Context, _ *rrvb2.RedisReplication, target string) error {
		require.Equal(t, pod1, target)
		return configErr
	}
	_, err := f.reconcileReplication(ctx, f.inst)
	require.ErrorIs(t, err, configErr)
	var updated rrvb2.RedisReplication
	require.NoError(t, f.Get(ctx, client.ObjectKeyFromObject(f.inst), &updated))
	require.Equal(t, pod1, updated.Status.MasterNode)
	require.Equal(t, pod1, f.Healer.(*fakeHealer).master)
}

func TestDisconnectedReplicasWaitIfSentinelSwitchesDuringRoleSweep(t *testing.T) {
	inst := newReplicationInstanceForTest()
	rs := newStandaloneSentinelForTest("sentinel", inst.Name)
	var target string
	r := failoverInProgressReconciler(&target)
	r.Client = ctrlClientWith(t, rs)
	r.K8sClient = fake.NewSimpleClientset(standaloneSentinelObjects(rs)...)
	reports := map[string]map[string]string{}
	for _, ip := range []string{"10.0.1.10", "10.0.1.11", "10.0.1.12"} {
		reports[ip] = standaloneSentinelInfo("default-master", "10.0.0.10")
	}
	r.sentinelClient = &fakeSentinelInfoClient{infoByHost: reports}
	r.RedisReplicationRealMaster = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication, []string) string { return "" }
	r.RedisReplicationTopology = func(context.Context, kubernetes.Interface, *rrvb2.RedisReplication) (k8sutils.RedisReplicationTopology, error) {
		for _, fields := range reports {
			fields["ip"], fields["config-epoch"] = "10.0.0.12", "2"
		}
		return k8sutils.RedisReplicationTopology{Masters: []string{pod0}, Slaves: []string{pod2}}, nil
	}
	result, err := r.reconcileReplication(context.Background(), inst)
	require.NoError(t, err)
	require.Equal(t, 5*time.Second, result.RequeueAfter)
	require.Empty(t, target)
}
