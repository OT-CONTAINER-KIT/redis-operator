package redis

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	commonapi "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

func sentinelMonitoringAddress(address string) map[string]string {
	return map[string]string{"ip": address, "flags": "master", "config-epoch": "1", "port": "6379"}
}

func TestObserveSentinelsWithPlaceholderMonitors(t *testing.T) {
	rs, _, objects := newSentinelFixture("10.0.1.10", "10.0.1.11", "10.0.1.12")
	ctx := context.Background()
	voters, err := StandaloneSentinelVoters(ctx, k8sfake.NewSimpleClientset(objects...), rs)
	require.NoError(t, err)
	for _, tc := range []struct {
		address, otherAddress string
		monitored             int
		initializingHost      string
	}{
		{"0.0.0.0", "0.0.0.0", 0, ""},
		{"0.0.0.0:6379", "0.0.0.0:6379", 0, ""},
		{"::", "::", 0, ""},
		{"[::]:6379", "[::]:6379", 0, ""},
		{"10.0.0.10", "0.0.0.0", 1, "10.0.0.10"},
	} {
		t.Run(tc.address, func(t *testing.T) {
			client := &fakeRedisClient{sentinelMasterByHost: map[string]map[string]string{
				"10.0.1.10": sentinelMonitoringAddress(tc.address),
				"10.0.1.11": sentinelMonitoringAddress(tc.otherAddress),
				"10.0.1.12": sentinelMonitoringAddress(tc.otherAddress),
			}}
			obs, err := ObserveSentinels(ctx, client, voters, nil, false)
			require.NoError(t, err)
			assert.Equal(t, tc.monitored, obs.Monitored)
			assert.Equal(t, voters.ExpectedSize-tc.monitored, obs.Uninitialized)
			assert.Len(t, obs.Reports, tc.monitored)
			assert.Empty(t, obs.ElectedHost)
			assert.Equal(t, tc.initializingHost, obs.InitializingHost())
			assert.False(t, obs.Pending())
		})
	}
}

func TestGetSentinelElectedMasterWithPlaceholderMonitors(t *testing.T) {
	rs, _, sentinels := newSentinelFixture("10.0.1.10", "10.0.1.11", "10.0.1.12")
	rr, pods := newReplicationFixture("10.0.0.10", "10.0.0.11", "10.0.0.12")
	client := &fakeRedisClient{sentinelMasterByHost: map[string]map[string]string{
		"10.0.1.10": sentinelMonitoringAddress("0.0.0.0"),
		"10.0.1.11": sentinelMonitoringAddress("0.0.0.0"),
		"10.0.1.12": sentinelMonitoringAddress("0.0.0.0"),
	}}
	c := &checker{k8s: k8sfake.NewSimpleClientset(append(sentinels, pods...)...), redis: client}
	master, err := c.GetSentinelElectedMaster(context.Background(), rs, rr)
	require.NoError(t, err)
	assert.Equal(t, corev1.Pod{}, master)
	assert.ElementsMatch(t, []string{"10.0.1.10", "10.0.1.11", "10.0.1.12"}, client.connectHosts)
}

func TestGetSentinelElectedMaster(t *testing.T) {
	tests := []struct {
		name         string
		sentinelInfo map[string]map[string]string
		wantErr      error
		roleErr      error
		want         string
	}{
		{
			// Right after a failover: the promoted pod has no replica yet and
			// the old master still has one; Sentinel already names the new one.
			name: "a quorum names the freshly promoted master",
			sentinelInfo: map[string]map[string]string{
				"10.0.1.10": sentinelMonitoringAddress("10.0.0.10:6379"),
				"10.0.1.11": sentinelMonitoringAddress(podHostname("default", "example-replication-0")),
				"10.0.1.12": sentinelMonitoringAddress("10.0.0.12:6379"),
			},
			want: "example-replication-0",
		},
		{
			name: "no quorum names a master", wantErr: ErrSentinelUnconverged,
			sentinelInfo: map[string]map[string]string{
				"10.0.1.10": sentinelMonitoringAddress("10.0.0.10:6379"),
				"10.0.1.11": sentinelMonitoringAddress("10.0.0.12:6379"),
			},
		},
		{
			name: "a reachable replica permits fallback",
			sentinelInfo: map[string]map[string]string{
				"10.0.1.10": sentinelMonitoringAddress("10.0.0.11:6379"),
				"10.0.1.11": sentinelMonitoringAddress("10.0.0.11:6379"),
				"10.0.1.12": sentinelMonitoringAddress("10.0.0.11:6379"),
			},
		},
		{
			name: "elected master role probe times out", wantErr: ErrElectedMasterUnverified, roleErr: context.DeadlineExceeded,
			sentinelInfo: map[string]map[string]string{"10.0.1.10": sentinelMonitoringAddress("10.0.0.10"), "10.0.1.11": sentinelMonitoringAddress("10.0.0.10")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rs, rr, objects := newSentinelFixture("10.0.1.10", "10.0.1.11", "10.0.1.12")
			_, replicationObjects := newReplicationFixture("10.0.0.10", "10.0.0.11", "10.0.0.12")
			objects = append(objects, replicationObjects...)
			redisClient := &fakeRedisClient{
				isMasterByHost:       map[string]bool{"10.0.0.10": true, "10.0.0.12": true},
				replicasByHost:       map[string]int{"10.0.0.12": 1},
				errByHost:            map[string]error{"10.0.0.10": tt.roleErr},
				sentinelMasterByHost: tt.sentinelInfo,
			}
			c := &checker{redis: redisClient, k8s: k8sfake.NewSimpleClientset(objects...)}

			master, err := c.GetSentinelElectedMaster(context.Background(), rs, rr)

			require.ErrorIs(t, err, tt.wantErr)
			if tt.roleErr != nil {
				require.ErrorIs(t, err, tt.roleErr)
			}
			assert.Equal(t, tt.want, master.Name)
		})
	}
}

// Only the Sentinel that leads a failover reports failover_in_progress.
func TestSentinelFailoverInProgress(t *testing.T) {
	tests := map[string]struct {
		flags map[string]string
		err   map[string]error
		want  bool
	}{
		"the leader reports the failover": {
			flags: map[string]string{"10.0.1.10": "master", "10.0.1.11": "master,failover_in_progress", "10.0.1.12": "master"},
			want:  true,
		},
		"no failover": {
			flags: map[string]string{"10.0.1.10": "master", "10.0.1.11": "master", "10.0.1.12": "master,s_down"},
		},
		"unreachable sentinels are skipped": {
			flags: map[string]string{"10.0.1.12": "master,failover_in_progress"},
			err:   map[string]error{"10.0.1.10": errors.New("dial tcp: i/o timeout"), "10.0.1.11": errors.New("dial tcp: i/o timeout")},
			want:  true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			rs, _, objects := newSentinelFixture("10.0.1.10", "10.0.1.11", "10.0.1.12")
			c := &checker{
				k8s:   k8sfake.NewSimpleClientset(objects...),
				redis: &fakeRedisClient{sentinelFlagsByHost: tt.flags, errByHost: tt.err},
			}

			voters, err := StandaloneSentinelVoters(context.Background(), c.k8s, rs)
			require.NoError(t, err)
			obs, err := ObserveSentinels(context.Background(), c.redis, voters, nil, false)

			require.NoError(t, err)
			assert.Equal(t, tt.want, obs.FailoverInProgress)
		})
	}
}

func TestStandaloneSentinelInvalidTLSNeverConnects(t *testing.T) {
	for _, name := range []string{"", "missing", "invalid"} {
		t.Run("secret_"+name, func(t *testing.T) {
			rs, rr, objects := newSentinelFixture("10.0.1.10")
			rs.Spec.TLS = &commonapi.TLSConfig{Secret: corev1.SecretVolumeSource{SecretName: name}}
			rs.Spec.KubernetesConfig.ExistingPasswordSecret = &commonapi.ExistingPasswordSecret{Name: ptr.To("password"), Key: ptr.To("key")}
			objects = append(objects, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "invalid", Namespace: "default"}},
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "password", Namespace: "default"}, Data: map[string][]byte{"key": []byte("secret\n")}})
			client := &fakeRedisClient{}
			k8s := k8sfake.NewSimpleClientset(objects...)
			c := &checker{k8s: k8s, redis: client}
			h := &healer{k8s: k8s, redis: client}
			ctx := context.Background()
			_, err := c.GetSentinelElectedMaster(ctx, rs, rr)
			require.ErrorIs(t, err, ErrSentinelLookup)
			master := corev1.Pod{Status: corev1.PodStatus{PodIP: "10.0.0.10"}}
			_, _, err = c.SentinelsMonitoring(ctx, rs, master)
			require.Error(t, err)
			require.Error(t, h.SentinelMonitor(ctx, rs, master))
			require.Error(t, h.SentinelSet(ctx, rs, "10.0.0.10"))
			require.Error(t, h.SentinelReset(ctx, rs, rr))
			assert.Empty(t, client.connectHosts)
		})
	}
}

func TestForeignPodsCannotVoteOrBeElected(t *testing.T) {
	rs, rr, sentinels := newSentinelFixture("10.0.1.10", "10.0.1.11", "10.0.1.12")
	_, candidates := newReplicationFixture("10.0.0.10")
	sts := sentinels[0].(*appsv1.StatefulSet)
	sts.UID = "sentinel"
	for _, obj := range sentinels[1:] {
		obj.(*corev1.Pod).OwnerReferences = []metav1.OwnerReference{{Controller: ptr.To(true), UID: sts.UID}}
	}
	sentinels[3].(*corev1.Pod).OwnerReferences[0].UID = "foreign"
	candidates[1].(*corev1.Pod).OwnerReferences = []metav1.OwnerReference{{Controller: ptr.To(true), UID: "foreign"}}
	client := &fakeRedisClient{sentinelMasterByHost: map[string]map[string]string{
		"10.0.1.10": sentinelMonitoringAddress("10.0.0.10"), "10.0.1.11": sentinelMonitoringAddress("10.0.0.10"),
	}}
	c := &checker{k8s: k8sfake.NewSimpleClientset(append(sentinels, candidates...)...), redis: client}
	rs.Spec.Size = ptr.To(int32(2))
	_, err := c.GetSentinelElectedMaster(context.Background(), rs, rr)
	require.ErrorIs(t, err, ErrElectedMasterUnverified)
	assert.ElementsMatch(t, []string{"10.0.1.10", "10.0.1.11"}, client.connectHosts)
}

func TestSentinelMasterHost(t *testing.T) {
	for raw, want := range map[string]string{
		"10.0.0.11": "10.0.0.11", "10.0.0.11:6379": "10.0.0.11",
		"fd00::11": "fd00::11", "[fd00::11]": "fd00::11", "[fd00::11]:6379": "fd00::11",
		"redis.headless:6379": "redis.headless", "redis.headless": "redis.headless",
	} {
		assert.Equal(t, want, addressHost(raw), raw)
	}
}

func TestElectedMasterWaitsForUnreachableLeader(t *testing.T) {
	rs, rr, objects := newSentinelFixture("10.0.1.10", "10.0.1.11", "10.0.1.12")
	_, candidates := newReplicationFixture("10.0.0.10")
	objects = append(objects, candidates...)
	client := &fakeRedisClient{
		errByHost: map[string]error{"10.0.1.12": errors.New("dial timeout")},
		sentinelMasterByHost: map[string]map[string]string{
			"10.0.1.10": sentinelMonitoringAddress("10.0.0.10"), "10.0.1.11": sentinelMonitoringAddress("10.0.0.10"),
		},
	}
	c := &checker{k8s: k8sfake.NewSimpleClientset(objects...), redis: client}
	_, err := c.GetSentinelElectedMaster(context.Background(), rs, rr)
	require.ErrorIs(t, err, ErrSentinelUnconverged)
	require.Len(t, client.connectHosts, 3)
}

func TestVerifyElectedMasterMatchesExpandedPodIPv6(t *testing.T) {
	const podIP = "fd00:0000:0000:0000:0000:0000:0000:0011"
	rs, rr, objects := newSentinelFixture("10.0.1.10")
	_, replication := newReplicationFixture(podIP)
	c := &checker{
		k8s: k8sfake.NewSimpleClientset(append(objects, replication...)...),
		redis: &fakeRedisClient{
			isMasterByHost:       map[string]bool{podIP: true},
			sentinelMasterByHost: map[string]map[string]string{"10.0.1.10": sentinelMonitoringAddress("fd00::11")},
		},
	}
	master, err := c.GetSentinelElectedMaster(context.Background(), rs, rr)
	require.NoError(t, err)
	require.Equal(t, "example-replication-0", master.Name)
}

func TestRetiredSentinelAddressRequiresCompleteRedisRoles(t *testing.T) {
	for _, tc := range []struct {
		name         string
		size         int32
		ready        bool
		secondMaster bool
		probeErr     error
	}{
		{name: "missing pod", size: 3, ready: true},
		{name: "unready pod", size: 2},
		{name: "two masters", size: 2, ready: true, secondMaster: true},
		{name: "role probe failed", size: 2, ready: true, probeErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rs, _, sentinels := newSentinelFixture("10.0.1.10")
			rr, redisPods := newReplicationFixture("10.0.0.11", "10.0.0.12")
			rr.Spec.Size = &tc.size
			if !tc.ready {
				redisPods[2].(*corev1.Pod).Status.Conditions[0].Status = corev1.ConditionFalse
			}
			c := &checker{
				k8s: k8sfake.NewSimpleClientset(append(sentinels, redisPods...)...),
				redis: &fakeRedisClient{
					sentinelMasterByHost: map[string]map[string]string{"10.0.1.10": sentinelMonitoringAddress("10.0.0.9")},
					isMasterByHost:       map[string]bool{"10.0.0.11": true, "10.0.0.12": tc.secondMaster},
					errByHost:            map[string]error{"10.0.0.12": tc.probeErr},
				},
			}
			_, err := c.GetSentinelElectedMaster(context.Background(), rs, rr)
			require.ErrorIs(t, err, ErrElectedMasterUnverified)
		})
	}
}

func TestStandaloneSentinelVotersTrimPassword(t *testing.T) {
	rs, _, objects := newSentinelFixture("10.0.1.10")
	rs.Spec.KubernetesConfig.ExistingPasswordSecret = &commonapi.ExistingPasswordSecret{Name: ptr.To("auth"), Key: ptr.To("pass")}
	objects = append(objects, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "auth", Namespace: rs.Namespace}, Data: map[string][]byte{"pass": []byte("secret\n")}})
	voters, err := StandaloneSentinelVoters(context.Background(), k8sfake.NewSimpleClientset(objects...), rs)
	require.NoError(t, err)
	require.Equal(t, "secret", voters.Password)
}

func sentinelTLSSecret(t *testing.T, ns string) *corev1.Secret {
	t.Helper()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "tls", Namespace: ns}, Data: map[string][]byte{}}
	for _, key := range []string{"ca.crt", "tls.crt", "tls.key"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "tests", "testdata", "secrets", key))
		require.NoError(t, err)
		secret.Data[key] = data
	}
	return secret
}

func TestSentinelsMonitoringMatchesMasterPod(t *testing.T) {
	rs, _, objects := newSentinelFixture("10.0.1.10", "10.0.1.11", "10.0.1.12", "10.0.1.13", "10.0.1.14")
	unready := objects[2].(*corev1.Pod)
	unready.Status.Conditions = nil
	objects[5].(*corev1.Pod).DeletionTimestamp = ptr.To(metav1.Now())
	rs.Spec.TLS = &commonapi.TLSConfig{Secret: corev1.SecretVolumeSource{SecretName: "tls"}}
	objects = append(objects, sentinelTLSSecret(t, rs.Namespace))
	master := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "redis-0"}, Status: corev1.PodStatus{
		PodIP: "10.0.0.10", PodIPs: []corev1.PodIP{{IP: "fd00::10"}},
	}}
	host := func(i int) string { return podHostname(rs.Namespace, objects[i].(*corev1.Pod).Name) }
	client := &fakeRedisClient{sentinelMasterByHost: map[string]map[string]string{
		host(1):              {"ip": "::ffff:10.0.0.10"},
		unready.Status.PodIP: sentinelMonitoringAddress(strings.ToUpper(podHostname(rs.Namespace, master.Name)) + "."),
		host(3):              sentinelMonitoringAddress("fd00:0:0:0:0:0:0:10"),
		host(4):              {"ip": master.Status.PodIP, "port": "6380"},
		host(5):              sentinelMonitoringAddress(master.Status.PodIP),
	}}
	c := &checker{k8s: k8sfake.NewSimpleClientset(objects...), redis: client}
	configured, expected, err := c.SentinelsMonitoring(context.Background(), rs, master)
	require.NoError(t, err)
	assert.Equal(t, 3, configured)
	assert.Equal(t, 5, expected)
	require.Equal(t, []string{host(1), unready.Status.PodIP, host(3), host(4)}, client.connectHosts)
	require.NotNil(t, client.connections[1].TLSConfig)
	assert.Equal(t, host(2), client.connections[1].TLSConfig.ServerName)
}

func TestObserveStandaloneSentinelFailoverBeforeReadiness(t *testing.T) {
	rs, _, objects := newSentinelFixture("10.0.1.10", "10.0.1.11")
	objects[1].(*corev1.Pod).Status.Conditions = nil
	objects[2].(*corev1.Pod).DeletionTimestamp = ptr.To(metav1.Now())
	rs.Spec.TLS = &commonapi.TLSConfig{Secret: corev1.SecretVolumeSource{SecretName: "tls"}}
	objects = append(objects, sentinelTLSSecret(t, rs.Namespace))
	ctx := context.Background()
	voters, err := StandaloneSentinelVoters(ctx, k8sfake.NewSimpleClientset(objects...), rs)
	require.NoError(t, err)
	voters.Pods[0].Namespace = ""
	report := sentinelMonitoringAddress("10.0.0.10")
	report["flags"] = "master,failover_in_progress"
	client := &fakeRedisClient{sentinelMasterByHost: map[string]map[string]string{"10.0.1.10": report}}
	for _, serverName := range []string{"", "configured.example"} {
		voters.TLS.ServerName = serverName
		obs, err := ObserveSentinels(ctx, client, voters, nil, false)
		require.NoError(t, err)
		assert.True(t, obs.FailoverInProgress)
		assert.True(t, obs.Incomplete)
		require.Len(t, client.connections, 1)
		conn := client.connections[0]
		assert.Equal(t, "10.0.1.10", conn.Host)
		require.NotSame(t, voters.TLS, conn.TLSConfig)
		assert.Equal(t, serverName, voters.TLS.ServerName)
		want := serverName
		if want == "" {
			want = podHostname(rs.Namespace, voters.Pods[0].Name)
		}
		assert.Equal(t, want, conn.TLSConfig.ServerName)
		client.connections = nil
	}
}
