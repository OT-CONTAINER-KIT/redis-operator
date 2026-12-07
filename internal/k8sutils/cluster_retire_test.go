package k8sutils

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
)

func retirementFixture(t *testing.T, leaders, followers, keepLeaders, keepFollowers int32) (*clusterRetirement, []*restartNode) {
	t.Helper()
	c := newRestartCluster(t, leaders, followers)
	pods := c.repair.pods
	pods.cr.Spec.RedisLeader.Replicas = ptr.To(keepLeaders)
	pods.cr.Spec.RedisFollower.Replicas = ptr.To(keepFollowers)
	r := newClusterRetirement(pods.client, pods.cr, leaders, followers)
	r.dial = pods.dial
	t.Cleanup(r.close)
	return r, c.nodes
}

func memberViews(nodes []*restartNode) {
	for _, peer := range nodes {
		var lines []string
		for _, n := range nodes {
			row := n.entry(n.ip, "connected")
			if n == peer {
				row = n.self()
			}
			if n.role == "master" {
				row += " 0-16383"
			}
			lines = append(lines, row)
		}
		peer.view(lines...)
	}
}

func isolatedView(n *restartNode) string {
	return "fresh " + n.ip + ":6379@16379 myself,master - 0 0 0 connected"
}

func expectRetired(n *restartNode) {
	n.view(isolatedView(n))
	n.mock.ExpectInfo("keyspace").SetVal("# Keyspace\r\n")
}

func TestRetireFollowerForgetsOnEveryPeerBeforeReset(t *testing.T) {
	r, n := retirementFixture(t, 1, 2, 1, 1)
	memberViews(n)
	for _, p := range n[:2] {
		p.mock.ExpectClusterInfo().SetVal("cluster_state:ok")
		p.mock.ExpectClusterForget(n[2].id).SetVal("OK")
	}
	retiring := n[2]
	retiring.view(retiring.self())
	retiring.mock.ExpectClusterResetHard().SetVal("OK")
	expectRetired(retiring)
	retiring.mock.ExpectFlushAll().SetVal("OK")
	expectRetired(retiring)
	memberViews(n[:2])
	retiring.view(isolatedView(retiring))
	for _, p := range n[:2] {
		p.mock.ExpectClusterInfo().SetVal("cluster_state:ok")
	}
	again, err := r.retireFollowers(t.Context(), 1)
	require.NoError(t, err)
	require.False(t, again)
}

func TestRetireFollowerStopsOnLastPeerForgetFailure(t *testing.T) {
	r, n := retirementFixture(t, 1, 2, 1, 1)
	memberViews(n)
	for _, p := range n[:2] {
		p.mock.ExpectClusterInfo().SetVal("cluster_state:ok")
	}
	n[0].mock.ExpectClusterForget(n[2].id).SetVal("OK")
	stop := errors.New("NOPERM CLUSTER FORGET")
	n[1].mock.ExpectClusterForget(n[2].id).SetErr(stop)
	_, err := r.retireFollowers(t.Context(), 1)
	require.ErrorIs(t, err, stop)
}

func TestRetireReplacedFollowerForgetsOldIdentityOnly(t *testing.T) {
	r, n := retirementFixture(t, 1, 1, 1, 0)
	leader, retiring := n[0], n[1]
	leader.view(leader.self()+" 0-16383", strings.Replace(retiring.namedPeer(), " slave ", " slave,fail ", 1))
	retiring.view(isolatedView(retiring))
	leader.mock.ExpectClusterInfo().SetVal("cluster_state:ok")
	expectRetired(retiring)
	leader.mock.ExpectClusterForget(retiring.id).SetVal("OK")
	expectRetired(retiring)
	retiring.mock.ExpectFlushAll().SetVal("OK")
	leader.view(leader.self() + " 0-16383")
	retiring.view(isolatedView(retiring))
	leader.mock.ExpectClusterInfo().SetVal("cluster_state:ok")
	again, err := r.retireFollowers(t.Context(), 0)
	require.NoError(t, err)
	require.False(t, again)
}

func TestPendingFollowerRollback(t *testing.T) {
	for _, tt := range []struct {
		name         string
		slots, entry bool
		wantErr      bool
	}{
		{"unformed", false, false, false},
		{"never joined", true, false, false},
		{"still joined", true, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, n := retirementFixture(t, 1, 1, 1, 0)
			r.pods[n[1].name] = nil
			row := n[0].self()
			if tt.slots {
				row += " 0-16383"
			}
			n[0].view(pendingView(row, n[1], tt.entry))
			if tt.slots {
				n[0].mock.ExpectClusterInfo().SetVal("cluster_state:ok")
			}
			_, err := r.retireFollowers(t.Context(), 0)
			if tt.wantErr {
				require.ErrorContains(t, err, "still a cluster member")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func pendingView(row string, follower *restartNode, joined bool) string {
	if joined {
		return row + "\n" + follower.namedPeer()
	}
	return row
}

func TestRetiringPromotedFollowerWaitsForRetainedReplica(t *testing.T) {
	r, n := retirementFixture(t, 1, 1, 1, 0)
	n[0].role, n[0].upstream = "slave", n[1].id
	n[1].role, n[1].upstream = "master", "-"
	memberViews(n)
	n[0].mock.ExpectClusterFailover().SetVal("OK")
	again, err := r.retireFollowers(t.Context(), 0)
	require.NoError(t, err)
	require.True(t, again)
}

func TestRetiringShardReplicaWaitsForFailover(t *testing.T) {
	r, n := retirementFixture(t, 2, 1, 1, 1)
	n[1].role, n[1].upstream = "slave", n[2].id
	n[2].role, n[2].upstream = "master", "-"
	memberViews(n)
	n[1].mock.ExpectClusterFailover().SetVal("OK")
	again, err := r.retireLeaders(t.Context(), 1)
	require.NoError(t, err)
	require.True(t, again)
}

func TestIsolatedLeaderDoesNotForgetItsNewIDOnRetry(t *testing.T) {
	r, n := retirementFixture(t, 2, 0, 1, 0)
	memberViews(n[:1])
	n[1].view(isolatedView(n[1]))
	n[0].mock.ExpectClusterInfo().SetVal("cluster_state:ok")
	expectRetired(n[1])
	expectRetired(n[1])
	n[1].mock.ExpectFlushAll().SetVal("OK")
	memberViews(n[:1])
	n[1].view(isolatedView(n[1]))
	n[0].mock.ExpectClusterInfo().SetVal("cluster_state:ok")
	again, err := r.retireLeaders(t.Context(), 1)
	require.NoError(t, err)
	require.False(t, again)
}

func TestRetainedFollowerMustHaveCoverageBeforeDetach(t *testing.T) {
	r, n := retirementFixture(t, 1, 2, 1, 1)
	n[0].view(n[0].self()+" 0-16383", n[2].entry(n[2].ip, "connected"))
	n[1].view(isolatedView(n[1]))
	n[2].view(n[2].self(), n[0].entry(n[0].ip, "connected")+" 0-16383")
	n[0].mock.ExpectClusterInfo().SetVal("cluster_state:ok")
	n[1].mock.ExpectClusterInfo().SetVal("cluster_state:fail")
	_, err := r.retireFollowers(t.Context(), 1)
	require.ErrorContains(t, err, "cluster_state")
}

func TestMembershipMatchesNodeIDBeforeAddress(t *testing.T) {
	r, n := retirementFixture(t, 1, 1, 1, 1)
	n[1].expectID()
	rows := [][]string{{n[1].id, "192.0.2.99:32001@32002"}}
	present, err := r.isPodInClusterNodes(t.Context(), rows, n[1].name)
	require.NoError(t, err)
	require.True(t, present)
}
