package k8sutils

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/go-redis/redismock/v9"
	redis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_clusterHasEmptyMasters_WhenConnectedMasterHasNoSlots_ReturnsTrue(t *testing.T) {
	nodes := []clusterNodesResponse{
		// master with slots assigned
		{
			"id-master-with-slots",
			"10.0.0.10:6379@16379",
			"myself,master",
			"-",
			"0",
			"0",
			"1",
			"connected",
			"0-5460",
		},
		// empty master (no slots)
		{
			"id-empty-master",
			"10.0.0.11:6379@16379",
			"master",
			"-",
			"0",
			"0",
			"2",
			"connected",
			// NOTE: no slot tokens => len(fields) == 8
		},
		// a replica (should be ignored)
		{
			"id-replica",
			"10.0.0.12:6379@16379",
			"slave",
			"id-master-with-slots",
			"0",
			"0",
			"3",
			"connected",
		},
	}

	// Act:
	got := clusterHasEmptyMasters(nodes)

	// Assert:
	if !got {
		t.Fatalf("expected true, got false")
	}
}

func Test_clusterHasEmptyMasters_skipMalformedNode(t *testing.T) {
	nodes := []clusterNodesResponse{
		// master with slot token
		{
			"id-empty-master",
			"10.0.0.11:6379@16379",
			"master",
			"-",
			"0",
			"0",
			"2",
			// NOTE: missing linkState => len(fields) < 8
		},
	}

	// Act:
	got := clusterHasEmptyMasters(nodes)

	// Assert:
	if got {
		t.Fatalf("expected false, got true")
	}
}

func Test_clusterHasEmptyMasters_skipFlags_ReturnsFalse(t *testing.T) {
	tests := []struct {
		name      string
		flags     string
		linkState string
	}{
		{
			name:      "with non master flag",
			flags:     "bla",
			linkState: "connected",
		},
		{
			name:      "with master,fail flag",
			flags:     "master,fail",
			linkState: "connected",
		},
		{
			name:      "with master,handshake flag",
			flags:     "master,handshake",
			linkState: "connected",
		},
		{
			name:      "with master,noaddr flag",
			flags:     "master,noaddr",
			linkState: "connected",
		},
		{
			name:      "with non connected linkState",
			flags:     "master",
			linkState: "disconnected",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nodes := []clusterNodesResponse{
				// master with slot token
				{
					"id-empty-master",
					"10.0.0.11:6379@16379",
					tt.flags,
					"-",
					"0",
					"0",
					"2",
					tt.linkState,
				},
			}

			// Act:
			got := clusterHasEmptyMasters(nodes)

			// Assert:
			if got {
				t.Fatalf("expected false, got true")
			}
		})
	}
}

func Test_clusterHasEmptyMasters_ReturnsTrue(t *testing.T) {
	tests := []struct {
		name              string
		secondMasterSlots string
	}{
		{
			name:              "with empty string",
			secondMasterSlots: "",
		},
		{
			name:              "with non slot value",
			secondMasterSlots: "abc",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nodes := []clusterNodesResponse{
				// master with slots assigned
				{
					"id-master-with-slots",
					"10.0.0.10:6379@16379",
					"myself,master",
					"-",
					"0",
					"0",
					"1",
					"connected",
					"0-5460",
				},
				// second master with slot token
				{
					"id-empty-master",
					"10.0.0.11:6379@16379",
					"master",
					"-",
					"0",
					"0",
					"2",
					"connected",
					tt.secondMasterSlots,
				},
				// a replica (should be ignored)
				{
					"id-replica",
					"10.0.0.12:6379@16379",
					"slave",
					"id-master-with-slots",
					"0",
					"0",
					"3",
					"connected",
				},
			}

			// Act:
			got := clusterHasEmptyMasters(nodes)

			// Assert:
			if !got {
				t.Fatalf("expected true, got false")
			}
		})
	}
}

func Test_clusterHasEmptyMasters_ReturnsFalse(t *testing.T) {
	for _, tt := range []struct {
		name, secondMasterSlots string
	}{
		{"with slot (without brackets)", "5461"},
		{"with slot (with brackets)", "[5461]"},
		{"with migration markers", "[5461->-nodeid]"},
		{"with import markers", "[5461-<-nodeid]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			nodes := []clusterNodesResponse{
				{"id-master-with-slots", "10.0.0.10:6379@16379", "myself,master", "-", "0", "0", "1", "connected", "0-5460"},
				{"id-empty-master", "10.0.0.11:6379@16379", "master", "-", "0", "0", "2", "connected", tt.secondMasterSlots},
				{"id-replica", "10.0.0.12:6379@16379", "slave", "id-master-with-slots", "0", "0", "3", "connected"},
			}
			if clusterHasEmptyMasters(nodes) {
				t.Fatalf("expected false, got true")
			}
		})
	}
}

func Test_clusterStableNoOpenSlots_ReturnsTrue(t *testing.T) {
	info := "cluster_state:ok\ncluster_slot_migration_active_tasks:0\n"
	nodes := []clusterNodesResponse{
		{
			"id-1",
			"10.0.0.10:6379@16379",
			"myself,master",
			"-",
			"0",
			"0",
			"1",
			"connected",
			"0-5460",
		},
		{
			"id-2",
			"10.0.0.11:6379@16379",
			"master",
			"-",
			"0",
			"0",
			"2",
			"connected",
			"5461-10922",
		},
		{
			"id-3",
			"10.0.0.12:6379@16379",
			"slave",
			"id-1",
			"0",
			"0",
			"3",
			"connected",
		},
	}

	if got := clusterStableNoOpenSlots(info, nodes); !got {
		t.Fatalf("expected true, got false")
	}
}

// For redis 6 compatibility
func Test_clusterStableNoOpenSlots_missingMigrationActiveTask_ReturnsTrue(t *testing.T) {
	info := "cluster_state:ok\n"
	nodes := []clusterNodesResponse{
		{
			"id-1",
			"10.0.0.10:6379@16379",
			"myself,master",
			"-",
			"0",
			"0",
			"1",
			"connected",
			"0-5460",
		},
		{
			"id-2",
			"10.0.0.11:6379@16379",
			"master",
			"-",
			"0",
			"0",
			"2",
			"connected",
			"5461-10922",
		},
		{
			"id-3",
			"10.0.0.12:6379@16379",
			"slave",
			"id-1",
			"0",
			"0",
			"3",
			"connected",
		},
	}

	if got := clusterStableNoOpenSlots(info, nodes); !got {
		t.Fatalf("expected true, got false")
	}
}

func Test_clusterStableNoOpenSlots_malformedNode_ReturnsFalse(t *testing.T) {
	info := "cluster_state:ok\ncluster_slot_migration_active_tasks:0\n"
	nodes := []clusterNodesResponse{
		{
			"id-1",
			"10.0.0.10:6379@16379",
			"myself,master",
			"-",
			"0",
			"0",
			"1",
		},
	}

	if got := clusterStableNoOpenSlots(info, nodes); got {
		t.Fatalf("expected false, got true")
	}
}

func Test_clusterStableNoOpenSlots_ReturnsFalse(t *testing.T) {
	for _, tt := range []struct {
		name, clusterState, activeTasks, nodeFields, linkState, slots string
	}{
		{"cluster state no ok", "bad", "0", "master", "connected", "5461"},
		{"active migration tasks", "ok", "2", "master", "connected", "5461"},
		{"handshake flag", "ok", "0", "master,handshake", "connected", "5461"},
		{"fail flag", "ok", "0", "master,fail", "connected", "5461"},
		{"noaddr flag", "ok", "0", "master,noaddr", "connected", "5461"},
		{"linkState not connected", "ok", "0", "master", "disconnected", "5461"},
		{"migrating slots", "ok", "0", "master", "connected", "[5491->-6000]"},
		{"importing slots", "ok", "0", "master", "connected", "[5491-<-6000]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			info := "cluster_state:" + tt.clusterState + "\ncluster_slot_migration_active_tasks:" + tt.activeTasks + "\n"
			nodes := []clusterNodesResponse{
				{"id-1", "10.0.0.10:6379@16379", "master", "-", "0", "0", "1", "connected", "0-5460"},
				{"id-2", "10.0.0.11:6379@16379", tt.nodeFields, "-", "0", "0", "2", tt.linkState, tt.slots},
			}
			if clusterStableNoOpenSlots(info, nodes) {
				t.Fatalf("expected false, got true")
			}
		})
	}
}

func Test_verifyLeaderPodInfo(t *testing.T) {
	tests := []struct {
		name         string
		section      string
		response     string
		err          error
		expectedBool bool
	}{
		{
			name:         "is master",
			section:      "replication",
			response:     "role:master\r\n",
			expectedBool: true,
		},
		{
			name:         "is replica",
			section:      "replication",
			response:     "role:slave\r\n",
			expectedBool: false,
		},
		{
			name:         "redis info error",
			section:      "replication",
			err:          redis.ErrClosed,
			expectedBool: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			client, mock := redismock.NewClientMock()

			if tt.err != nil {
				mock.ExpectInfo(tt.section).SetErr(tt.err)
			} else {
				mock.ExpectInfo(tt.section).SetVal(tt.response)
			}

			result := verifyLeaderPodInfo(ctx, client, "test-pod")

			assert.Equal(t, tt.expectedBool, result, "Test case: "+tt.name)

			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unmet expectations: %s", err)
			}
		})
	}
}

func slotRangeForNodes(start, end int, ids ...string) redis.ClusterSlot {
	nodes := make([]redis.ClusterNode, len(ids))
	for i, id := range ids {
		nodes[i] = redis.ClusterNode{ID: id}
	}
	return redis.ClusterSlot{Start: start, End: end, Nodes: nodes}
}

func Test_getRedisClusterSlots(t *testing.T) {
	for _, tt := range []struct {
		name, nodeID, want string
		slots              []redis.ClusterSlot
		err                error
	}{
		{"successful slot count", "node123", "10000", []redis.ClusterSlot{slotRangeForNodes(0, 4999, "node123"), slotRangeForNodes(5000, 9999, "node123")}, nil},
		{"error fetching cluster slots", "node123", "", nil, redis.ErrClosed},
		{"no slots for node", "node999", "0", []redis.ClusterSlot{slotRangeForNodes(0, 4999, "node123")}, nil},
		{"slots for multiple nodes", "node123", "4000", []redis.ClusterSlot{slotRangeForNodes(0, 1999, "node123"), slotRangeForNodes(2000, 3999, "node456"), slotRangeForNodes(4000, 5999, "node123", "node789")}, nil},
		{"single slot range", "node123", "1", []redis.ClusterSlot{slotRangeForNodes(100, 100, "node123")}, nil},
		{"mixed slot ranges", "node123", "1500", []redis.ClusterSlot{slotRangeForNodes(0, 499, "node123"), slotRangeForNodes(500, 999, "node123", "node999"), slotRangeForNodes(1000, 1499, "node999"), slotRangeForNodes(1500, 1999, "node123")}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, mock := redismock.NewClientMock()
			if tt.err != nil {
				mock.ExpectClusterSlots().SetErr(tt.err)
			} else {
				mock.ExpectClusterSlots().SetVal(tt.slots)
			}
			assert.Equal(t, tt.want, getRedisClusterSlots(context.TODO(), client, tt.nodeID), "Test case: "+tt.name)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func Test_getAttachedFollowerNodeIDs(t *testing.T) {
	for _, tt := range []struct {
		name, masterNodeID string
		slaves, want       []string
		err                error
	}{
		{"successful retrieval of slave nodes", "master123", []string{"slave1", "slave2"}, []string{"slave1", "slave2"}, nil},
		{"error fetching slave nodes", "master123", nil, nil, redis.ErrClosed},
		{"no attached slave nodes", "master456", []string{}, []string{}, nil},
		{"nil response for slave nodes", "masterNode123", nil, nil, nil},
		{"large number of attached slave nodes", "master123", generateLargeListOfSlaves(1000), generateLargeListOfSlaves(1000), nil},
		{"invalid master node ID", "invalidMasterID", nil, nil, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, mock := redismock.NewClientMock()
			if tt.err != nil {
				mock.ExpectClusterSlaves(tt.masterNodeID).SetErr(tt.err)
			} else {
				mock.ExpectClusterSlaves(tt.masterNodeID).SetVal(tt.slaves)
			}
			assert.ElementsMatch(t, tt.want, getAttachedFollowerNodeIDs(context.Background(), client, tt.masterNodeID), "Test case: "+tt.name)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestScaleCommandPropagatesRedisCLIError(t *testing.T) {
	const msg = "[ERR] Node cache-leader-3 is not empty"
	require.ErrorContains(t, clusterCLIResult("checking slots\n"+msg, nil), msg)
	exit := errors.New("exit status 1")
	err := clusterCLIResult(msg, exit)
	require.ErrorIs(t, err, exit)
	require.ErrorContains(t, err, msg)
}

func generateLargeListOfSlaves(n int) []string {
	var slaves []string
	for i := 0; i < n; i++ {
		slaves = append(slaves, fmt.Sprintf("slaveNode%d", i))
	}
	return slaves
}
