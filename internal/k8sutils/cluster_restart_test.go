package k8sutils

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/go-redis/redismock/v9"
	redis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

type restartNode struct {
	name, ip, oldIP, id, role, upstream string
	db                                  *redis.Client
	mock                                redismock.ClientMock
}

type restartCluster struct {
	nodes  []*restartNode
	repair disconnectedNodeRepair
}

func newRestartCluster(t *testing.T, leaders, followers int32) *restartCluster {
	t.Helper()
	cr := redisCommandTestCluster("cache", leaders, nil)
	cr.Spec.RedisFollower.Replicas = ptr.To(followers)
	var objects []runtime.Object
	var nodes []*restartNode
	clients := make(map[string]*redis.Client)
	for _, role := range []string{"leader", "follower"} {
		for ordinal, name := range clusterPodNames(cr, role) {
			i := len(nodes) + 1
			n := &restartNode{name: name, ip: fmt.Sprintf("10.1.0.%d", i), oldIP: fmt.Sprintf("10.0.0.%d", i), id: fmt.Sprintf("id-%d", i), role: "master", upstream: "-"}
			if role == "follower" {
				n.role, n.upstream = "slave", nodes[ordinal%int(leaders)].id
			}
			n.db, n.mock = redismock.NewClientMock()
			t.Cleanup(func() { require.NoError(t, n.mock.ExpectationsWereMet(), "%s", n.name) })
			clients[n.ip] = n.db
			objects = append(objects, newReadyRedisPod(name, n.ip))
			nodes = append(nodes, n)
		}
	}
	pods := newClusterNodePodNamer(fake.NewSimpleClientset(objects...), cr)
	pods.dial = func(_ context.Context, ip string) *redis.Client {
		require.Contains(t, clients, ip)
		return clients[ip]
	}
	return &restartCluster{nodes, disconnectedNodeRepair{pods: pods, replicated: make(map[string]bool)}}
}

func (n *restartNode) entry(ip, state string) string {
	return fmt.Sprintf("%s %s:6379@16379 %s %s 0 0 1 %s", n.id, ip, n.role, n.upstream, state)
}

func (n *restartNode) self() string {
	return strings.Replace(n.entry(n.ip, "connected"), " "+n.role+" ", " myself,"+n.role+" ", 1)
}

func (n *restartNode) namedPeer() string {
	return strings.Replace(n.entry(n.oldIP, "disconnected"), "@16379", "@16379,"+n.name, 1)
}

func (n *restartNode) view(lines ...string) {
	n.mock.ExpectClusterNodes().SetVal(strings.Join(lines, "\n"))
}

func (n *restartNode) expectID() {
	n.mock.ExpectDo("cluster", "myid").SetVal(n.id)
}

func (n *restartNode) meet(peer *restartNode) {
	n.mock.ExpectClusterMeet(peer.ip, "6379").SetVal("OK")
}

func (n *restartNode) expectReplicate() {
	n.expectID()
	n.mock.ExpectClusterReplicate(n.upstream).SetVal("OK")
}

func TestRepairBareIPFullRestart(t *testing.T) {
	c := newRestartCluster(t, 3, 3)
	for i, source := range c.nodes[:3] {
		view := []string{source.self()}
		for _, peer := range c.nodes {
			if peer != source {
				view = append(view, peer.entry(peer.oldIP, "disconnected"))
			}
		}
		require.Len(t, view, 6)
		source.view(view...)
		if i == 0 {
			for _, pod := range c.nodes {
				pod.expectID()
			}
		}
		for _, peer := range c.nodes {
			if peer == source {
				continue
			}
			peer.expectID()
			source.meet(peer)
			if i == 0 && peer.role == "slave" {
				peer.expectReplicate()
			}
		}
	}

	require.NoError(t, c.repair.run(t.Context()))
	require.Equal(t, 15, c.repair.accepted)
	require.Len(t, c.repair.pods.client.(*fake.Clientset).Actions(), 6)
}

func TestRepairFromFollowerWhenLeadersLackTopology(t *testing.T) {
	c := newRestartCluster(t, 2, 1)
	isolated, peer, follower := c.nodes[0], c.nodes[1], c.nodes[2]
	isolated.view(isolated.self())
	peer.mock.ExpectClusterNodes().SetErr(errors.New("leader unavailable"))
	follower.view(follower.self(), peer.namedPeer())
	peer.expectID()
	follower.meet(peer)
	require.NoError(t, c.repair.run(t.Context()))
	require.Equal(t, 1, c.repair.accepted)
}

func TestRepairSkipsFreshFollowerAndRechecksDiscoveredIdentity(t *testing.T) {
	for _, tt := range []struct {
		name, discovered, live string
		want                   string
	}{
		{"fresh follower", "new-id", "", "or has node ID old-id"},
		{"IP reassigned after discovery", "old-id", "new-id", "expected \"old-id\""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newRestartCluster(t, 1, 1)
			source, follower := c.nodes[0], c.nodes[1]
			source.view(source.self(), "old-id "+follower.oldIP+":6379@16379 slave "+source.id+" 0 0 1 disconnected")
			source.expectID()
			follower.mock.ExpectDo("cluster", "myid").SetVal(tt.discovered)
			if tt.live != "" {
				follower.mock.ExpectDo("cluster", "myid").SetVal(tt.live)
			}
			require.ErrorContains(t, c.repair.run(t.Context()), tt.want)
			require.Zero(t, c.repair.attempted)
			require.Empty(t, c.repair.replicated)
		})
	}
}

func TestRepairReportsRejectedMeets(t *testing.T) {
	c := newRestartCluster(t, 2, 0)
	for i, source := range c.nodes {
		peer := c.nodes[1-i]
		source.view(source.self(), peer.namedPeer())
		peer.expectID()
		source.mock.ExpectClusterMeet(peer.ip, "6379").SetErr(errors.New("NOPERM CLUSTER MEET"))
	}
	err := c.repair.run(t.Context())
	require.ErrorContains(t, err, "2 attempted")
	require.ErrorContains(t, err, "NOPERM")
	require.Zero(t, c.repair.accepted)
}

func TestProbeExistingClusterTopology(t *testing.T) {
	for _, tt := range []struct {
		name                      string
		leaderErr                 error
		leaderSlots               string
		followerRemembers         bool
		remembered, indeterminate bool
	}{
		{name: "fresh leaders", leaderSlots: "0"},
		{name: "unreadable leader", leaderSlots: "0", leaderErr: errors.New("NOPERM CLUSTER NODES"), indeterminate: true},
		{name: "incomplete info", indeterminate: true},
		{name: "isolated leader owns slots", leaderSlots: "1", remembered: true},
		{name: "only follower remembers", leaderSlots: "0", leaderErr: errors.New("unavailable"), followerRemembers: true, remembered: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newRestartCluster(t, 2, 1)
			first, second, follower := c.nodes[0], c.nodes[1], c.nodes[2]
			first.view(first.self())
			first.mock.ExpectClusterInfo().SetVal("cluster_slots_assigned:0\r\n")
			if tt.leaderErr != nil {
				second.mock.ExpectClusterNodes().SetErr(tt.leaderErr)
			} else {
				second.view(second.self())
			}
			second.mock.ExpectClusterInfo().SetVal("cluster_slots_assigned:" + tt.leaderSlots + "\r\n")
			switch {
			case tt.followerRemembers:
				follower.view(follower.self(), first.namedPeer())
			case tt.leaderSlots != "1":
				require.NoError(t, c.repair.pods.client.CoreV1().Pods("default").Delete(t.Context(), follower.name, metav1.DeleteOptions{}))
			}
			remembered, err := c.repair.pods.probeExistingTopology(t.Context())
			require.Equal(t, tt.remembered, remembered)
			require.Equal(t, tt.indeterminate, err != nil)
		})
	}
}

func TestRedisClusterStatusHealthWaitsForAllLeaders(t *testing.T) {
	c := newRestartCluster(t, 3, 0)
	check := func(name string) error {
		require.Equal(t, c.nodes[0].name, name)
		return nil
	}
	for _, state := range []string{"fail", "unreadable", "ok"} {
		for i, leader := range c.nodes {
			info := leader.mock.ExpectClusterInfo()
			switch {
			case i < 2:
				info.SetVal("cluster_state:ok\r\n")
			case state == "unreadable":
				info.SetErr(errors.New("timeout"))
			default:
				info.SetVal("cluster_state:" + state + "\r\n")
			}
		}
		require.Equal(t, state == "ok", c.repair.pods.statusHealth(t.Context(), check))
	}
	require.False(t, c.repair.pods.statusHealth(t.Context(), func(string) error { return errors.New("cluster check failed") }))
}

func TestCheckRedisClusterHealth(t *testing.T) {
	const healthyInfo = "cluster_state:ok\r\ncluster_slots_assigned:16384\r\ncluster_slots_ok:16384\r\ncluster_slots_fail:0\r\n"
	const unhealthyInfo = "cluster_state:fail\r\ncluster_slots_assigned:10923\r\ncluster_slots_ok:10923\r\ncluster_slots_fail:5461\r\n"

	t.Run("all leaders healthy", func(t *testing.T) {
		c := newRestartCluster(t, 3, 0)
		for _, leader := range c.nodes {
			leader.mock.ExpectClusterInfo().SetVal(healthyInfo)
		}
		healthy, err := c.repair.pods.clusterHealth(t.Context())
		require.NoError(t, err)
		require.True(t, healthy)
	})

	t.Run("confirmed unhealthy leader", func(t *testing.T) {
		c := newRestartCluster(t, 3, 0)
		c.nodes[0].mock.ExpectClusterInfo().SetVal(healthyInfo)
		c.nodes[1].mock.ExpectClusterInfo().SetVal(unhealthyInfo)
		healthy, err := c.repair.pods.clusterHealth(t.Context())
		require.NoError(t, err)
		require.False(t, healthy)
	})

	t.Run("confirmed degradation wins over observation error", func(t *testing.T) {
		c := newRestartCluster(t, 3, 0)
		c.nodes[0].mock.ExpectClusterInfo().SetErr(errors.New("timeout"))
		c.nodes[1].mock.ExpectClusterInfo().SetVal(unhealthyInfo)
		healthy, err := c.repair.pods.clusterHealth(t.Context())
		require.NoError(t, err)
		require.False(t, healthy)
	})

	t.Run("observation error without confirmed degradation", func(t *testing.T) {
		c := newRestartCluster(t, 3, 0)
		c.nodes[0].mock.ExpectClusterInfo().SetErr(errors.New("timeout"))
		c.nodes[1].mock.ExpectClusterInfo().SetVal(healthyInfo)
		c.nodes[2].mock.ExpectClusterInfo().SetVal(healthyInfo)
		healthy, err := c.repair.pods.clusterHealth(t.Context())
		require.ErrorContains(t, err, "cache-leader-0")
		require.False(t, healthy)
	})
}

func TestUnhealthyNodesIncludesOtherLeaders(t *testing.T) {
	c := newRestartCluster(t, 3, 1)
	first, second, third, follower := c.nodes[0], c.nodes[1], c.nodes[2], c.nodes[3]
	first.view(first.self(), follower.entry(follower.ip, "connected"))
	second.view(second.self(), follower.namedPeer())
	third.view(third.self(), follower.namedPeer())
	count, err := c.repair.pods.unhealthyNodes(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, count)
}

func TestNodeIDDiscoveryOnlyProbesClusterMembers(t *testing.T) {
	c := newRestartCluster(t, 1, 2)
	leader, unready, foreign := c.nodes[0], c.nodes[1], c.nodes[2]
	client := c.repair.pods.client.CoreV1().Pods("default")
	pod := newRunningNotReadyRedisPod(unready.name, unready.ip)
	_, err := client.Update(t.Context(), pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	pod = newReadyRedisPod(foreign.name, foreign.ip)
	pod.OwnerReferences = []metav1.OwnerReference{{Kind: "StatefulSet", Name: "another-cluster", Controller: ptr.To(true)}}
	_, err = client.Update(t.Context(), pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = client.Create(t.Context(), newReadyRedisPod("cache-follower-2", "10.1.0.42"), metav1.CreateOptions{})
	require.NoError(t, err)
	var addresses []string
	c.repair.pods.dial = func(_ context.Context, ip string) *redis.Client {
		addresses = append(addresses, ip)
		return leader.db
	}
	leader.expectID()
	name, verify, err := c.repair.pods.resolvePod(t.Context(), clusterNodesResponse{leader.id, leader.oldIP + ":6379"})
	require.NoError(t, err)
	require.True(t, verify)
	require.Equal(t, leader.name, name)
	require.Equal(t, []string{leader.ip}, addresses)
}
