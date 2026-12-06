package redis

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	rediscli "github.com/redis/go-redis/v9"
)

const (
	redisRoleMaster = "role:master"
)

type ConnectionInfo struct {
	// Host is the IP address or hostname for connection
	Host    string
	Aliases []string
	// Port is the port for redis or sentinel
	Port     string
	Password string
	// TLSConfig configuration, nil means TLS is disabled
	TLSConfig *tls.Config
}

// ClusterStatus cluster status information, including the number of assigned slots
type ClusterStatus struct {
	SlotsAssigned int // Total number of assigned slots
}

// GetAddress returns the connection address
func (c *ConnectionInfo) GetAddress() string {
	return net.JoinHostPort(c.Host, c.Port)
}

// NormalizeHost returns the canonical IP address or DNS name used to match Sentinel reports.
func NormalizeHost(host string) string {
	host = strings.TrimSuffix(host, ".")
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().String()
	}
	return strings.ToLower(host)
}

// MatchesHost reports whether Sentinel resolved the master to one of its known addresses.
func (c *ConnectionInfo) MatchesHost(host string) bool {
	host = NormalizeHost(host)
	if host == "" || host == "0.0.0.0" || host == "::" {
		return false
	}
	matches := func(alias string) bool { return NormalizeHost(alias) == host }
	return matches(c.Host) || slices.ContainsFunc(c.Aliases, matches)
}

type Client interface {
	Connect(info *ConnectionInfo) Service
}

func (c *client) Connect(info *ConnectionInfo) Service {
	service := &service{}
	service.connectionInfo = info
	return service
}

type client struct{}

func NewClient() Client {
	return &client{}
}

type Service interface {
	IsMaster(ctx context.Context) (bool, error)
	GetAttachedReplicaCount(ctx context.Context) (int, error)
	GetKeyCount(ctx context.Context) (int64, error)
	SentinelMonitor(ctx context.Context, master *ConnectionInfo, masterGroupName, quorum string) error
	SentinelSet(ctx context.Context, masterGroupName, key, value string) error
	SentinelReset(ctx context.Context, masterGroupName string) error
	GetInfoSentinel(ctx context.Context) (*InfoSentinelResult, error)
	// SentinelMaster returns the fields of SENTINEL MASTER masterGroupName
	// (ip, quorum, flags...), or nil when the sentinel does not monitor it.
	SentinelMaster(ctx context.Context, masterGroupName string) (map[string]string, error)
	// SentinelReplicas returns the normalized host:port of each replica tracked in the group.
	SentinelReplicas(ctx context.Context, masterGroupName string) ([]string, error)
	GetClusterInfo(ctx context.Context) (*ClusterStatus, error)
}

type InfoSentinelResult struct {
	Masters []SentinelMasterInfo
}

type SentinelMasterInfo struct {
	Name      string
	Status    string
	Address   string
	Slaves    int
	Sentinels int
}

func (r *InfoSentinelResult) Master(name string) (SentinelMasterInfo, bool) {
	if r == nil {
		return SentinelMasterInfo{}, false
	}
	for _, master := range r.Masters {
		if master.Name == name {
			return master, true
		}
	}
	return SentinelMasterInfo{}, false
}

func (m SentinelMasterInfo) HasStaleEntries(expectedSlaves, expectedSentinels int) bool {
	return m.Slaves > expectedSlaves || m.Sentinels > expectedSentinels
}

type service struct {
	connectionInfo *ConnectionInfo
}

func NewService() Service {
	return &service{}
}

func (s *service) createClient() *rediscli.Client {
	if s.connectionInfo == nil {
		return nil
	}
	opts := &rediscli.Options{
		Addr:     s.connectionInfo.GetAddress(),
		Password: s.connectionInfo.Password,
		DB:       0,
	}
	if s.connectionInfo.TLSConfig != nil {
		opts.TLSConfig = s.connectionInfo.TLSConfig
	}
	return rediscli.NewClient(opts)
}

func (c *service) GetInfoSentinel(ctx context.Context) (*InfoSentinelResult, error) {
	client := c.createClient()
	if client == nil {
		return nil, nil
	}
	defer client.Close()

	result, err := client.Info(ctx, "sentinel").Result()
	if err != nil {
		return nil, err
	}
	return parseInfoSentinel(result), nil
}

func parseInfoSentinel(result string) *InfoSentinelResult {
	info := &InfoSentinelResult{}
	// Expected format: master0:name=myMaster,status=ok,address=10.233.93.209:6379,slaves=2,sentinels=1
	for _, line := range strings.Split(result, "\r\n") {
		if master, ok := parseSentinelMasterLine(line); ok {
			info.Masters = append(info.Masters, master)
		}
	}
	return info
}

func parseSentinelMasterLine(line string) (SentinelMasterInfo, bool) {
	if !strings.HasPrefix(line, "master") {
		return SentinelMasterInfo{}, false
	}
	_, rest, ok := strings.Cut(line, ":")
	if !ok {
		return SentinelMasterInfo{}, false
	}

	masterData := parseCommaFields(rest)
	master := SentinelMasterInfo{
		Name:    masterData["name"],
		Status:  masterData["status"],
		Address: masterData["address"],
	}
	if slaves, err := strconv.Atoi(masterData["slaves"]); err == nil {
		master.Slaves = slaves
	}
	if sentinels, err := strconv.Atoi(masterData["sentinels"]); err == nil {
		master.Sentinels = sentinels
	}
	return master, true
}

func parseCommaFields(raw string) map[string]string {
	fields := make(map[string]string)
	for _, pair := range strings.Split(raw, ",") {
		if k, v, ok := strings.Cut(pair, "="); ok {
			fields[k] = v
		}
	}
	return fields
}

func (c *service) SentinelSet(ctx context.Context, masterGroupName, key, value string) error {
	client := c.createClient()
	if client == nil {
		return nil
	}
	defer client.Close()

	cmd := rediscli.NewStringCmd(ctx, "SENTINEL", "SET", masterGroupName, key, value)
	err := client.Process(ctx, cmd)
	if err != nil {
		return err
	}
	if err = cmd.Err(); err != nil {
		return err
	}
	return nil
}

func (c *service) SentinelReset(ctx context.Context, masterGroupName string) error {
	client := c.createClient()
	if client == nil {
		return nil
	}
	defer client.Close()

	cmd := rediscli.NewStringCmd(ctx, "SENTINEL", "RESET", masterGroupName)
	err := client.Process(ctx, cmd)
	if err != nil {
		return err
	}
	if err = cmd.Err(); err != nil {
		return err
	}
	return nil
}

func (c *service) SentinelMonitor(ctx context.Context, master *ConnectionInfo, masterGroupName, quorum string) error {
	client := c.createClient()
	if client == nil {
		return nil
	}
	defer client.Close()
	return sentinelMonitor(ctx, client, master, masterGroupName, quorum)
}

// sentinelMonitor points the Sentinel at master, and leaves it alone when it
// already monitors that address. A Sentinel that cannot tell what it monitors
// is left alone too: it may already monitor the group, and SENTINEL MONITOR
// would then fail with "Duplicate master name" on every retry.
func sentinelMonitor(ctx context.Context, client *rediscli.Client, master *ConnectionInfo, masterGroupName, quorum string) error {
	monitored, err := sentinelMaster(ctx, client, masterGroupName)
	if err != nil {
		return fmt.Errorf("read the master sentinel monitors: %w", err)
	}
	if monitored != nil {
		done, err := removeMismatchedMonitor(ctx, client, monitored, master, masterGroupName)
		if err != nil || done {
			return err
		}
	}
	if err := client.Do(ctx, "SENTINEL", "MONITOR", masterGroupName, master.Host, master.Port, quorum).Err(); err != nil {
		return err
	}
	if master.Password == "" {
		return nil
	}
	return client.Do(ctx, "SENTINEL", "SET", masterGroupName, "auth-pass", master.Password).Err()
}

func removeMismatchedMonitor(ctx context.Context, client *rediscli.Client, monitored map[string]string, master *ConnectionInfo, masterGroupName string) (bool, error) {
	if SentinelFailoverInProgress(monitored) {
		return true, nil
	}
	ip, hasIP := monitored["ip"]
	port, hasPort := monitored["port"]
	if !hasIP || !hasPort || port == "" {
		return false, fmt.Errorf("read the master sentinel monitors: incomplete reply missing ip or port")
	}
	if port == master.Port && master.MatchesHost(ip) {
		return true, nil
	}
	return false, client.Do(ctx, "SENTINEL", "REMOVE", masterGroupName).Err()
}

func (c *service) IsMaster(ctx context.Context) (bool, error) {
	client := c.createClient()
	if client == nil {
		return false, nil
	}
	defer client.Close()

	result, err := client.Info(ctx, "replication").Result()
	if err != nil {
		return false, err
	}
	return strings.Contains(result, redisRoleMaster), nil
}

func (c *service) GetAttachedReplicaCount(ctx context.Context) (int, error) {
	client := c.createClient()
	if client == nil {
		return 0, nil
	}
	defer client.Close()

	result, err := client.Info(ctx, "replication").Result()
	if err != nil {
		return 0, err
	}

	var count int
	for _, line := range strings.Split(result, "\r\n") {
		if value, found := strings.CutPrefix(line, "connected_slaves:"); found {
			count, err = strconv.Atoi(value)
			if err != nil {
				return 0, err
			}
			return count, nil
		}
	}
	return count, nil
}

func (c *service) GetKeyCount(ctx context.Context) (int64, error) {
	client := c.createClient()
	if client == nil {
		return 0, errors.New("redis connection info is not set")
	}
	defer client.Close()

	result, err := client.Info(ctx, "keyspace").Result()
	if err != nil {
		return 0, err
	}
	return countKeyspaceKeys(result)
}

func countKeyspaceKeys(info string) (int64, error) {
	var total int64
	for _, line := range strings.Split(info, "\r\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "db") {
			continue
		}
		_, fields, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		for _, field := range strings.Split(fields, ",") {
			value, found := strings.CutPrefix(field, "keys=")
			if !found {
				continue
			}
			keys, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return 0, fmt.Errorf("parse %q: %w", line, err)
			}
			total += keys
		}
	}
	return total, nil
}

// GetClusterInfo get cluster information by checking slot allocation
func (c *service) GetClusterInfo(ctx context.Context) (*ClusterStatus, error) {
	client := c.createClient()
	if client == nil {
		return nil, nil
	}
	defer client.Close()

	slots, err := client.ClusterSlots(ctx).Result()
	if err != nil {
		return nil, err
	}

	status := &ClusterStatus{
		SlotsAssigned: 0,
	}

	for _, slot := range slots {
		if slot.Start <= slot.End && len(slot.Nodes) > 0 {
			status.SlotsAssigned += slot.End - slot.Start + 1
		}
	}

	return status, nil
}

func (c *service) SentinelMaster(ctx context.Context, masterGroupName string) (map[string]string, error) {
	client := c.createClient()
	if client == nil {
		return nil, nil
	}
	defer client.Close()
	return sentinelMaster(ctx, client, masterGroupName)
}

func (c *service) SentinelReplicas(ctx context.Context, group string) ([]string, error) {
	client := c.createClient()
	if client == nil {
		return nil, fmt.Errorf("cannot read Sentinel replicas without a connection")
	}
	defer client.Close()

	cmd := rediscli.NewMapStringStringSliceCmd(ctx, "SENTINEL", "REPLICAS", group)
	if err := client.Process(ctx, cmd); err != nil {
		return nil, err
	}
	var endpoints []string
	for _, replica := range cmd.Val() {
		host := NormalizeHost(replica["ip"])
		port, err := strconv.ParseUint(replica["port"], 10, 16)
		if host == "" || err != nil || port == 0 {
			return nil, fmt.Errorf("invalid Sentinel replica address %q port %q", host, replica["port"])
		}
		endpoints = append(endpoints, net.JoinHostPort(host, strconv.FormatUint(port, 10)))
	}
	return endpoints, nil
}

// SentinelFailoverInProgress reports whether the fields of SENTINEL MASTER
// flag a failover led by that sentinel.
func SentinelFailoverInProgress(sentinelMaster map[string]string) bool {
	for _, flag := range strings.Split(sentinelMaster["flags"], ",") {
		if flag == "failover_in_progress" {
			return true
		}
	}
	return false
}
