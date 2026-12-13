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

func TestGetMasterFromReplicationWithholdsASoleMasterThatLostItsData(t *testing.T) {
	for _, tc := range []struct {
		name      string
		keyCounts map[string]int64
		keyErrs   map[string]error
		want      string
	}{
		{"every pod is empty", nil, nil, "example-replication-1"},
		{"the master holds data", map[string]int64{"10.0.0.11": 7}, nil, "example-replication-1"},
		{"the master and a replica hold data", map[string]int64{"10.0.0.11": 7, "10.0.0.12": 7}, nil, "example-replication-1"},
		{"only a replica holds data", map[string]int64{"10.0.0.12": 7}, nil, ""},
		{"a replica cannot be read", nil, map[string]error{"10.0.0.10": errors.New("dial timeout")}, ""},
		{"the master cannot be read", map[string]int64{"10.0.0.12": 7}, map[string]error{"10.0.0.11": errors.New("dial timeout")}, "example-replication-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr, objects := newReplicationFixture("10.0.0.10", "10.0.0.11", "10.0.0.12")
			client := &fakeRedisClient{
				isMasterByHost:    map[string]bool{"10.0.0.11": true},
				keyCountByHost:    tc.keyCounts,
				keyCountErrByHost: tc.keyErrs,
			}
			c := &checker{redis: client, k8s: k8sfake.NewSimpleClientset(objects...)}

			master, err := c.GetMasterFromReplication(context.Background(), rr)
			require.NoError(t, err)
			assert.Equal(t, tc.want, master.Name)
		})
	}
}

func TestGetMasterFromReplicationKeepsAnEmptyMasterWithAttachedReplicas(t *testing.T) {
	rr, objects := newReplicationFixture("10.0.0.10", "10.0.0.11", "10.0.0.12")
	client := &fakeRedisClient{
		isMasterByHost: map[string]bool{"10.0.0.11": true},
		replicasByHost: map[string]int{"10.0.0.11": 1},
		keyCountByHost: map[string]int64{"10.0.0.12": 7},
	}
	c := &checker{redis: client, k8s: k8sfake.NewSimpleClientset(objects...)}

	master, err := c.GetMasterFromReplication(context.Background(), rr)
	require.NoError(t, err)
	assert.Equal(t, "example-replication-1", master.Name)
}

func TestGetMasterFromReplicationFailsWhenKeyCountsCannotBeRead(t *testing.T) {
	rr, objects := newReplicationFixture("10.0.0.10", "10.0.0.11", "10.0.0.12")
	client := &fakeRedisClient{isMasterByHost: map[string]bool{"10.0.0.11": true}}
	c := &checker{redis: client, k8s: k8sfake.NewSimpleClientset(objects...)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := c.GetMasterFromReplication(ctx, rr)
	require.ErrorIs(t, err, context.Canceled)
}
