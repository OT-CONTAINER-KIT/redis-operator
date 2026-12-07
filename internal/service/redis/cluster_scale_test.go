package redis

import (
	"errors"
	"strings"
	"testing"

	"github.com/go-redis/redismock/v9"
	"github.com/stretchr/testify/require"
)

const isolatedMaster = "fresh :6379@16379 myself,master - 0 0 0 connected"

func TestRetainedSlotCoverage(t *testing.T) {
	rows := [][]string{
		strings.Fields("a addr myself,master - 0 0 0 connected 0-8099 8100"),
		strings.Fields("b addr master - 0 0 1 connected 8101-16383"),
		strings.Fields("c addr slave,fail a 0 0 2 disconnected"),
	}
	nodes, err := ParseClusterNodes(rows)
	require.NoError(t, err)
	count, err := nodes[0].OwnedSlotCount()
	require.NoError(t, err)
	require.Equal(t, 8101, count)
	self, err := SelfClusterNode(nodes)
	require.NoError(t, err)
	require.Equal(t, "a", self.ID)
	excluded := map[string]bool{"c": true}
	require.NoError(t, VerifyRetainedClusterCoverage(nodes, excluded))
	require.Error(t, VerifyRetainedClusterCoverage(nodes, nil))
	nodes[2].SlotTokens = []string{"[2-<-a]"}
	require.ErrorContains(t, VerifyRetainedClusterCoverage(nodes, excluded), "open slots")
	nodes[2].SlotTokens = nil
	nodes[1].SlotTokens = []string{"8100-16382"}
	require.ErrorContains(t, VerifyRetainedClusterCoverage(nodes, excluded), "multiple owners")
	nodes[1].SlotTokens = []string{"8102-16383"}
	require.ErrorContains(t, VerifyRetainedClusterCoverage(nodes, excluded), "no retained owner")
}

func TestOwnedSlotTokens(t *testing.T) {
	n := ClusterNode{SlotTokens: []string{"0", "5-10", "[1-<-id]", "[2->-id]"}}
	count, err := n.OwnedSlotCount()
	require.NoError(t, err)
	require.Equal(t, 7, count)
	for _, token := range []string{"16384", "-1", "5-2", "slot"} {
		n.SlotTokens = []string{token}
		_, err := n.OwnedSlotCount()
		require.Error(t, err)
	}
}

func expectCleanNode(mock redismock.ClientMock) {
	mock.ExpectClusterNodes().SetVal(isolatedMaster)
	mock.ExpectInfo("keyspace").SetVal("# Keyspace\r\n")
}

func TestResetRetiredReplicaChecksIsolationBeforeAndAfterFlush(t *testing.T) {
	db, mock := redismock.NewClientMock()
	mock.ExpectClusterNodes().SetVal("old addr myself,slave a 0 0 1 connected")
	mock.ExpectClusterResetHard().SetVal("OK")
	expectCleanNode(mock)
	mock.ExpectFlushAll().SetVal("OK")
	expectCleanNode(mock)
	require.NoError(t, ResetAndFlushRetiredNode(t.Context(), db, true))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestResetRefusesChangedRoleOrData(t *testing.T) {
	for _, tt := range []struct {
		name, entry   string
		expectReplica bool
		keys          string
		want          string
	}{
		{"promoted", "old addr myself,master - 0 0 1 connected", true, "", "unexpected role"},
		{"owns slots", "old addr myself,master - 0 0 1 connected 42", false, "", "still has slots"},
		{"master holds keys", isolatedMaster, false, "db0:keys=1,expires=0", "still has 1 keys"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db, mock := redismock.NewClientMock()
			mock.ExpectClusterNodes().SetVal(tt.entry)
			if tt.keys != "" {
				mock.ExpectInfo("keyspace").SetVal(tt.keys)
			}
			require.ErrorContains(t, ResetAndFlushRetiredNode(t.Context(), db, tt.expectReplica), tt.want)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestResetFailureNeverFlushes(t *testing.T) {
	db, mock := redismock.NewClientMock()
	mock.ExpectClusterNodes().SetVal("old addr myself,slave a 0 0 1 connected")
	refusal := errors.New("ERR CLUSTER RESET can't be called with master nodes containing keys")
	mock.ExpectClusterResetHard().SetErr(refusal)
	require.ErrorIs(t, ResetAndFlushRetiredNode(t.Context(), db, true), refusal)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestFlushRefusesDirtyIsolatedMaster(t *testing.T) {
	db, mock := redismock.NewClientMock()
	mock.ExpectClusterNodes().SetVal(isolatedMaster)
	mock.ExpectInfo("keyspace").SetVal("db0:keys=1,expires=0")
	require.ErrorContains(t, FlushCleanIsolatedClusterNode(t.Context(), db), "zero keys")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestClusterForgetOnlyIgnoresUnknownNode(t *testing.T) {
	db, mock := redismock.NewClientMock()
	mock.ExpectClusterForget("old").SetErr(errors.New("ERR UNKNOWN NODE old"))
	require.NoError(t, ClusterForget(t.Context(), db, "old"))
	denied := errors.New("NOPERM")
	mock.ExpectClusterForget("old").SetErr(denied)
	require.ErrorIs(t, ClusterForget(t.Context(), db, "old"), denied)
	require.NoError(t, mock.ExpectationsWereMet())
}
