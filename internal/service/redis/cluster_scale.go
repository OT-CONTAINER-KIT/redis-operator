package redis

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	rediscli "github.com/redis/go-redis/v9"
)

const clusterSlotCount = 16384

// ClusterNode is one row of CLUSTER NODES as seen by the queried node.
type ClusterNode struct {
	ID, Address         string
	Flags               []string
	MasterID, LinkState string
	SlotTokens          []string
}

func (n ClusterNode) HasFlag(flag string) bool { return slices.Contains(n.Flags, flag) }
func (n ClusterNode) IsSelf() bool             { return n.HasFlag("myself") }
func (n ClusterNode) IsMaster() bool           { return n.HasFlag("master") }
func (n ClusterNode) IsReplica() bool          { return n.HasFlag("slave") || n.HasFlag("replica") }
func (n ClusterNode) IsHealthy() bool {
	return !n.HasFlag("fail") && !n.HasFlag("fail?") && !n.HasFlag("handshake") && !n.HasFlag("noaddr") && n.LinkState == "connected"
}

func openSlot(token string) bool {
	return strings.Contains(token, "->-") || strings.Contains(token, "-<-")
}

func (n ClusterNode) HasOpenSlots() bool { return slices.ContainsFunc(n.SlotTokens, openSlot) }
func (n ClusterNode) HasSlots() bool {
	return slices.ContainsFunc(n.SlotTokens, func(token string) bool { return token != "" })
}

func slotRange(token string) (int, int, error) {
	first, last, found := strings.Cut(token, "-")
	if !found {
		last = first
	}
	start, err := strconv.Atoi(first)
	end, endErr := strconv.Atoi(last)
	if err != nil || endErr != nil || start < 0 || end < start || end >= clusterSlotCount {
		return 0, 0, fmt.Errorf("invalid cluster slot range %q", token)
	}
	return start, end, nil
}

func (n ClusterNode) ownedRanges(visit func(int, int) error) error {
	for _, token := range n.SlotTokens {
		if token == "" || openSlot(token) {
			continue
		}
		start, end, err := slotRange(token)
		if err != nil {
			return err
		}
		if err := visit(start, end); err != nil {
			return err
		}
	}
	return nil
}

func (n ClusterNode) OwnedSlotCount() (int, error) {
	count := 0
	err := n.ownedRanges(func(start, end int) error {
		count += end - start + 1
		return nil
	})
	return count, err
}

func ParseClusterNodes(rows [][]string) ([]ClusterNode, error) {
	nodes := make([]ClusterNode, 0, len(rows))
	for _, row := range rows {
		if len(row) < 8 || row[0] == "" {
			return nil, fmt.Errorf("invalid CLUSTER NODES row %q", row)
		}
		nodes = append(nodes, ClusterNode{ID: row[0], Address: row[1], Flags: strings.Split(row[2], ","), MasterID: row[3], LinkState: row[7], SlotTokens: row[8:]})
	}
	return nodes, nil
}

func ReadClusterNodes(ctx context.Context, client *rediscli.Client) ([]ClusterNode, error) {
	rows, err := ClusterNodes(ctx, client)
	if err != nil {
		return nil, err
	}
	return ParseClusterNodes(rows)
}

func SelfClusterNode(nodes []ClusterNode) (ClusterNode, error) {
	var self ClusterNode
	for _, node := range nodes {
		if !node.IsSelf() {
			continue
		}
		if self.ID != "" {
			return ClusterNode{}, errors.New("multiple myself rows in CLUSTER NODES")
		}
		self = node
	}
	if self.ID == "" {
		return ClusterNode{}, errors.New("missing myself row in CLUSTER NODES")
	}
	return self, nil
}

func ClusterKeyCount(ctx context.Context, client *rediscli.Client) (int64, error) {
	info, err := client.Info(ctx, "keyspace").Result()
	if err != nil {
		return 0, err
	}
	return countKeyspaceKeys(info)
}

func ClusterForget(ctx context.Context, client *rediscli.Client, nodeID string) error {
	err := client.ClusterForget(ctx, nodeID).Err()
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "unknown node") {
		return nil
	}
	return err
}

func IsCleanIsolatedClusterNode(ctx context.Context, client *rediscli.Client) (bool, error) {
	nodes, err := ReadClusterNodes(ctx, client)
	if err != nil || len(nodes) != 1 {
		return false, err
	}
	self := nodes[0]
	if !self.IsSelf() || !self.IsMaster() || self.MasterID != "-" || self.HasSlots() || self.LinkState != "connected" {
		return false, nil
	}
	keys, err := ClusterKeyCount(ctx, client)
	return keys == 0 && err == nil, err
}

// VerifyRetainedClusterCoverage requires every slot to have exactly one retained owner.
func VerifyRetainedClusterCoverage(nodes []ClusterNode, excludedIDs map[string]bool) error {
	var owned [clusterSlotCount]bool
	for _, node := range nodes {
		if node.HasOpenSlots() {
			return fmt.Errorf("node %s has open slots", node.ID)
		}
		if excludedIDs[node.ID] {
			continue
		}
		if !node.IsHealthy() {
			return fmt.Errorf("node %s is unhealthy", node.ID)
		}
		if node.IsMaster() {
			if err := node.ownedRanges(func(start, end int) error {
				for slot := start; slot <= end; slot++ {
					if owned[slot] {
						return fmt.Errorf("slot %d has multiple owners", slot)
					}
					owned[slot] = true
				}
				return nil
			}); err != nil {
				return err
			}
		}
	}
	if slot := slices.Index(owned[:], false); slot >= 0 {
		return fmt.Errorf("slot %d has no retained owner", slot)
	}
	return nil
}

func requireCleanIsolated(ctx context.Context, client *rediscli.Client) error {
	clean, err := IsCleanIsolatedClusterNode(ctx, client)
	if err != nil {
		return err
	}
	if !clean {
		return errors.New("expected an isolated slotless master with zero keys")
	}
	return nil
}

func verifyResetCandidate(ctx context.Context, client *rediscli.Client, expectReplica bool) error {
	nodes, err := ReadClusterNodes(ctx, client)
	if err != nil {
		return err
	}
	self, err := SelfClusterNode(nodes)
	if err != nil {
		return err
	}
	if self.HasSlots() {
		return fmt.Errorf("node %s still has slots", self.ID)
	}
	if self.IsMaster() == expectReplica || self.IsReplica() != expectReplica {
		return fmt.Errorf("unexpected role %v on retiring node %s", self.Flags, self.ID)
	}
	if expectReplica {
		return nil
	}
	keys, err := ClusterKeyCount(ctx, client)
	if err != nil {
		return err
	}
	if keys != 0 {
		return fmt.Errorf("retiring master %s still has %d keys", self.ID, keys)
	}
	return nil
}

// ResetAndFlushRetiredNode rotates a detached node's identity before persisting an empty dataset.
func ResetAndFlushRetiredNode(ctx context.Context, client *rediscli.Client, expectReplica bool) error {
	if err := verifyResetCandidate(ctx, client, expectReplica); err != nil {
		return err
	}
	if err := client.ClusterResetHard(ctx).Err(); err != nil {
		return fmt.Errorf("CLUSTER RESET HARD: %w", err)
	}
	if err := FlushCleanIsolatedClusterNode(ctx, client); err != nil {
		return err
	}
	return requireCleanIsolated(ctx, client)
}

func FlushCleanIsolatedClusterNode(ctx context.Context, client *rediscli.Client) error {
	if err := requireCleanIsolated(ctx, client); err != nil {
		return err
	}
	return client.FlushAll(ctx).Err()
}

func ClusterFailover(ctx context.Context, client *rediscli.Client) error {
	return client.ClusterFailover(ctx).Err()
}
