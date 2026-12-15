package redis

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

// joiningSentinelFixture is a three-Sentinel RedisSentinel of which only the
// first two pods exist, as during an OrderedReady StatefulSet start: the next
// pod is created only once the previous one is Ready.
func joiningSentinelFixture(t *testing.T) (*checker, *fakeRedisClient, func() (corev1.Pod, error)) {
	t.Helper()
	rs, _, sentinels := newSentinelFixture("10.0.1.10", "10.0.1.11")
	rs.Spec.Size = ptr.To(int32(3))
	rr, redisPods := newReplicationFixture("10.0.0.10", "10.0.0.11", "10.0.0.12")
	client := &fakeRedisClient{
		isMasterByHost: map[string]bool{"10.0.0.10": true},
		sentinelMasterByHost: map[string]map[string]string{
			"10.0.1.10": sentinelMonitoringAddress("10.0.0.10"),
			"10.0.1.11": sentinelMonitoringAddress("0.0.0.0"),
		},
		errByHost: map[string]error{},
	}
	c := &checker{k8s: k8sfake.NewSimpleClientset(append(append([]runtime.Object{}, sentinels...), redisPods...)...), redis: client}
	return c, client, func() (corev1.Pod, error) { return c.GetSentinelElectedMaster(context.Background(), rs, rr) }
}

func TestUninitializedSentinelJoinsWhileLaterPodsAreMissing(t *testing.T) {
	_, _, elect := joiningSentinelFixture(t)

	master, err := elect()

	require.NoError(t, err)
	assert.Equal(t, "example-replication-0", master.Name)
}

func TestJoiningSentinelRequiresASoleMaster(t *testing.T) {
	_, client, elect := joiningSentinelFixture(t)
	client.isMasterByHost["10.0.0.12"] = true

	_, err := elect()

	require.ErrorIs(t, err, ErrElectedMasterUnverified)
}

func TestJoiningSentinelRequiresKnownRedisRoles(t *testing.T) {
	_, client, elect := joiningSentinelFixture(t)
	client.errByHost["10.0.0.11"] = context.DeadlineExceeded

	_, err := elect()

	require.ErrorIs(t, err, ErrElectedMasterUnverified)
}

func TestJoiningSentinelRequiresTheMonitoredPodToBeMaster(t *testing.T) {
	_, client, elect := joiningSentinelFixture(t)
	client.isMasterByHost["10.0.0.10"] = false

	_, err := elect()

	require.ErrorIs(t, err, ErrElectedMasterUnverified)
}

func TestJoiningSentinelWaitsWhileAFailoverIsInProgress(t *testing.T) {
	_, client, elect := joiningSentinelFixture(t)
	client.sentinelMasterByHost["10.0.1.10"]["failover-state"] = "wait_promotion"
	client.sentinelMasterByHost["10.0.1.10"]["flags"] = "master,failover_in_progress"

	_, err := elect()

	require.ErrorIs(t, err, ErrSentinelUnconverged)
}

func TestJoiningSentinelWaitsForAnUnreachableSentinel(t *testing.T) {
	_, client, elect := joiningSentinelFixture(t)
	client.errByHost["10.0.1.11"] = errors.New("dial timeout")

	_, err := elect()

	require.ErrorIs(t, err, ErrSentinelUnconverged)
}

func TestJoiningSentinelWaitsWhenConfiguredSentinelsDisagree(t *testing.T) {
	rs, _, sentinels := newSentinelFixture("10.0.1.10", "10.0.1.11", "10.0.1.12")
	rs.Spec.Size = ptr.To(int32(4))
	rr, redisPods := newReplicationFixture("10.0.0.10", "10.0.0.11", "10.0.0.12")
	client := &fakeRedisClient{
		isMasterByHost: map[string]bool{"10.0.0.10": true},
		sentinelMasterByHost: map[string]map[string]string{
			"10.0.1.10": sentinelMonitoringAddress("10.0.0.10"),
			"10.0.1.11": sentinelMonitoringAddress("10.0.0.11"),
			"10.0.1.12": sentinelMonitoringAddress("0.0.0.0"),
		},
	}
	c := &checker{k8s: k8sfake.NewSimpleClientset(append(append([]runtime.Object{}, sentinels...), redisPods...)...), redis: client}

	_, err := c.GetSentinelElectedMaster(context.Background(), rs, rr)

	require.ErrorIs(t, err, ErrSentinelUnconverged)
}

// TestUninitializedSentinelJoinsWhenConfiguredSentinelsReachQuorum covers a
// scale-up from 3 to 5 Sentinels: the 3 configured Sentinels already reach the
// quorum, sentinel-3 is unconfigured and sentinel-4 is created only once
// sentinel-3 is Ready.
func TestUninitializedSentinelJoinsWhenConfiguredSentinelsReachQuorum(t *testing.T) {
	rs, _, sentinels := newSentinelFixture("10.0.1.10", "10.0.1.11", "10.0.1.12", "10.0.1.13")
	rs.Spec.Size = ptr.To(int32(5))
	rr, redisPods := newReplicationFixture("10.0.0.10", "10.0.0.11", "10.0.0.12")
	client := &fakeRedisClient{
		isMasterByHost: map[string]bool{"10.0.0.10": true},
		sentinelMasterByHost: map[string]map[string]string{
			"10.0.1.10": sentinelMonitoringAddress("10.0.0.10"),
			"10.0.1.11": sentinelMonitoringAddress("10.0.0.10"),
			"10.0.1.12": sentinelMonitoringAddress("10.0.0.10"),
			"10.0.1.13": sentinelMonitoringAddress("0.0.0.0"),
		},
		errByHost: map[string]error{},
	}
	c := &checker{k8s: k8sfake.NewSimpleClientset(append(append([]runtime.Object{}, sentinels...), redisPods...)...), redis: client}

	master, err := c.GetSentinelElectedMaster(context.Background(), rs, rr)

	require.NoError(t, err)
	assert.Equal(t, "example-replication-0", master.Name)
}
