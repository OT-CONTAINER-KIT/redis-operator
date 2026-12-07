package redis

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

const unsetReplicationID = "0000000000000000000000000000000000000000"

// ReplicationState is the part of INFO replication that tells how the dataset
// of one Redis server relates to the replication stream of another.
type ReplicationState struct {
	Role              string
	ReplID            string
	Offset            int64
	ReplID2           string
	SecondOffset      int64
	ConnectedReplicas int
}

// ParseReplicationState reads the fields returned by ReplicationProbe.ReplicationInfo.
func ParseReplicationState(fields map[string]string) (ReplicationState, error) {
	state := ReplicationState{
		Role:    fields["role"],
		ReplID:  fields["master_replid"],
		ReplID2: fields["master_replid2"],
	}
	if state.Role == "" || state.ReplID == "" {
		return ReplicationState{}, fmt.Errorf("INFO replication reports no role or replication ID")
	}
	var err error
	if state.Offset, err = strconv.ParseInt(fields["master_repl_offset"], 10, 64); err != nil {
		return ReplicationState{}, fmt.Errorf("parse master_repl_offset: %w", err)
	}
	if state.SecondOffset, err = strconv.ParseInt(fields["second_repl_offset"], 10, 64); err != nil {
		return ReplicationState{}, fmt.Errorf("parse second_repl_offset: %w", err)
	}
	if state.ConnectedReplicas, err = strconv.Atoi(fields["connected_slaves"]); err != nil {
		return ReplicationState{}, fmt.Errorf("parse connected_slaves: %w", err)
	}
	return state, nil
}

func (s ReplicationState) IsMaster() bool {
	return s.Role == "master"
}

// CanContinueFrom reports whether master holds everything s holds, by the rule
// Redis applies to a partial resynchronization: s is on the stream of master
// and not ahead of it, or on the stream master was promoted from and not past
// the offset of that promotion. A replica like that loses nothing by attaching
// to master.
func (s ReplicationState) CanContinueFrom(master ReplicationState) bool {
	if strings.EqualFold(s.ReplID, master.ReplID) {
		return s.Offset <= master.Offset
	}
	return master.ReplID2 != unsetReplicationID && strings.EqualFold(s.ReplID, master.ReplID2) && s.Offset < master.SecondOffset
}

// NeverReplicated reports whether a master has neither fed a replica nor
// followed a master since its process started. Redis advances the offset once
// a replica has attached, or on every write with AOF enabled, and keeps it
// across FLUSHALL and across the replication ID change that follows
// repl-backlog-ttl, so such a master cannot be the origin of data held by
// other servers.
func (s ReplicationState) NeverReplicated() bool {
	return s.IsMaster() && s.Offset == 0 && s.ConnectedReplicas == 0 &&
		s.ReplID2 == unsetReplicationID && s.SecondOffset == -1
}

// ReplicationAdmin changes the replication role of a Redis server.
type ReplicationAdmin struct{}

// PromoteToMaster detaches the server from its master. It keeps its dataset
// and remembers the stream it followed, so its former peers can continue from it.
func (ReplicationAdmin) PromoteToMaster(ctx context.Context, conn ConnectionInfo) error {
	client := (&service{connectionInfo: &conn}).createClient()
	defer client.Close()
	return client.SlaveOf(ctx, "NO", "ONE").Err()
}
