package redis

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	streamA = "4610737d8e8c75bfd5e22b2e90a32bc33df5290d"
	streamB = "2bafdb9a3eb49e3598c2c12aa113b43b555fe8ec"
)

func replicationFields(role, replID, offset, replID2, secondOffset, replicas string) map[string]string {
	return map[string]string{
		"role":               role,
		"master_replid":      replID,
		"master_repl_offset": offset,
		"master_replid2":     replID2,
		"second_repl_offset": secondOffset,
		"connected_slaves":   replicas,
	}
}

func TestParseReplicationState(t *testing.T) {
	state, err := ParseReplicationState(replicationFields("master", streamB, "111494", streamA, "111481", "2"))
	require.NoError(t, err)
	assert.Equal(t, ReplicationState{Role: "master", ReplID: streamB, Offset: 111494, ReplID2: streamA, SecondOffset: 111481, ConnectedReplicas: 2}, state)
	assert.True(t, state.IsMaster())
}

func TestParseReplicationStateRejectsIncompleteReplies(t *testing.T) {
	for field := range replicationFields("slave", streamA, "1", unsetReplicationID, "-1", "0") {
		if field == "master_replid2" {
			continue
		}
		t.Run("missing "+field, func(t *testing.T) {
			fields := replicationFields("slave", streamA, "1", unsetReplicationID, "-1", "0")
			delete(fields, field)
			_, err := ParseReplicationState(fields)
			assert.Error(t, err)
		})
	}
}

func TestReplicationStateCanContinueFrom(t *testing.T) {
	promoted := ReplicationState{Role: "master", ReplID: streamB, Offset: 500, ReplID2: streamA, SecondOffset: 401}
	for _, tc := range []struct {
		name    string
		replica ReplicationState
		master  ReplicationState
		want    bool
	}{
		{"same stream and behind", ReplicationState{ReplID: streamA, Offset: 300}, ReplicationState{ReplID: streamA, Offset: 400}, true},
		{"same stream and level", ReplicationState{ReplID: streamA, Offset: 400}, ReplicationState{ReplID: streamA, Offset: 400}, true},
		{"same stream but ahead", ReplicationState{ReplID: streamA, Offset: 401}, ReplicationState{ReplID: streamA, Offset: 400}, false},
		{"previous stream up to the promotion", ReplicationState{ReplID: streamA, Offset: 400}, promoted, true},
		{"previous stream past the promotion", ReplicationState{ReplID: streamA, Offset: 401}, promoted, false},
		{"unrelated stream", ReplicationState{ReplID: "ffff", Offset: 1}, promoted, false},
		{"unset previous stream never matches", ReplicationState{ReplID: unsetReplicationID, Offset: 0}, ReplicationState{ReplID: streamA, Offset: 400, ReplID2: unsetReplicationID, SecondOffset: 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.replica.CanContinueFrom(tc.master))
		})
	}
}

func TestReplicationStateNeverReplicated(t *testing.T) {
	restarted := ReplicationState{Role: "master", ReplID: streamA, ReplID2: unsetReplicationID, SecondOffset: -1}
	assert.True(t, restarted.NeverReplicated())

	for name, change := range map[string]func(*ReplicationState){
		"a replica":                         func(s *ReplicationState) { s.Role = "slave" },
		"flushed after feeding replicas":    func(s *ReplicationState) { s.Offset = 34497 },
		"a replica is attached":             func(s *ReplicationState) { s.ConnectedReplicas = 1 },
		"promoted from another stream":      func(s *ReplicationState) { s.ReplID2 = streamB },
		"restarted from a replicated dump":  func(s *ReplicationState) { s.SecondOffset = 1 },
		"promoted replica that synced once": func(s *ReplicationState) { s.Offset, s.ReplID2, s.SecondOffset = 14, streamB, 15 },
	} {
		t.Run(name, func(t *testing.T) {
			state := restarted
			change(&state)
			assert.False(t, state.NeverReplicated())
		})
	}
}

func promoteOnFakeServer(t *testing.T, reply string) ([][]string, error) {
	t.Helper()
	srv := startFakeSentinelServer(t, reply)
	host, port, err := net.SplitHostPort(srv.addr)
	require.NoError(t, err)

	err = ReplicationAdmin{}.PromoteToMaster(context.Background(), ConnectionInfo{Host: host, Port: port})
	return srv.recordedCommands(), err
}

func TestPromoteToMasterDetachesTheServerFromItsMaster(t *testing.T) {
	commands, err := promoteOnFakeServer(t, "+OK\r\n")
	require.NoError(t, err)
	require.Len(t, commands, 1)
	assert.Equal(t, "SLAVEOF NO ONE", strings.ToUpper(strings.Join(commands[0], " ")))
}

func TestPromoteToMasterReportsARefusal(t *testing.T) {
	_, err := promoteOnFakeServer(t, "-ERR unknown command\r\n")
	assert.ErrorContains(t, err, "unknown command")
}
