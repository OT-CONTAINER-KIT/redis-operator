package redis

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testSentinelService(t *testing.T, replies ...string) (Service, *fakeSentinelServer) {
	t.Helper()
	srv := startFakeSentinelServer(t, replies...)
	host, port, err := net.SplitHostPort(srv.addr)
	require.NoError(t, err)
	return NewClient().Connect(&ConnectionInfo{Host: host, Port: port}), srv
}

func TestSentinelMasterParsesARESP2Reply(t *testing.T) {
	svc, srv := testSentinelService(t,
		"*10\r\n$4\r\nname\r\n$8\r\nmymaster\r\n$2\r\nip\r\n$9\r\n10.0.0.10\r\n$4\r\nport\r\n$4\r\n6379\r\n$5\r\nflags\r\n$27\r\nmaster,failover_in_progress\r\n$10\r\nnum-slaves\r\n$1\r\n2\r\n",
	)

	fields, err := svc.SentinelMaster(context.Background(), "mymaster")

	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"name": "mymaster", "ip": "10.0.0.10", "port": "6379", "flags": "master,failover_in_progress", "num-slaves": "2",
	}, fields)
	assert.Equal(t, [][]string{{"SENTINEL", "MASTER", "mymaster"}}, srv.recordedCommands())
}

// go-redis v9 negotiates RESP3 by default, where SENTINEL MASTER is a map.
func TestSentinelMasterParsesARESP3Reply(t *testing.T) {
	svc, _ := testSentinelService(t,
		"%3\r\n$2\r\nip\r\n$9\r\n10.0.0.10\r\n$5\r\nflags\r\n$6\r\nmaster\r\n$19\r\nnum-other-sentinels\r\n:2\r\n",
	)

	fields, err := svc.SentinelMaster(context.Background(), "mymaster")

	require.NoError(t, err)
	assert.Equal(t, map[string]string{"ip": "10.0.0.10", "flags": "master", "num-other-sentinels": "2"}, fields)
}

func TestSentinelMasterRejectsAnOddTrailingField(t *testing.T) {
	svc, _ := testSentinelService(t, "*3\r\n$2\r\nip\r\n$9\r\n10.0.0.10\r\n$5\r\nflags\r\n")

	_, err := svc.SentinelMaster(context.Background(), "mymaster")

	require.Error(t, err)
}

// A Sentinel that does not monitor the group yet (fresh pod) is not an error:
// it simply has nothing to report.
func TestSentinelMasterReturnsNothingForAnUnknownGroup(t *testing.T) {
	svc, _ := testSentinelService(t, "-ERR No such master with that name\r\n")

	fields, err := svc.SentinelMaster(context.Background(), "mymaster")

	require.NoError(t, err)
	assert.Nil(t, fields)
}

func TestSentinelMasterReturnsOtherErrors(t *testing.T) {
	svc, _ := testSentinelService(t, "-NOAUTH Authentication required.\r\n")

	fields, err := svc.SentinelMaster(context.Background(), "mymaster")

	require.EqualError(t, err, "NOAUTH Authentication required.")
	assert.Nil(t, fields)
}

func TestSentinelMasterWithoutConnectionReturnsNothing(t *testing.T) {
	fields, err := NewService().SentinelMaster(context.Background(), "mymaster")

	require.NoError(t, err)
	assert.Nil(t, fields)
}

func TestSentinelFailoverInProgress(t *testing.T) {
	tests := []struct {
		flags string
		want  bool
	}{
		{flags: "master,failover_in_progress", want: true},
		{flags: "failover_in_progress", want: true},
		{flags: "master", want: false},
		{flags: "master,s_down,o_down", want: false},
		{flags: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.flags, func(t *testing.T) {
			assert.Equal(t, tt.want, SentinelFailoverInProgress(map[string]string{"flags": tt.flags}))
		})
	}
	assert.False(t, SentinelFailoverInProgress(nil))
}

func TestSentinelReplicasReadsRESP2AndRESP3(t *testing.T) {
	for _, tc := range []struct{ name, reply string }{
		{"RESP2", "*2\r\n*4\r\n+ip\r\n+Redis-0.Example.\r\n+port\r\n+6379\r\n*4\r\n+ip\r\n+2001:db8::1\r\n+port\r\n+6380\r\n"},
		{"RESP3", "*2\r\n%2\r\n+ip\r\n+Redis-0.Example.\r\n+port\r\n:6379\r\n%2\r\n+ip\r\n+2001:db8::1\r\n+port\r\n:6380\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, srv := testSentinelService(t, tc.reply)
			replicas, err := svc.SentinelReplicas(t.Context(), "mymaster")
			require.NoError(t, err)
			require.Equal(t, []string{"redis-0.example:6379", "[2001:db8::1]:6380"}, replicas)
			require.Equal(t, [][]string{{"SENTINEL", "REPLICAS", "mymaster"}}, srv.recordedCommands())
		})
	}
}

func TestSentinelReplicasDistinguishesEmptyFromFailedLookup(t *testing.T) {
	svc, _ := testSentinelService(t, "*0\r\n")
	replicas, err := svc.SentinelReplicas(t.Context(), "mymaster")
	require.NoError(t, err)
	require.Empty(t, replicas)
	for _, reply := range []string{
		"-ERR No such master with that name\r\n",
		"*1\r\n*3\r\n+ip\r\n+redis-0\r\n+port\r\n",
		"*1\r\n%1\r\n+ip\r\n+redis-0\r\n",
		"*1\r\n%1\r\n+port\r\n:6379\r\n",
	} {
		svc, _ := testSentinelService(t, reply)
		replicas, err := svc.SentinelReplicas(t.Context(), "mymaster")
		require.Error(t, err)
		require.Empty(t, replicas)
	}
}
