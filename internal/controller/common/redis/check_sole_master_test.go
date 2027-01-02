package redis

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

func TestGetMasterFromReplicationSoleMasterSuccessCases(t *testing.T) {
	rr, objects := newReplicationFixture("10.0.0.10", "10.0.0.11", "10.0.0.12")
	client := &fakeRedisClient{isMasterByHost: map[string]bool{"10.0.0.11": true}}
	c := &checker{redis: client, k8s: k8sfake.NewSimpleClientset(objects...)}

	master, err := c.GetMasterFromReplication(context.Background(), rr)
	require.NoError(t, err)
	assert.Equal(t, "example-replication-1", master.Name)

	objects[3].(*corev1.Pod).Status.Conditions[0].Status = corev1.ConditionFalse
	client.replicasByHost = map[string]int{"10.0.0.11": 1}
	c.k8s = k8sfake.NewSimpleClientset(objects...)

	master, err = c.GetMasterFromReplication(context.Background(), rr)
	require.NoError(t, err)
	assert.Equal(t, "example-replication-1", master.Name)
}

func TestGetMasterFromReplicationSoleMasterSafetyGuards(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T) (*fakeRedisClient, []runtime.Object)
	}{
		{
			name: "unready pod",
			setup: func(t *testing.T) (*fakeRedisClient, []runtime.Object) {
				t.Helper()
				_, objects := newReplicationFixture("10.0.0.10", "10.0.0.11", "10.0.0.12")
				objects[3].(*corev1.Pod).Status.Conditions[0].Status = corev1.ConditionFalse
				return &fakeRedisClient{isMasterByHost: map[string]bool{"10.0.0.11": true}}, objects
			},
		},
		{
			name: "missing pod",
			setup: func(t *testing.T) (*fakeRedisClient, []runtime.Object) {
				t.Helper()
				_, objects := newReplicationFixture("10.0.0.10", "10.0.0.11")
				objects[0].(*appsv1.StatefulSet).Spec.Replicas = ptr.To(int32(3))
				return &fakeRedisClient{isMasterByHost: map[string]bool{"10.0.0.11": true}}, objects
			},
		},
		{
			name: "peer probe error",
			setup: func(t *testing.T) (*fakeRedisClient, []runtime.Object) {
				t.Helper()
				_, objects := newReplicationFixture("10.0.0.10", "10.0.0.11", "10.0.0.12")
				return &fakeRedisClient{
					isMasterByHost: map[string]bool{"10.0.0.11": true},
					errByHost:      map[string]error{"10.0.0.12": errors.New("dial timeout")},
				}, objects
			},
		},
		{
			name: "multiple masters with zero slaves",
			setup: func(t *testing.T) (*fakeRedisClient, []runtime.Object) {
				t.Helper()
				_, objects := newReplicationFixture("10.0.0.10", "10.0.0.11", "10.0.0.12")
				return &fakeRedisClient{isMasterByHost: map[string]bool{"10.0.0.10": true, "10.0.0.11": true}}, objects
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr, _ := newReplicationFixture("10.0.0.10", "10.0.0.11", "10.0.0.12")
			client, objects := tc.setup(t)
			c := &checker{redis: client, k8s: k8sfake.NewSimpleClientset(objects...)}

			master, err := c.GetMasterFromReplication(context.Background(), rr)
			require.NoError(t, err)
			assert.Empty(t, master.Name)
		})
	}
}

func TestGetMasterFromReplicationReturnsASoleMasterThatLostItsData(t *testing.T) {
	rr, objects := newReplicationFixture("10.0.0.10", "10.0.0.11", "10.0.0.12")
	client := &fakeRedisClient{
		isMasterByHost: map[string]bool{"10.0.0.11": true},
		keyCountByHost: map[string]int64{"10.0.0.12": 7},
	}
	c := &checker{redis: client, k8s: k8sfake.NewSimpleClientset(objects...)}

	master, err := c.GetMasterFromReplication(context.Background(), rr)
	require.NoError(t, err)
	assert.Equal(t, "example-replication-1", master.Name)
}

// staleElectionFixture has every Sentinel monitor an address no pod holds,
// while example-replication-1 is the only pod that reports role:master.
func staleElectionFixture(knownReplicas string) (*checker, *fakeRedisClient, func(context.Context) (corev1.Pod, error)) {
	rs, _, sentinels := newSentinelFixture("10.0.1.10", "10.0.1.11", "10.0.1.12")
	rr, redisPods := newReplicationFixture("10.0.0.10", "10.0.0.11", "10.0.0.12")
	rr.Spec.Size = ptr.To(int32(3))
	report := sentinelMonitoringAddress("10.0.0.9")
	report["num-slaves"] = knownReplicas
	client := &fakeRedisClient{
		isMasterByHost:       map[string]bool{"10.0.0.11": true},
		sentinelMasterByHost: map[string]map[string]string{"10.0.1.10": report, "10.0.1.11": report, "10.0.1.12": report},
	}
	c := &checker{redis: client, k8s: k8sfake.NewSimpleClientset(append(sentinels, redisPods...)...)}
	return c, client, func(ctx context.Context) (corev1.Pod, error) {
		return c.GetSentinelElectedMaster(ctx, rs, rr)
	}
}

func TestSentinelsThatKnowAReplicaAreNotPointedAtAMasterThatLostItsData(t *testing.T) {
	for _, tc := range []struct {
		name      string
		keyCounts map[string]int64
		keyErrs   map[string]error
		want      string
		wantErr   error
	}{
		{"every pod is empty", nil, nil, "example-replication-1", nil},
		{"the master holds data", map[string]int64{"10.0.0.11": 7}, nil, "example-replication-1", nil},
		{"the master and a replica hold data", map[string]int64{"10.0.0.11": 7, "10.0.0.12": 7}, nil, "example-replication-1", nil},
		{"only a replica holds data", map[string]int64{"10.0.0.12": 7}, nil, "", ErrSentinelUnconverged},
		{"a replica cannot be read", nil, map[string]error{"10.0.0.10": errors.New("dial timeout")}, "", ErrSentinelUnconverged},
		{"the master cannot be read", map[string]int64{"10.0.0.12": 7}, map[string]error{"10.0.0.11": errors.New("dial timeout")}, "example-replication-1", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, client, electedMaster := staleElectionFixture("2")
			client.keyCountByHost = tc.keyCounts
			client.keyCountErrByHost = tc.keyErrs

			master, err := electedMaster(context.Background())
			require.ErrorIs(t, err, tc.wantErr)
			assert.Equal(t, tc.want, master.Name)
		})
	}
}

func TestSentinelsThatKnowNoReplicaLeaveTheMasterToTheFallback(t *testing.T) {
	for _, knownReplicas := range []string{"0", "", "unknown"} {
		_, client, electedMaster := staleElectionFixture(knownReplicas)
		client.keyCountByHost = map[string]int64{"10.0.0.12": 7}

		master, err := electedMaster(context.Background())
		require.NoError(t, err, knownReplicas)
		assert.Empty(t, master.Name, knownReplicas)
	}
}

func TestOneSentinelThatKnowsAReplicaKeepsTheMasterThatLostItsData(t *testing.T) {
	_, client, electedMaster := staleElectionFixture("0")
	knowsReplica := sentinelMonitoringAddress("10.0.0.9")
	knowsReplica["num-slaves"] = "1"
	client.sentinelMasterByHost["10.0.1.12"] = knowsReplica
	client.keyCountByHost = map[string]int64{"10.0.0.12": 7}

	_, err := electedMaster(context.Background())
	require.ErrorIs(t, err, ErrSentinelUnconverged)
}

func TestSentinelsThatKnowAReplicaKeepAMasterWithAttachedReplicas(t *testing.T) {
	_, client, electedMaster := staleElectionFixture("2")
	client.replicasByHost = map[string]int{"10.0.0.11": 1}
	client.keyCountByHost = map[string]int64{"10.0.0.12": 7}

	master, err := electedMaster(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "example-replication-1", master.Name)
}

func TestSentinelsThatKnowAReplicaWaitWhenTheReplicationCannotBeRead(t *testing.T) {
	for _, tc := range []struct {
		name          string
		failingLookup int
	}{
		{"the master lookup fails", 2},
		{"the key counts cannot be read", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, client, electedMaster := staleElectionFixture("2")
			client.keyCountByHost = map[string]int64{"10.0.0.12": 7}
			lookups := 0
			c.k8s.(*k8sfake.Clientset).PrependReactor("get", "statefulsets", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if action.(k8stesting.GetAction).GetName() != "example-replication" {
					return false, nil, nil
				}
				lookups++
				return lookups == tc.failingLookup, nil, errors.New("apiserver unavailable")
			})

			_, err := electedMaster(context.Background())
			require.ErrorIs(t, err, ErrElectedMasterUnverified)
			require.ErrorContains(t, err, "apiserver unavailable")
			require.Equal(t, tc.failingLookup, lookups)
		})
	}
}

func TestSentinelsKeepTheMasterTheyMonitorAfterItWasEmptied(t *testing.T) {
	_, client, electedMaster := staleElectionFixture("2")
	for _, report := range client.sentinelMasterByHost {
		report["ip"] = "10.0.0.11"
	}
	client.keyCountByHost = map[string]int64{"10.0.0.12": 7}

	master, err := electedMaster(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "example-replication-1", master.Name)
}

func TestSentinelsThatKnowAReplicaStillWaitForAnUnreachableSentinel(t *testing.T) {
	_, client, electedMaster := staleElectionFixture("2")
	client.errByHost = map[string]error{"10.0.1.12": errors.New("dial timeout")}

	master, err := electedMaster(context.Background())
	require.ErrorIs(t, err, ErrSentinelUnconverged)
	assert.Empty(t, master.Name)
}
