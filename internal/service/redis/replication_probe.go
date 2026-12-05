package redis

import (
	"context"

	rediscli "github.com/redis/go-redis/v9"
)

// ReplicationProbe reads Redis and Sentinel state without changing replication.
type ReplicationProbe struct{}

// SentinelMaster returns nil only when the Sentinel does not monitor the group.
func (ReplicationProbe) SentinelMaster(ctx context.Context, conn ConnectionInfo, group string) (map[string]string, error) {
	client := (&service{connectionInfo: &conn}).createClient()
	defer client.Close()
	return sentinelMaster(ctx, client, group)
}

// sentinelMaster returns the fields of SENTINEL MASTER, or nil when the
// Sentinel does not monitor group.
func sentinelMaster(ctx context.Context, client *rediscli.Client, group string) (map[string]string, error) {
	cmd := rediscli.NewMapStringStringCmd(ctx, "SENTINEL", "MASTER", group)
	if err := client.Process(ctx, cmd); err != nil {
		if rediscli.HasErrorPrefix(err, "No such master") {
			return nil, nil
		}
		return nil, err
	}
	return cmd.Result()
}

// ReplicationInfo returns the fields of INFO replication.
func (ReplicationProbe) ReplicationInfo(ctx context.Context, conn ConnectionInfo) (map[string]string, error) {
	client := (&service{connectionInfo: &conn}).createClient()
	defer client.Close()
	info, err := client.InfoMap(ctx, "replication").Result()
	return info["Replication"], err
}
