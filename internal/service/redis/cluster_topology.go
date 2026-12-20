package redis

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"strconv"
	"strings"

	rediscli "github.com/redis/go-redis/v9"
)

const totalClusterSlots = 16384

// ErrClusterUnhealthy reports that Redis returned an unhealthy cluster state or incomplete slot coverage.
var ErrClusterUnhealthy = errors.New("redis cluster unhealthy")

// ClusterNodes reads the CLUSTER NODES table, including failed and disconnected peers.
func ClusterNodes(ctx context.Context, client *rediscli.Client) ([][]string, error) {
	output, err := client.ClusterNodes(ctx).Result()
	if err != nil {
		return nil, err
	}
	reader := csv.NewReader(strings.NewReader(output))
	reader.Comma = ' '
	reader.FieldsPerRecord = -1
	nodes, err := reader.ReadAll()
	if err != nil {
		return nil, err
	}
	for _, node := range nodes {
		if len(node) < 8 {
			return nil, fmt.Errorf("invalid CLUSTER NODES entry: expected at least 8 fields, got %d", len(node))
		}
	}
	return nodes, nil
}

// ParseClusterInfo returns the fields of a CLUSTER INFO reply.
func ParseClusterInfo(info string) map[string]string {
	fields := make(map[string]string)
	for line := range strings.SplitSeq(info, "\n") {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), ":"); ok {
			fields[key] = strings.TrimSpace(value)
		}
	}
	return fields
}

// HasClusterTopology checks for remembered peers or assigned slots on one Redis node.
func HasClusterTopology(ctx context.Context, client *rediscli.Client) (bool, error) {
	nodes, nodesErr := ClusterNodes(ctx, client)
	if len(nodes) > 1 {
		return true, nil
	}
	info, err := client.ClusterInfo(ctx).Result()
	if err != nil {
		return false, err
	}
	slots, err := strconv.ParseUint(ParseClusterInfo(info)["cluster_slots_assigned"], 10, 64)
	if err != nil {
		return false, fmt.Errorf("invalid cluster_slots_assigned: %w", err)
	}
	if slots > 0 {
		return true, nil
	}
	return false, nodesErr
}

// CheckClusterState reports an error until this node can serve cluster traffic.
func CheckClusterState(ctx context.Context, client *rediscli.Client) error {
	info, err := client.ClusterInfo(ctx).Result()
	if err != nil {
		return err
	}
	if state := ParseClusterInfo(info)["cluster_state"]; state != "ok" {
		return fmt.Errorf("cluster_state is %q", state)
	}
	return nil
}

// CheckClusterHealth reads CLUSTER INFO and wraps ErrClusterUnhealthy when Redis
// reports an unhealthy cluster state or incomplete slot coverage. Transport and
// parse failures are returned unwrapped so callers can distinguish observation
// errors from confirmed degradation.
func CheckClusterHealth(ctx context.Context, client *rediscli.Client) error {
	info, err := client.ClusterInfo(ctx).Result()
	if err != nil {
		return err
	}
	fields := ParseClusterInfo(info)
	state, ok := fields["cluster_state"]
	if !ok || state == "" {
		return errors.New("missing cluster_state in CLUSTER INFO")
	}
	if state != "ok" {
		return fmt.Errorf("%w: cluster_state is %q", ErrClusterUnhealthy, state)
	}
	for _, check := range []struct {
		key  string
		want int
	}{
		{key: "cluster_slots_assigned", want: totalClusterSlots},
		{key: "cluster_slots_ok", want: totalClusterSlots},
		{key: "cluster_slots_fail", want: 0},
	} {
		val, err := parseClusterInfoInt(fields, check.key)
		if err != nil {
			return err
		}
		if val != check.want {
			return fmt.Errorf("%w: %s is %d", ErrClusterUnhealthy, check.key, val)
		}
	}
	return nil
}

func parseClusterInfoInt(fields map[string]string, key string) (int, error) {
	raw, ok := fields[key]
	if !ok || raw == "" {
		return 0, fmt.Errorf("missing %s in CLUSTER INFO", key)
	}
	val, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s in CLUSTER INFO: %w", key, err)
	}
	return val, nil
}
