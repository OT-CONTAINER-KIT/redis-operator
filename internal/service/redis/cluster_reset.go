package redis

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	rediscli "github.com/redis/go-redis/v9"
)

// ResetIsolatedClusterMaster resets a slotless master that knows only itself.
// Redis refuses the reset if the master holds keys. A replica would discard them.
func ResetIsolatedClusterMaster(ctx context.Context, client *rediscli.Client) error {
	topology, err := client.ClusterNodes(ctx).Result()
	if err != nil {
		return fmt.Errorf("checking topology before CLUSTER RESET: %w", err)
	}
	const nodeFieldsWithoutSlots = 8
	fields := strings.Fields(topology)
	if len(fields) != nodeFieldsWithoutSlots {
		return errors.New("refusing CLUSTER RESET: expected an isolated master without assigned slots")
	}
	flags := strings.Split(fields[2], ",")
	if !slices.Contains(flags, "myself") || !slices.Contains(flags, "master") || fields[3] != "-" || fields[7] != "connected" {
		return fmt.Errorf("refusing CLUSTER RESET: expected a connected master, got %s", fields[2])
	}
	return client.Do(ctx, "cluster", "reset").Err()
}
