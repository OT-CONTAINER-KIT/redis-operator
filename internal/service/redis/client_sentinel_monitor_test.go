package redis

import (
	"context"
	"errors"
	"testing"

	"github.com/go-redis/redismock/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var monitoredMaster = &ConnectionInfo{Host: "10.0.0.10", Port: "6379", Password: "secret"}

func sentinelMasterReply(ip, port string) []interface{} {
	return []interface{}{"name", "mymaster", "ip", ip, "port", port, "flags", "master", "quorum", "2"}
}

func TestSentinelMonitorLeavesAMatchingMasterAlone(t *testing.T) {
	client, mock := redismock.NewClientMock()
	mock.ExpectDo("SENTINEL", "MASTER", "mymaster").SetVal(sentinelMasterReply("10.0.0.10", "6379"))

	require.NoError(t, sentinelMonitor(context.Background(), client, monitoredMaster, "mymaster", "2"))
	require.NoError(t, mock.ExpectationsWereMet())
}

// go-redis v9 negotiates RESP3, where SENTINEL MASTER replies with a map.
func TestSentinelMonitorReadsARESP3Reply(t *testing.T) {
	client, mock := redismock.NewClientMock()
	mock.ExpectDo("SENTINEL", "MASTER", "mymaster").SetVal(map[interface{}]interface{}{
		"name": "mymaster", "ip": "10.0.0.10", "port": "6379", "flags": "master",
	})

	require.NoError(t, sentinelMonitor(context.Background(), client, monitoredMaster, "mymaster", "2"))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSentinelMonitorRepointsASentinelMonitoringAnotherAddress(t *testing.T) {
	client, mock := redismock.NewClientMock()
	mock.ExpectDo("SENTINEL", "MASTER", "mymaster").SetVal(sentinelMasterReply("0.0.0.0", "6379"))
	mock.ExpectDo("SENTINEL", "REMOVE", "mymaster").SetVal("OK")
	mock.ExpectDo("SENTINEL", "MONITOR", "mymaster", "10.0.0.10", "6379", "2").SetVal("OK")
	mock.ExpectDo("SENTINEL", "SET", "mymaster", "auth-pass", "secret").SetVal("OK")

	require.NoError(t, sentinelMonitor(context.Background(), client, monitoredMaster, "mymaster", "2"))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSentinelMonitorAddsAnUnknownMaster(t *testing.T) {
	client, mock := redismock.NewClientMock()
	mock.ExpectDo("SENTINEL", "MASTER", "mymaster").SetErr(errors.New("ERR No such master with that name"))
	mock.ExpectDo("SENTINEL", "MONITOR", "mymaster", "10.0.0.10", "6379", "2").SetVal("OK")
	mock.ExpectDo("SENTINEL", "SET", "mymaster", "auth-pass", "secret").SetVal("OK")

	require.NoError(t, sentinelMonitor(context.Background(), client, monitoredMaster, "mymaster", "2"))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSentinelMonitorWithoutPasswordSkipsAuthPass(t *testing.T) {
	client, mock := redismock.NewClientMock()
	mock.ExpectDo("SENTINEL", "MASTER", "mymaster").SetErr(errors.New("ERR No such master with that name"))
	mock.ExpectDo("SENTINEL", "MONITOR", "mymaster", "10.0.0.10", "6379", "2").SetVal("OK")

	require.NoError(t, sentinelMonitor(context.Background(), client, &ConnectionInfo{Host: "10.0.0.10", Port: "6379"}, "mymaster", "2"))
	require.NoError(t, mock.ExpectationsWereMet())
}

// A Sentinel that cannot be asked may already monitor the group: sending
// SENTINEL MONITOR anyway fails with "Duplicate master name" on every retry.
func TestSentinelMonitorDoesNotMonitorWhenTheCheckFails(t *testing.T) {
	client, mock := redismock.NewClientMock()
	mock.ExpectDo("SENTINEL", "MASTER", "mymaster").SetErr(errors.New("i/o timeout"))

	err := sentinelMonitor(context.Background(), client, monitoredMaster, "mymaster", "2")

	require.ErrorContains(t, err, "i/o timeout")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSentinelMonitorReturnsMonitorErrors(t *testing.T) {
	client, mock := redismock.NewClientMock()
	mock.ExpectDo("SENTINEL", "MASTER", "mymaster").SetErr(errors.New("ERR No such master with that name"))
	mock.ExpectDo("SENTINEL", "MONITOR", "mymaster", "10.0.0.10", "6379", "2").SetErr(errors.New("ERR Invalid quorum"))

	require.ErrorContains(t, sentinelMonitor(context.Background(), client, monitoredMaster, "mymaster", "2"), "Invalid quorum")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSentinelMonitorWithoutConnectionDoesNothing(t *testing.T) {
	assert.NoError(t, NewClient().Connect(nil).SentinelMonitor(context.Background(), monitoredMaster, "mymaster", "2"))
}
