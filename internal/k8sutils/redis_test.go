package k8sutils

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	common "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rcvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/rediscluster/v1beta2"
	mock_utils "github.com/OT-CONTAINER-KIT/redis-operator/mocks/utils"
	"github.com/go-redis/redismock/v9"
	redis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	k8sClientFake "k8s.io/client-go/kubernetes/fake"
	k8sTesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

func TestCheckRedisNodePresence(t *testing.T) {
	output := "205dd1780dda981f9320c9d47d069b3c0ceaa358 172.17.0.24:6379@16379 slave b65312dcf5537b8826c344783f078096fdb7f27c 0 1654197347000 1 connected\nfaa21623054227826e93dd71314cce3706491dac 172.17.0.28:6379@16379 slave d54557b21bc5a5aa947ce58b7dbadc5d39bdd551 0 1654197347000 2 connected\nb65312dcf5537b8826c344783f078096fdb7f27c 172.17.0.25:6379@16379 master - 0 1654197346000 1 connected 0-5460\nd54557b21bc5a5aa947ce58b7dbadc5d39bdd551 172.17.0.29:6379@16379 myself,master - 0 1654197347000 2 connected 5461-10922\nc9fa05269c4e662295bf34eb93f1315f962493ba 172.17.0.3:6379@16379 master - 0 1654197348006 3 connected 10923-16383"
	csvOutput := csv.NewReader(strings.NewReader(output))
	csvOutput.Comma = ' '
	csvOutput.FieldsPerRecord = -1
	rawNodes, _ := csvOutput.ReadAll()

	nodes := make([]clusterNodesResponse, 0, len(rawNodes))
	for _, node := range rawNodes {
		nodes = append(nodes, node)
	}

	tests := []struct {
		nodes []clusterNodesResponse
		ip    string
		want  bool
	}{
		{nodes, "172.17.0.24", true},
		{nodes, "172.17.0.111", false},
		{nodes, "172.17.0.2", false},
	}

	for _, tt := range tests {
		testname := fmt.Sprintf("%s,%s", tt.nodes, tt.ip)
		t.Run(testname, func(t *testing.T) {
			ans := checkRedisNodePresence(context.TODO(), tt.nodes, tt.ip)
			if ans != tt.want {
				t.Errorf("got %t, want %t", ans, tt.want)
			}
		})
	}
}

func TestRepairDisconnectedNodes(t *testing.T) {
	ctx := context.Background()
	redisClient, mock := redismock.NewClientMock()
	mock.ExpectClusterNodes().SetVal(`
07c37dfeb235213a872192d90877d0cd55635b91 127.0.0.1:30004@31004,redis-cluster-follower-0 slave e7d1eecce10fd6bb5eb35b9f99a514335d9ba9ca 0 1426238317239 4 connected
67ed2db8d677e59ec4a4cefb06858cf2a1a89fa1 127.0.0.1:30002@31002,redis-cluster-leader-0 master - 0 1426238316232 2 disconnected 5461-10922
824fe116063bc5fcf9f4ffd895bc17aee7731ac3 127.0.0.1:30006@31006,redis-cluster-follower-1 slave 292f8b365bb7edb5e285caf0b7e6ddc7265d2f4f 0 1426238317741 6 disconnected
e7d1eecce10fd6bb5eb35b9f99a514335d9ba9ca 127.0.0.1:30001@31001,redis-cluster-leader-1 myself,master - 0 0 1 connected 0-5460
`)

	namespace := "default"
	leaderPodIP := "10.0.0.1"
	followerPodIP := "10.0.0.2"
	k8sClient := k8sClientFake.NewSimpleClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "redis-cluster-leader-0",
				Namespace: namespace,
			},
			Status: corev1.PodStatus{
				PodIP: leaderPodIP,
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "redis-cluster-follower-1",
				Namespace: namespace,
			},
			Status: corev1.PodStatus{
				PodIP: followerPodIP,
			},
		},
	)
	mock.ExpectClusterMeet(leaderPodIP, "6379").SetVal("OK")
	mock.ExpectClusterMeet(followerPodIP, "6379").SetVal("OK")

	followerClient, followerMock := redismock.NewClientMock()
	followerMock.ExpectClusterReplicate("292f8b365bb7edb5e285caf0b7e6ddc7265d2f4f").SetVal("OK")

	port := 6379
	err := repairDisconnectedNodes(ctx, k8sClient, &rcvb2.RedisCluster{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
		},
		Spec: rcvb2.RedisClusterSpec{
			Port: &port,
		},
	}, redisClient, func(podName string) *redis.Client {
		assert.Equal(t, "redis-cluster-follower-1", podName)
		return followerClient
	})
	assert.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet(), "expected CLUSTER MEET for both failed nodes")
	assert.NoError(t, followerMock.ExpectationsWereMet(), "expected CLUSTER REPLICATE on the failed follower")
}

func TestRepairDisconnectedNodesSkipsNodeWithEmptyIP(t *testing.T) {
	ctx := context.Background()
	redisClient, mock := redismock.NewClientMock()
	mock.ExpectClusterNodes().SetVal(`
67ed2db8d677e59ec4a4cefb06858cf2a1a89fa1 127.0.0.1:30002@31002,redis-cluster-leader-0 master - 0 1426238316232 2 disconnected 5461-10922
e7d1eecce10fd6bb5eb35b9f99a514335d9ba9ca 127.0.0.1:30001@31001,redis-cluster-leader-1 myself,master - 0 0 1 connected 0-5460
`)

	// no pod registered for redis-cluster-leader-0, so IP resolution returns ""
	k8sClient := k8sClientFake.NewSimpleClientset()
	port := 6379
	err := repairDisconnectedNodes(ctx, k8sClient, &rcvb2.RedisCluster{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
		},
		Spec: rcvb2.RedisClusterSpec{
			Port: &port,
		},
	}, redisClient, func(podName string) *redis.Client {
		t.Errorf("unexpected follower client requested for pod %s", podName)
		return nil
	})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get IP for pod redis-cluster-leader-0")
	assert.NoError(t, mock.ExpectationsWereMet(), "no CLUSTER MEET should be issued for a node without an IP")
}

func TestRepairDisconnectedNodesAttemptedOnAllFailedMasters(t *testing.T) {
	ctx := context.Background()
	redisClient, mock := redismock.NewClientMock()
	mock.ExpectClusterNodes().SetVal(`
f50a249495a726e91027bcd146195b00d570e953 :6379@16379,redis-cluster-leader-4 master,fail? - 1751370819096 1751370819096 5 disconnected 6554-8191
739d121f388594dfaa29d6a444e81dcd86aa80a3 10.244.0.20:6379@16379,redis-cluster-leader-0 myself,master - 0 1751370819096 4 connected 4915-6553
d1da1fad9357fb6d732ae982506349c64dd96dc0 :6379@16379,redis-cluster-leader-8 master,fail? - 1751370819096 1751370819096 9 disconnected 13107-14745
16aa3a2ce08e89d381acc12b6efd57566f447e0d :6379@16379,redis-cluster-leader-1 master,fail? - 1751370819096 1751370819096 2 disconnected 1638-3276
cd7d74ed6d1ac05ef0b461c1b5507f5803c61e64 :6379@16379,redis-cluster-leader-6 master,fail? - 1751370819096 1751370819096 7 disconnected 9830-11468
241e5586f3b098f23a299d338d5489af1c339634 :6379@16379,redis-cluster-leader-2 master,fail - 1751370819096 1751370819096 3 disconnected 3277-4914
95dfc2570766aec1fd0e18901554c39289f27428 :6379@16379,redis-cluster-leader-7 master,fail? - 1751370819096 1751370819096 8 disconnected 11469-13106
91eaa5364d0d02056802de51cceaa91dfa3ef41a :6379@16379,redis-cluster-leader-5 master,fail? - 1751370819096 1751370819096 6 disconnected 8192-9829
c79b711cacfbcc1dbf7df8a1f88863f59552ed35 :6379@16379,redis-cluster-leader-3 master,fail? - 1751370819096 1751370819096 1 disconnected 0-1637
bffda5dec210cd73576a3993156dc134b5c63a4f :6379@16379,redis-cluster-leader-9 master,fail? - 1751370819096 1751370819096 10 disconnected 14746-16383
`)

	namespace := "default"
	newPodIP := "0.0.0.0"
	k8sObjects := []runtime.Object{}
	// skip 0 so it fails to be retried and the rest are still tried
	expectedErr := fmt.Errorf("CLUSTER MEET command failed")
	for i := 1; i < 10; i++ {
		// pick leader-3 to have its command fail. We should still expect the others to be called
		if i == 3 {
			mock.ExpectClusterMeet(newPodIP, "6379").SetErr(expectedErr)
		} else {
			mock.ExpectClusterMeet(newPodIP, "6379").SetVal("OK")
		}
		k8sObjects = append(k8sObjects, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "redis-cluster-leader-" + strconv.Itoa(i),
				Namespace: namespace,
			},
			Status: corev1.PodStatus{
				PodIP: newPodIP,
			},
		})
	}
	k8sClient := k8sClientFake.NewSimpleClientset(k8sObjects...)

	port := 6379
	err := repairDisconnectedNodes(ctx, k8sClient, &rcvb2.RedisCluster{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
		},
		Spec: rcvb2.RedisClusterSpec{
			Port: &port,
		},
	}, redisClient, func(podName string) *redis.Client {
		t.Errorf("unexpected follower client requested for pod %s", podName)
		return nil
	})
	assert.Error(t, err)
	assert.Equal(t, expectedErr, err, "Expected error to match the one set in the mock")
}

func TestReplicationLinkUp(t *testing.T) {
	tests := []struct {
		name     string
		info     string
		expected bool
	}{
		{
			name:     "replication up",
			info:     "# Replication\r\nrole:slave\r\nmaster_host:10.0.0.1\r\nmaster_port:6379\r\nmaster_link_status:up\r\nmaster_last_io_seconds_ago:1\r\n",
			expected: true,
		},
		{
			name:     "replication down",
			info:     "# Replication\r\nrole:slave\r\nmaster_host:10.0.0.1\r\nmaster_port:6379\r\nmaster_link_status:down\r\nmaster_last_io_seconds_ago:-1\r\n",
			expected: false,
		},
		{
			name:     "master node - no master_link_status field",
			info:     "# Replication\r\nrole:master\r\nconnected_slaves:2\r\n",
			expected: true,
		},
		{
			name:     "empty info",
			info:     "",
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, replicationLinkUp(tt.info))
		})
	}
}

func TestRepairStaleReplication_replicationDown(t *testing.T) {
	ctx := context.Background()
	redisClient, mock := redismock.NewClientMock()

	mock.ExpectClusterNodes().SetVal(`
e7d1eecce10fd6bb5eb35b9f99a514335d9ba9ca 127.0.0.1:30001@31001,redis-cluster-leader-0 myself,master - 0 0 1 connected 0-16383
07c37dfeb235213a872192d90877d0cd55635b91 127.0.0.1:30002@31002,redis-cluster-follower-0 slave e7d1eecce10fd6bb5eb35b9f99a514335d9ba9ca 0 1426238317239 1 connected
`)

	followerClient, followerMock := redismock.NewClientMock()
	followerMock.ExpectInfo("replication").SetVal(
		"# Replication\r\nrole:slave\r\nmaster_host:10.130.24.167\r\nmaster_port:6379\r\nmaster_link_status:down\r\nmaster_last_io_seconds_ago:-1\r\n",
	)
	followerMock.ExpectClusterReplicate("e7d1eecce10fd6bb5eb35b9f99a514335d9ba9ca").SetVal("OK")

	namer := newClusterNodePodNamer(k8sClientFake.NewSimpleClientset(), &rcvb2.RedisCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "redis-cluster", Namespace: "default"},
	})
	repaired, lastError := repairStaleReplication(ctx, redisClient, func(_ string) *redis.Client {
		return followerClient
	}, namer.resolvePod)
	assert.NoError(t, lastError)
	assert.Equal(t, 1, repaired)
	assert.NoError(t, followerMock.ExpectationsWereMet(), "expected CLUSTER REPLICATE on the stale follower")
}

func TestRepairStaleReplication_replicationUp(t *testing.T) {
	ctx := context.Background()
	redisClient, mock := redismock.NewClientMock()

	mock.ExpectClusterNodes().SetVal(`
e7d1eecce10fd6bb5eb35b9f99a514335d9ba9ca 127.0.0.1:30001@31001,redis-cluster-leader-0 myself,master - 0 0 1 connected 0-16383
07c37dfeb235213a872192d90877d0cd55635b91 127.0.0.1:30002@31002,redis-cluster-follower-0 slave e7d1eecce10fd6bb5eb35b9f99a514335d9ba9ca 0 1426238317239 1 connected
`)

	followerClient, followerMock := redismock.NewClientMock()
	followerMock.ExpectInfo("replication").SetVal(
		"# Replication\r\nrole:slave\r\nmaster_host:10.0.0.1\r\nmaster_port:6379\r\nmaster_link_status:up\r\nmaster_last_io_seconds_ago:0\r\n",
	)

	namer := newClusterNodePodNamer(k8sClientFake.NewSimpleClientset(), &rcvb2.RedisCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "redis-cluster", Namespace: "default"},
	})
	repaired, lastError := repairStaleReplication(ctx, redisClient, func(_ string) *redis.Client {
		return followerClient
	}, namer.resolvePod)
	assert.NoError(t, lastError)
	assert.Equal(t, 0, repaired)
}

func TestReplicationSyncInProgress(t *testing.T) {
	tests := []struct {
		name     string
		info     string
		expected bool
	}{
		{
			name:     "full resync in progress",
			info:     "# Replication\r\nrole:slave\r\nmaster_host:10.0.0.1\r\nmaster_port:6379\r\nmaster_link_status:down\r\nmaster_sync_in_progress:1\r\n",
			expected: true,
		},
		{
			name:     "no sync in progress",
			info:     "# Replication\r\nrole:slave\r\nmaster_host:10.0.0.1\r\nmaster_port:6379\r\nmaster_link_status:down\r\nmaster_sync_in_progress:0\r\n",
			expected: false,
		},
		{
			name:     "master node - no master_sync_in_progress field",
			info:     "# Replication\r\nrole:master\r\nconnected_slaves:2\r\n",
			expected: false,
		},
		{
			name:     "empty info",
			info:     "",
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, replicationSyncInProgress(tt.info))
		})
	}
}

func TestRepairStaleReplication_fullResyncInProgress(t *testing.T) {
	ctx := context.Background()
	redisClient, mock := redismock.NewClientMock()

	mock.ExpectClusterNodes().SetVal(`
e7d1eecce10fd6bb5eb35b9f99a514335d9ba9ca 127.0.0.1:30001@31001,redis-cluster-leader-0 myself,master - 0 0 1 connected 0-16383
07c37dfeb235213a872192d90877d0cd55635b91 127.0.0.1:30002@31002,redis-cluster-follower-0 slave e7d1eecce10fd6bb5eb35b9f99a514335d9ba9ca 0 1426238317239 1 connected
`)

	followerClient, followerMock := redismock.NewClientMock()
	followerMock.ExpectInfo("replication").SetVal(
		"# Replication\r\nrole:slave\r\nmaster_host:10.130.24.167\r\nmaster_port:6379\r\nmaster_link_status:down\r\nmaster_last_io_seconds_ago:-1\r\nmaster_sync_in_progress:1\r\n",
	)

	namer := newClusterNodePodNamer(k8sClientFake.NewSimpleClientset(), &rcvb2.RedisCluster{})
	repaired, lastError := repairStaleReplication(ctx, redisClient, func(_ string) *redis.Client {
		return followerClient
	}, namer.resolvePod)
	assert.NoError(t, lastError)
	assert.Equal(t, 0, repaired)
	assert.NoError(t, followerMock.ExpectationsWereMet(), "expected no CLUSTER REPLICATE during a full resync")
}

func redisPodWithIP(ip string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "redis-pod", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: ip},
	}
}

func TestGetRedisServerIP(t *testing.T) {
	for _, tt := range []struct {
		name string
		pod  *corev1.Pod
		want string
	}{
		{"IPv4", redisPodWithIP("192.168.1.1"), "192.168.1.1"},
		{"IPv6", redisPodWithIP("2001:0db8:85a3:0000:0000:8a2e:0370:7334"), "2001:0db8:85a3:0000:0000:8a2e:0370:7334"},
		{"pod not found", nil, ""},
		{"empty IP", redisPodWithIP(""), ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var pods []runtime.Object
			if tt.pod != nil {
				pods = append(pods, tt.pod)
			}
			client := k8sClientFake.NewSimpleClientset(pods...)
			info := RedisDetails{PodName: "redis-pod", Namespace: "default"}
			assert.Equal(t, tt.want, getRedisServerIP(t.Context(), client, info))
		})
	}
}

func TestGetRedisServerAddress(t *testing.T) {
	for _, tt := range []struct {
		ip      string
		address string
	}{
		{"192.168.1.1", "192.168.1.1:6379"},
		{"2001:0db8:85a3:0000:0000:8a2e:0370:7334", "[2001:0db8:85a3:0000:0000:8a2e:0370:7334]:6379"},
	} {
		t.Run(tt.ip, func(t *testing.T) {
			pod := redisPodWithIP(tt.ip)
			client := k8sClientFake.NewSimpleClientset(pod)
			info := RedisDetails{PodName: pod.Name, Namespace: pod.Namespace}
			assert.Equal(t, tt.address, getRedisServerAddress(t.Context(), client, info, 6379))
		})
	}
}

func redisCommandTestCluster(name string, size int32, version *string) *rcvb2.RedisCluster {
	return &rcvb2.RedisCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       rcvb2.RedisClusterSpec{ClusterSize: ptr.To(size), ClusterVersion: version, Port: ptr.To(6379)},
	}
}

func TestExecuteSingleLeaderAddSlots(t *testing.T) {
	for _, tt := range []struct {
		name              string
		version           *string
		withAuth, withTLS bool
		flags             []string
		rangeCommand      bool
	}{
		{name: "v7", version: ptr.To("v7"), rangeCommand: true},
		{name: "v7 with auth", version: ptr.To("v7"), withAuth: true, flags: []string{"-a", authTestPassword}, rangeCommand: true},
		{name: "v8", version: ptr.To("v8"), rangeCommand: true},
		{name: "v6", version: ptr.To("v6")},
		{name: "unset version"},
		{name: "TLS", withTLS: true, flags: []string{"--tls", "--cacert", "/tls/ca.crt", "--cert", "/tls/tls.crt", "--key", "/tls/tls.key", "--insecure"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cr := newAuthTestCluster(tt.withAuth)
			cr.Spec.ClusterVersion = tt.version
			cr.Spec.Port = ptr.To(6379)
			if tt.withTLS {
				cr.Spec.TLS = &common.TLSConfig{CaCertFile: "ca.crt"}
			}
			client := k8sClientFake.NewSimpleClientset(authTestSecret(), leaderPod(false, "", ""))
			var commands [][]string
			err := executeSingleLeaderAddSlots(t.Context(), client, cr, func(_ context.Context, _ kubernetes.Interface, _ *rcvb2.RedisCluster, cmd []string, podName string) (string, error) {
				assert.Equal(t, authTestLeaderPod, podName)
				commands = append(commands, cmd)
				return "OK", nil
			})
			require.NoError(t, err)
			prefix := append([]string{"redis-cli"}, tt.flags...)
			if tt.rangeCommand {
				require.Equal(t, [][]string{append(prefix, "CLUSTER", "ADDSLOTSRANGE", "0", "16383")}, commands)
				return
			}
			assertSlotBatches(t, commands, append(prefix, "CLUSTER", "ADDSLOTS"))
		})
	}
}

func assertSlotBatches(t *testing.T, commands [][]string, prefix []string) {
	t.Helper()
	require.Len(t, commands, 17)
	slot := 0
	for _, cmd := range commands {
		require.Greater(t, len(cmd), len(prefix))
		require.Equal(t, prefix, cmd[:len(prefix)])
		slots := cmd[len(prefix):]
		require.LessOrEqual(t, len(slots), 1000)
		for _, s := range slots {
			require.Equal(t, strconv.Itoa(slot), s)
			slot++
		}
	}
	assert.Equal(t, 16384, slot)
}

func TestCreateMultipleLeaderRedisCommand(t *testing.T) {
	names := []string{
		"mycluster-leader-0.mycluster-leader-headless.default.svc.cluster.local:6379",
		"mycluster-leader-1.mycluster-leader-headless.default.svc.cluster.local:6379",
		"mycluster-leader-2.mycluster-leader-headless.default.svc.cluster.local:6379",
	}
	ipv4 := []string{"192.168.1.1:6379", "192.168.1.2:6379", "192.168.1.3:6379"}
	for _, tt := range []struct {
		name      string
		version   *string
		endpoints []string
		ipv6      bool
	}{
		{"v7", ptr.To("v7"), names, false},
		{"v8", ptr.To("v8"), names, false},
		{"v6", ptr.To("v6"), ipv4, false},
		{"default", nil, ipv4, false},
		{"IPv6", nil, []string{"2001:db8:42:1::100:6379", "2001:db8:42:1::101:6379", "2001:db8:42:1::102:6379"}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cr := redisCommandTestCluster("mycluster", 3, tt.version)
			var client *k8sClientFake.Clientset
			if tt.ipv6 {
				client = mock_utils.CreateFakeClientWithIPv6PodIPs_LeaderPods(cr)
			} else {
				client = mock_utils.CreateFakeClientWithPodIPs_LeaderPods(cr)
			}
			invocation := CreateMultipleLeaderRedisCommand(t.Context(), client, cr)
			want := append([]string{"redis-cli", "--cluster", "create"}, tt.endpoints...)
			assert.Equal(t, append(want, "--cluster-yes"), invocation.Args())
		})
	}
}

func TestGetRedisTLSArgs(t *testing.T) {
	tests := []struct {
		name       string
		tlsConfig  *common.TLSConfig
		clientHost string
		expected   []string
	}{
		{
			name:       "with TLS configuration",
			tlsConfig:  &common.TLSConfig{},
			clientHost: "redis-host",
			expected:   []string{"--tls", "--cert", "/tls/tls.crt", "--key", "/tls/tls.key", "--insecure"},
		},
		{
			name: "with TLS and explicit CA configuration",
			tlsConfig: &common.TLSConfig{
				CaCertFile: "custom-ca.crt",
			},
			clientHost: "redis-host",
			expected:   []string{"--tls", "--cacert", "/tls/custom-ca.crt", "--cert", "/tls/tls.crt", "--key", "/tls/tls.key", "--insecure"},
		},
		{
			name: "with custom client certificate and key keys",
			tlsConfig: &common.TLSConfig{
				CaCertFile:  "custom-ca.crt",
				CertKeyFile: "custom-tls.crt",
				KeyFile:     "custom-tls.key",
			},
			clientHost: "redis-host",
			expected:   []string{"--tls", "--cacert", "/tls/custom-ca.crt", "--cert", "/tls/custom-tls.crt", "--key", "/tls/custom-tls.key", "--insecure"},
		},
		{
			name:       "without TLS configuration",
			tlsConfig:  nil,
			clientHost: "redis-host",
			expected:   []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := getRedisTLSArgs(tt.tlsConfig, tt.clientHost)
			assert.Equal(t, tt.expected, cmd, "Expected command arguments do not match")
		})
	}
}

func TestCreateRedisReplicationCommand(t *testing.T) {
	names := []string{
		"redis-cluster-follower-0.redis-cluster-follower-headless.default.svc.cluster.local:6379",
		"redis-cluster-leader-0.redis-cluster-leader-headless.default.svc.cluster.local:6379",
		"--cluster-slave",
	}
	for _, tt := range []struct {
		name       string
		version    *string
		secretName string
		ipv6       bool
		args       []string
	}{
		{"v7", ptr.To("v7"), "redis-password-secret", false, append(names, "-a", "password")},
		{"v7 missing password", ptr.To("v7"), "wrong-name", false, names},
		{"default", nil, "", false, []string{"192.168.2.1:6379", "192.168.1.1:6379", "--cluster-slave"}},
		{"IPv6", nil, "", true, []string{"2001:db8:42:2::200:6379", "2001:db8:42:1::100:6379", "--cluster-slave"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cr := redisCommandTestCluster("redis-cluster", 3, tt.version)
			var objects []runtime.Object
			if tt.ipv6 {
				objects = mock_utils.CreateFakeObjectWithIPv6PodIPs(cr)
			} else {
				objects = mock_utils.CreateFakeObjectWithPodIPs(cr)
			}
			if tt.secretName != "" {
				cr.Spec.KubernetesConfig.ExistingPasswordSecret = &common.ExistingPasswordSecret{Name: ptr.To("redis-password-secret"), Key: ptr.To("password")}
				objects = append(objects, mock_utils.CreateFakeObjectWithSecret(tt.secretName, cr.Namespace, "password")...)
			}
			leader := RedisDetails{PodName: "redis-cluster-leader-0", Namespace: cr.Namespace}
			follower := RedisDetails{PodName: "redis-cluster-follower-0", Namespace: cr.Namespace}
			cmd := createRedisReplicationCommand(t.Context(), k8sClientFake.NewSimpleClientset(objects...), cr, leader, follower)
			assert.Equal(t, append([]string{"redis-cli", "--cluster", "add-node"}, tt.args...), cmd)
		})
	}
}

func TestGetContainerID(t *testing.T) {
	cr := redisCommandTestCluster("redis-cluster", 3, nil)
	for _, tt := range []struct {
		name       string
		containers []corev1.Container
		wantID     int
	}{
		{"leader container", []corev1.Container{{Name: "redis-cluster-leader"}, {Name: "another-container"}}, 0},
		{"pod not found", nil, -1},
		{"leader container missing", []corev1.Container{{Name: "non-leader-container"}}, -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			podName := cr.Name + "-leader-0"
			var objects []runtime.Object
			if tt.containers != nil {
				objects = append(objects, &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: cr.Namespace},
					Spec:       corev1.PodSpec{Containers: tt.containers},
				})
			}
			id, pod := getContainerID(t.Context(), k8sClientFake.NewSimpleClientset(objects...), cr, podName)
			assert.Equal(t, tt.wantID, id)
			if tt.wantID == -1 {
				assert.Nil(t, pod)
				return
			}
			require.NotNil(t, pod)
			assert.Equal(t, podName, pod.Name)
			assert.Equal(t, cr.Namespace, pod.Namespace)
		})
	}
}

const replicationBacklogInfo = "master_failover_state:no-failover\r\n" +
	"master_replid:7b634a76ebb7d5f07007f1d5aec8abff8200704e\r\n" +
	"master_replid2:0000000000000000000000000000000000000000\r\n" +
	"master_repl_offset:0\r\n" +
	"second_repl_offset:-1\r\n" +
	"repl_backlog_active:0\r\n" +
	"repl_backlog_size:1048576\r\n" +
	"repl_backlog_first_byte_offset:0\r\n" +
	"repl_backlog_histlen:0\r\n"

func Test_checkAttachedSlave(t *testing.T) {
	tests := []struct {
		name               string
		podName            string
		infoReturn         string
		infoErr            error
		expectedSlaveCount int
	}{
		{
			name:    "no attached slaves",
			podName: "pod1",
			infoReturn: "# Replication\r\n" +
				"role:master\r\n" +
				"connected_slaves:0\r\n" +
				replicationBacklogInfo,
			expectedSlaveCount: 0,
		},
		{
			name:    "two attached slaves",
			podName: "pod2",
			infoReturn: "# Replication\r\n" +
				"role:master\r\n" +
				"connected_slaves:2\r\n" +
				replicationBacklogInfo,
			expectedSlaveCount: 2,
		},
		{
			name:               "error fetching slave info",
			podName:            "pod3",
			infoReturn:         "",
			infoErr:            redis.ErrClosed,
			expectedSlaveCount: -1,
		},
		{
			name:    "field not found",
			podName: "pod2",
			infoReturn: "# Replication\r\n" +
				"role:master\r\n" +
				replicationBacklogInfo,
			expectedSlaveCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.TODO()
			client, mock := redismock.NewClientMock()

			if tt.infoErr != nil {
				mock.ExpectInfo("Replication").SetErr(tt.infoErr)
			} else {
				mock.ExpectInfo("Replication").SetVal(tt.infoReturn)
			}

			slaveCount := checkAttachedSlave(ctx, client, tt.podName)
			assert.Equal(t, tt.expectedSlaveCount, slaveCount, "Test case: "+tt.name)
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unmet expectations: %s", err)
			}
		})
	}
}

func Test_checkRedisOffset(t *testing.T) {
	tests := []struct {
		name           string
		podName        string
		infoReturn     string
		infoErr        error
		expectedOffset int64
	}{
		{
			name:    "valid offset",
			podName: "pod1",
			infoReturn: "# Replication\r\n" +
				"role:master\r\n" +
				"connected_slaves:0\r\n" +
				"master_repl_offset:12345\r\n",
			expectedOffset: 12345,
		},
		{
			name:           "error fetching offset info",
			podName:        "pod2",
			infoErr:        redis.ErrClosed,
			expectedOffset: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.TODO()
			client, mock := redismock.NewClientMock()

			if tt.infoErr != nil {
				mock.ExpectInfo("Replication").SetErr(tt.infoErr)
			} else {
				mock.ExpectInfo("Replication").SetVal(tt.infoReturn)
			}

			offset, err := checkRedisOffset(ctx, client, tt.podName)
			if err != nil {
				assert.Error(t, err)
			}

			assert.Equal(t, tt.expectedOffset, offset, "Test case: "+tt.name)
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unmet expectations: %s", err)
			}
		})
	}
}

func Test_checkRedisServerRole(t *testing.T) {
	tests := []struct {
		name           string
		podName        string
		infoReturn     string
		infoErr        error
		expectedResult string
	}{
		{
			name:    "redis master role",
			podName: "pod1",
			infoReturn: "# Replication\r\n" +
				"role:master\r\n" +
				"connected_slaves:0\r\n" +
				replicationBacklogInfo,
			expectedResult: "master",
		},
		{
			name:    "redis slave role",
			podName: "pod2",
			infoReturn: "# Replication\r\n" +
				"role:slave\r\n" +
				"connected_slaves:0\r\n" +
				replicationBacklogInfo,
			expectedResult: "slave",
		},
		{
			name:    "error fetching role info",
			podName: "pod3",
			infoErr: redis.ErrClosed,
		},
		{
			name:    "field not found",
			podName: "pod2",
			infoReturn: "# Replication\r\n" +
				"connected_slaves:0\r\n" +
				replicationBacklogInfo,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.TODO()
			client, mock := redismock.NewClientMock()

			if tt.infoErr != nil {
				mock.ExpectInfo("Replication").SetErr(tt.infoErr)
			} else {
				mock.ExpectInfo("Replication").SetVal(tt.infoReturn)
			}

			role, err := checkRedisServerRole(ctx, client, tt.podName)
			assert.ErrorIs(t, err, tt.infoErr)
			assert.Equal(t, tt.expectedResult, role)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestClusterNodes(t *testing.T) {
	// Discard logs

	tests := []struct {
		name               string
		expectError        error
		clusterNodesOutput string
		expectedResult     []clusterNodesResponse
	}{
		{
			name: "Detailed cluster nodes output",
			clusterNodesOutput: `07c37dfeb235213a872192d90877d0cd55635b91 127.0.0.1:30004@31004,hostname4 slave e7d1eecce10fd6bb5eb35b9f99a514335d9ba9ca 0 1426238317239 4 connected
67ed2db8d677e59ec4a4cefb06858cf2a1a89fa1 127.0.0.1:30002@31002,hostname2 master - 0 1426238316232 2 connected 5461-10922
292f8b365bb7edb5e285caf0b7e6ddc7265d2f4f 127.0.0.1:30003@31003,hostname3 master - 0 1426238318243 3 connected 10923-16383
6ec23923021cf3ffec47632106199cb7f496ce01 127.0.0.1:30005@31005,hostname5 slave 67ed2db8d677e59ec4a4cefb06858cf2a1a89fa1 0 1426238316232 5 connected
824fe116063bc5fcf9f4ffd895bc17aee7731ac3 127.0.0.1:30006@31006,hostname6 slave 292f8b365bb7edb5e285caf0b7e6ddc7265d2f4f 0 1426238317741 6 connected
e7d1eecce10fd6bb5eb35b9f99a514335d9ba9ca 127.0.0.1:30001@31001,hostname1 myself,master - 0 0 1 connected 0-5460`,
			expectedResult: []clusterNodesResponse{
				{"07c37dfeb235213a872192d90877d0cd55635b91", "127.0.0.1:30004@31004,hostname4", "slave", "e7d1eecce10fd6bb5eb35b9f99a514335d9ba9ca", "0", "1426238317239", "4", "connected"},
				{"67ed2db8d677e59ec4a4cefb06858cf2a1a89fa1", "127.0.0.1:30002@31002,hostname2", "master", "-", "0", "1426238316232", "2", "connected", "5461-10922"},
				{"292f8b365bb7edb5e285caf0b7e6ddc7265d2f4f", "127.0.0.1:30003@31003,hostname3", "master", "-", "0", "1426238318243", "3", "connected", "10923-16383"},
				{"6ec23923021cf3ffec47632106199cb7f496ce01", "127.0.0.1:30005@31005,hostname5", "slave", "67ed2db8d677e59ec4a4cefb06858cf2a1a89fa1", "0", "1426238316232", "5", "connected"},
				{"824fe116063bc5fcf9f4ffd895bc17aee7731ac3", "127.0.0.1:30006@31006,hostname6", "slave", "292f8b365bb7edb5e285caf0b7e6ddc7265d2f4f", "0", "1426238317741", "6", "connected"},
				{"e7d1eecce10fd6bb5eb35b9f99a514335d9ba9ca", "127.0.0.1:30001@31001,hostname1", "myself,master", "-", "0", "0", "1", "connected", "0-5460"},
			},
		},
		{
			name:           "Error from ClusterNodes",
			expectError:    redis.ErrClosed,
			expectedResult: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := redismock.NewClientMock()

			if tc.expectError != nil {
				mock.ExpectClusterNodes().SetErr(tc.expectError)
			} else {
				mock.ExpectClusterNodes().SetVal(tc.clusterNodesOutput)
			}
			result, err := clusterNodes(context.TODO(), db)

			if tc.expectError != nil {
				assert.Nil(t, result)
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.ElementsMatch(t, tc.expectedResult, result)
			}

			// Ensure all expectations are met
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	}
}

func TestBootstrapSingleLeaderStopsOnRefusedReset(t *testing.T) {
	leader, mock := redismock.NewClientMock()
	mock.ExpectClusterNodes().SetVal("node 127.0.0.1:6379@16379 myself,master - 0 0 0 connected")
	refused := errors.New("ERR CLUSTER RESET can't be called with master nodes containing keys")
	mock.ExpectDo("cluster", "reset").SetErr(refused)
	mock.ExpectFlushAll().SetVal("OK")
	cr := redisCommandTestCluster("example", 1, nil)
	err := bootstrapSingleLeader(t.Context(), k8sClientFake.NewSimpleClientset(), cr, leader, failOnSlotAssignment(t))
	require.ErrorIs(t, err, refused)
	require.ErrorContains(t, mock.ExpectationsWereMet(), "flushall")
}

func TestBootstrapSingleLeaderRefusesRecoveredReplica(t *testing.T) {
	leader, mock := redismock.NewClientMock()
	mock.ExpectClusterNodes().SetVal("node 127.0.0.1:6379@16379 myself,slave upstream 0 0 0 connected")
	mock.ExpectDo("cluster", "reset").SetVal("OK")
	cr := redisCommandTestCluster("example", 1, nil)
	err := bootstrapSingleLeader(t.Context(), k8sClientFake.NewSimpleClientset(), cr, leader, failOnSlotAssignment(t))
	require.ErrorContains(t, err, "myself,slave")
	require.ErrorContains(t, mock.ExpectationsWereMet(), "reset")
}

func failOnSlotAssignment(t *testing.T) podExecFunc {
	t.Helper()
	return func(_ context.Context, _ kubernetes.Interface, _ *rcvb2.RedisCluster, cmd []string, _ string) (string, error) {
		t.Fatalf("unexpected slot assignment: %v", cmd)
		return "", nil
	}
}

func TestBootstrapSingleLeaderAssignsSlotsAfterReset(t *testing.T) {
	leader, mock := redismock.NewClientMock()
	mock.ExpectClusterNodes().SetVal("node 127.0.0.1:6379@16379 myself,master - 0 0 0 connected")
	mock.ExpectDo("cluster", "reset").SetVal("OK")
	cr := redisCommandTestCluster("example", 1, ptr.To("v7"))
	var commands [][]string
	err := bootstrapSingleLeader(t.Context(), k8sClientFake.NewSimpleClientset(), cr, leader,
		func(_ context.Context, _ kubernetes.Interface, _ *rcvb2.RedisCluster, cmd []string, _ string) (string, error) {
			commands = append(commands, cmd)
			return "OK", nil
		})
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
	require.Equal(t, [][]string{{"redis-cli", "CLUSTER", "ADDSLOTSRANGE", "0", "16383"}}, commands)
}

func TestExecuteSingleLeaderAddSlotsNilPort(t *testing.T) {
	cr := redisCommandTestCluster("example", 1, ptr.To("v7"))
	cr.Spec.Port = nil
	var commands [][]string
	err := executeSingleLeaderAddSlots(t.Context(), k8sClientFake.NewSimpleClientset(), cr,
		func(_ context.Context, _ kubernetes.Interface, _ *rcvb2.RedisCluster, cmd []string, _ string) (string, error) {
			commands = append(commands, cmd)
			return "OK", nil
		})
	require.NoError(t, err)
	require.Equal(t, [][]string{{"redis-cli", "CLUSTER", "ADDSLOTSRANGE", "0", "16383"}}, commands)
}

func TestParseClusterNodeAddress(t *testing.T) {
	tests := []struct {
		name             string
		field            string
		expectedIP       string
		expectedPort     string
		expectedHostname string
		expectError      bool
	}{
		{
			name:             "address with an announced hostname",
			field:            "127.0.0.1:30001@31001,redis-cluster-leader-0.redis-cluster-leader-headless.default.svc.cluster.local",
			expectedIP:       "127.0.0.1",
			expectedPort:     "30001",
			expectedHostname: "redis-cluster-leader-0.redis-cluster-leader-headless.default.svc.cluster.local",
		},
		{
			name:         "address without a hostname",
			field:        "192.0.2.16:30366@30781",
			expectedIP:   "192.0.2.16",
			expectedPort: "30366",
		},
		{
			name:             "address with auxiliary fields after the hostname",
			field:            "127.0.0.1:6379@16379,redis-cluster-leader-0,shard-id=69bfa0c",
			expectedIP:       "127.0.0.1",
			expectedPort:     "6379",
			expectedHostname: "redis-cluster-leader-0",
		},
		{
			name:         "IPv6 address",
			field:        "2001:db8::1:6379@16379",
			expectedIP:   "2001:db8::1",
			expectedPort: "6379",
		},
		{
			name:        "address without a port",
			field:       "127.0.0.1",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			address, err := parseClusterNodeAddress(clusterNodesResponse{"nodeid", tt.field, "master"})
			if tt.expectError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expectedIP, address.ip)
			assert.Equal(t, tt.expectedPort, address.port)
			assert.Equal(t, tt.expectedHostname, address.hostname)
		})
	}

	t.Run("entry without an address field", func(t *testing.T) {
		_, err := parseClusterNodeAddress(clusterNodesResponse{"nodeid"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "want at least 2")
	})
}

func nodePortTestCluster() *rcvb2.RedisCluster {
	cr := redisCommandTestCluster("redis-cluster", 1, nil)
	cr.Spec.KubernetesConfig.Service = &common.ServiceConfig{ServiceType: "NodePort"}
	return cr
}

func perPodNodePortService(name string, nodePort int32) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeNodePort,
			Ports: []corev1.ServicePort{
				{Name: "redis-bus", Port: 16379, NodePort: nodePort + 1000},
				{Name: "redis-client", Port: 6379, NodePort: nodePort},
			},
		},
	}
}

func TestClusterNodePodNamer(t *testing.T) {
	client := k8sClientFake.NewSimpleClientset(
		perPodNodePortService("redis-cluster-leader-0", 30366),
		perPodNodePortService("redis-cluster-follower-0", 30445),
	)
	namer := newClusterNodePodNamer(client, nodePortTestCluster())
	node := func(address string) clusterNodesResponse {
		return clusterNodesResponse{"nodeid", address, "master"}
	}

	podName, byAddress, err := namer.resolvePod(t.Context(), node("127.0.0.1:30001@31001,redis-cluster-leader-0.headless.default.svc.cluster.local"))
	require.NoError(t, err)
	assert.Equal(t, "redis-cluster-leader-0", podName)
	assert.False(t, byAddress)
	assert.Empty(t, client.Actions())

	_, _, err = namer.resolvePod(t.Context(), clusterNodesResponse{"f54b90db", ":0@0", "master,noaddr"})
	require.ErrorContains(t, err, "announces no address")
	assert.ErrorContains(t, err, "f54b90db")
	assert.Empty(t, client.Actions())

	for _, tt := range []struct{ address, podName string }{
		{"192.0.2.16:30445@30199", "redis-cluster-follower-0"},
		{"192.0.2.99:30366@30781", "redis-cluster-leader-0"},
	} {
		podName, byAddress, err := namer.resolvePod(t.Context(), node(tt.address))
		require.NoError(t, err)
		assert.Equal(t, tt.podName, podName)
		assert.True(t, byAddress)
	}
	_, _, err = namer.resolvePod(t.Context(), node("192.0.2.16:31999@32999"))
	require.ErrorContains(t, err, `announces address "192.0.2.16:31999@32999"`)
	require.Len(t, client.Actions(), 2)
	for _, action := range client.Actions() {
		assert.True(t, action.Matches("get", "services"))
	}
}

func TestClusterNodePodNamerByPodIP(t *testing.T) {
	client := k8sClientFake.NewSimpleClientset(newReadyRedisPod("redis-cluster-follower-0", "10.0.0.2"))
	namer := newClusterNodePodNamer(client, redisCommandTestCluster("redis-cluster", 1, nil))
	podName, byAddress, err := namer.resolvePod(t.Context(), clusterNodesResponse{"nodeid", "10.0.0.2:6379@16379"})
	require.NoError(t, err)
	assert.Equal(t, "redis-cluster-follower-0", podName)
	assert.True(t, byAddress)
}

func TestClusterNodePodNamerCachesIndexError(t *testing.T) {
	client := k8sClientFake.NewSimpleClientset()
	apiErr := apierrors.NewServiceUnavailable("pod lookup unavailable")
	client.PrependReactor("get", "pods", func(k8sTesting.Action) (bool, runtime.Object, error) {
		return true, nil, apiErr
	})
	namer := newClusterNodePodNamer(client, redisCommandTestCluster("redis-cluster", 1, nil))
	for _, node := range []clusterNodesResponse{
		{"follower-a", "10.0.0.2:6379@16379"},
		{"follower-b", "10.0.0.3:6379@16379"},
	} {
		_, _, err := namer.resolvePod(t.Context(), node)
		require.ErrorIs(t, err, apiErr)
		require.Len(t, client.Actions(), 1)
	}
	assert.True(t, client.Actions()[0].Matches("get", "pods"))
}

func TestRepairStaleReplication_nodePortClusterWithoutHostname(t *testing.T) {
	ctx := context.Background()
	redisClient, mock := redismock.NewClientMock()

	mock.ExpectClusterNodes().SetVal(`
e7d1eecce10fd6bb5eb35b9f99a514335d9ba9ca 192.0.2.16:30366@30781 myself,master - 0 0 1 connected 0-16383
07c37dfeb235213a872192d90877d0cd55635b91 192.0.2.16:30445@30199 slave e7d1eecce10fd6bb5eb35b9f99a514335d9ba9ca 0 1426238317239 1 connected
`)

	followerClient, followerMock := redismock.NewClientMock()
	followerMock.ExpectDo("cluster", "myid").SetVal("07c37dfeb235213a872192d90877d0cd55635b91")
	followerMock.ExpectInfo("replication").SetVal(
		"# Replication\r\nrole:slave\r\nmaster_host:10.130.24.167\r\nmaster_port:6379\r\nmaster_link_status:down\r\n",
	)
	followerMock.ExpectClusterReplicate("e7d1eecce10fd6bb5eb35b9f99a514335d9ba9ca").SetVal("OK")

	client := k8sClientFake.NewSimpleClientset(
		perPodNodePortService("redis-cluster-leader-0", 30366),
		perPodNodePortService("redis-cluster-follower-0", 30445),
	)
	namer := newClusterNodePodNamer(client, nodePortTestCluster())

	var repairedPod string
	repaired, lastError := repairStaleReplication(ctx, redisClient, func(podName string) *redis.Client {
		repairedPod = podName
		return followerClient
	}, namer.resolvePod)

	require.NoError(t, lastError)
	assert.Equal(t, 1, repaired)
	assert.Equal(t, "redis-cluster-follower-0", repairedPod)
	assert.NoError(t, followerMock.ExpectationsWereMet(), "expected CLUSTER REPLICATE on the stale follower")
}

func TestRepairRejectsReassignedPodIP(t *testing.T) {
	for _, linkState := range []string{"disconnected", "connected"} {
		t.Run(linkState, func(t *testing.T) {
			const oldIP = "10.0.0.2"
			cr := redisCommandTestCluster("redis-cluster", 2, nil)
			client := k8sClientFake.NewSimpleClientset(
				newReadyRedisPod("redis-cluster-follower-0", "10.0.0.3"),
				newReadyRedisPod("redis-cluster-follower-1", oldIP),
			)
			leader, leaderMock := redismock.NewClientMock()
			leaderMock.ExpectClusterNodes().SetVal("follower-a " + oldIP + ":6379@16379 slave master-a 0 0 1 " + linkState)
			leaderMock.ExpectClusterMeet(oldIP, "6379").SetVal("OK")
			followerB, followerMock := redismock.NewClientMock()
			followerMock.ExpectDo("cluster", "myid").SetVal("follower-b")
			followerMock.ExpectClusterReplicate("master-a").SetVal("OK")
			makeClient := func(podName string) *redis.Client {
				require.Equal(t, "redis-cluster-follower-1", podName)
				return followerB
			}

			var err error
			if linkState == "disconnected" {
				err = repairDisconnectedNodes(t.Context(), client, cr, leader, makeClient)
			} else {
				namer := newClusterNodePodNamer(client, cr)
				var repaired int
				repaired, err = repairStaleReplication(t.Context(), leader, makeClient, namer.resolvePod)
				require.Zero(t, repaired)
			}
			require.EqualError(t, err, `CLUSTER MYID returned "follower-b", expected "follower-a"`)
			assert.ErrorContains(t, leaderMock.ExpectationsWereMet(), "[cluster meet "+oldIP+" 6379]")
			assert.ErrorContains(t, followerMock.ExpectationsWereMet(), "[cluster replicate master-a]")
		})
	}
}

func TestRepairDisconnectedNodesMatchingID(t *testing.T) {
	cr := redisCommandTestCluster("redis-cluster", 1, nil)
	pod := newReadyRedisPod("redis-cluster-follower-0", "10.0.0.2")
	client := k8sClientFake.NewSimpleClientset(pod)
	leader, leaderMock := redismock.NewClientMock()
	leaderMock.ExpectClusterNodes().SetVal("follower-a 10.0.0.2:6379@16379 slave master-a 0 0 1 disconnected")
	leaderMock.ExpectClusterMeet(pod.Status.PodIP, "6379").SetVal("OK")
	follower, followerMock := redismock.NewClientMock()
	followerMock.ExpectDo("cluster", "myid").SetVal("follower-a\r\n")
	followerMock.ExpectClusterReplicate("master-a").SetVal("OK")

	err := repairDisconnectedNodes(t.Context(), client, cr, leader, func(podName string) *redis.Client {
		require.Equal(t, pod.Name, podName)
		return follower
	})
	require.NoError(t, err)
	require.NoError(t, leaderMock.ExpectationsWereMet())
	require.NoError(t, followerMock.ExpectationsWereMet())
}
