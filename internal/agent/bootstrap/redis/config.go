package bootstrap

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"

	agentutil "github.com/OT-CONTAINER-KIT/redis-operator/internal/agent/util"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/consts"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/util"
	"github.com/Showmax/go-fqdn"
)

// defaultRedisConfig from https://github.com/OT-CONTAINER-KIT/redis/blob/master/redis.conf
// tcp-keepalive is lowered from the Redis default (300s) to 60s so that dead
// peer connections are detected faster, which helps the cluster gossip layer
// converge sooner after pod restarts with new IPs.
const defaultRedisConfig = `
bind 0.0.0.0 ::
tcp-backlog 511
timeout 0
tcp-keepalive 60
daemonize no
supervised no
pidfile /var/run/redis.pid
`

var fqdnHostname = fqdn.FqdnHostname

func announceHostname() (string, error) {
	name, err := fqdnHostname()
	if err != nil {
		return "", err
	}
	if !strings.Contains(name, ".") {
		return "", fmt.Errorf("hostname %q is not fully qualified", name)
	}
	return name, nil
}

const (
	defaultAppendFilename = "appendonly.aof"
	legacyAppendFilename  = "Appendonly.aof"
)

func resolveAppendFilename(dataDir string) (string, error) {
	found, err := hasAOF(dataDir, defaultAppendFilename)
	if err != nil {
		return "", err
	}
	if found {
		return defaultAppendFilename, nil
	}
	found, err = hasAOF(dataDir, legacyAppendFilename)
	if err != nil {
		return "", err
	}
	if !found {
		return defaultAppendFilename, nil
	}
	log.Printf("Found an existing AOF named %q in %s; keeping that appendfilename so the data is loaded", legacyAppendFilename, dataDir)
	return legacyAppendFilename, nil
}

func hasAOF(dataDir, base string) (bool, error) {
	found, err := dirContains(filepath.Join(dataDir, "appendonlydir"), base+".manifest")
	if err != nil || found {
		return found, err
	}
	return dirContains(dataDir, base)
}

func dirContains(dir, name string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot inspect AOF directory %q: %w", dir, err)
	}
	for _, e := range entries {
		if e.Name() == name {
			return true, nil
		}
	}
	return false, nil
}

type bootstrapOptions struct {
	persistenceEnabled string
	dataDir            string
	nodeConfDir        string
	externalConfigFile string
	redisMajorVersion  string
	redisPort          string
	nodeport           string
	tlsMode            string
	clusterMode        string
	aclMode            string
	aclFilePath        string
	expandExternal     string
	redisPassword      string
}

func loadBootstrapOptions() bootstrapOptions {
	return bootstrapOptions{
		persistenceEnabled: util.CoalesceEnv1("PERSISTENCE_ENABLED", "false"),
		dataDir:            util.CoalesceEnv1("DATA_DIR", "/data"),
		nodeConfDir:        util.CoalesceEnv1("NODE_CONF_DIR", "/node-conf"),
		externalConfigFile: util.CoalesceEnv1("EXTERNAL_CONFIG_FILE", "/etc/redis/external.conf.d/redis-additional.conf"),
		redisMajorVersion:  util.CoalesceEnv1("REDIS_MAJOR_VERSION", "v7"),
		redisPort:          util.CoalesceEnv1("REDIS_PORT", "6379"),
		nodeport:           util.CoalesceEnv1("NODEPORT", "false"),
		tlsMode:            util.CoalesceEnv1("TLS_MODE", "false"),
		clusterMode:        util.CoalesceEnv1("SETUP_MODE", "standalone"),
		aclMode:            util.CoalesceEnv1("ACL_MODE", ""),
		aclFilePath:        util.CoalesceEnv1("ACL_FILE_PATH", "/etc/redis/user.acl"),
		expandExternal:     util.CoalesceEnv1(consts.ENV_KEY_EXPAND_EXTERNAL_CONFIG, "false"),
		redisPassword:      util.CoalesceEnv1("REDIS_PASSWORD", ""),
	}
}

// GenerateConfig generates Redis configuration file
func GenerateConfig() error {
	confPath := util.CoalesceEnv1("REDIS_CONFIG_FILE", "/etc/redis/redis.conf")
	cfg := agentutil.NewConfig(confPath, defaultRedisConfig)
	opts := loadBootstrapOptions()

	if err := applyAuthConfig(cfg, opts); err != nil {
		return err
	}
	applyModeConfig(cfg, opts)
	applyTLSConfig(cfg, opts)
	applyACLFileConfig(cfg, opts)
	if err := applyPersistenceConfig(cfg, opts); err != nil {
		return err
	}
	applyPortConfig(cfg, opts)
	applyNodePortConfig(cfg, opts)
	if maxMemory := util.CoalesceEnv1(consts.ENV_KEY_REDIS_MAX_MEMORY, ""); maxMemory != "" {
		cfg.Append("maxmemory", maxMemory)
	}

	cfg.AppendExternalConfig(opts.externalConfigFile, opts.expandExternal == "true")
	return cfg.Commit()
}

func applyAuthConfig(cfg *agentutil.Config, opts bootstrapOptions) error {
	if opts.aclMode == "true" {
		if err := validateACLDefaultUser(opts.aclFilePath, opts.redisPassword); err != nil {
			return err
		}
	}
	if opts.redisPassword != "" {
		cfg.Append("masterauth", opts.redisPassword)
		cfg.Append("requirepass", opts.redisPassword)
		cfg.Append("protected-mode", "yes")
		return nil
	}
	fmt.Println("Redis is running without password which is not recommended")
	cfg.Append("protected-mode", "no")
	return nil
}

func applyModeConfig(cfg *agentutil.Config, opts bootstrapOptions) {
	switch opts.clusterMode {
	case "cluster":
		applyClusterModeConfig(cfg, opts)
	case "replication":
		applyReplicationModeConfig(cfg)
	default:
		fmt.Println("Setting up redis in standalone mode")
	}
}

func applyClusterModeConfig(cfg *agentutil.Config, opts bootstrapOptions) {
	nodeConfPath := filepath.Join(opts.nodeConfDir, "nodes.conf")
	clusterNodeTimeout := util.CoalesceEnv1("CLUSTER_NODE_TIMEOUT", "15000")

	cfg.Append("cluster-enabled", "yes")
	cfg.Append("cluster-node-timeout", clusterNodeTimeout)
	cfg.Append("cluster-require-full-coverage", "no")
	cfg.Append("cluster-migration-barrier", "1")
	cfg.Append("cluster-config-file", nodeConfPath)

	if ip, err := util.GetLocalIP(); err != nil {
		log.Printf("Warning: Failed to get local IP: %v", err)
	} else if _, err = updateMyselfIP(nodeConfPath, strings.TrimSpace(ip)); err != nil {
		log.Printf("Warning: Failed to update nodes.conf: %v", err)
	}

	if clusterAnnounceIP := resolveClusterAnnounceIP(opts.nodeport); clusterAnnounceIP != "" {
		cfg.Append("cluster-announce-ip", clusterAnnounceIP)
	}
	if util.IsRedisVersionAtLeastV7(opts.redisMajorVersion) {
		fqdnName, err := fqdn.FqdnHostname()
		if err != nil {
			log.Printf("Warning: Failed to get FQDN: %v", err)
		} else {
			cfg.Append("cluster-announce-hostname", fqdnName)
		}
	}
}

func resolveClusterAnnounceIP(nodeport string) string {
	if nodeport == "true" {
		return os.Getenv("HOST_IP")
	}
	ip, err := util.GetLocalIP()
	if err != nil {
		log.Printf("Warning: Failed to get local IP: %v", err)
	}
	return ip
}

func applyReplicationModeConfig(cfg *agentutil.Config) {
	fmt.Println("Setting up redis in replication mode")
	announceHostnames := util.CoalesceEnv1("ANNOUNCE_HOSTNAMES", "no")
	resolveHostnames := util.CoalesceEnv1("RESOLVE_HOSTNAMES", "no")
	if announceHostnames != "yes" || resolveHostnames != "yes" {
		return
	}
	fqdnName, err := announceHostname()
	if err != nil {
		log.Printf("Warning: Failed to get FQDN for replica-announce-ip: %v", err)
		return
	}
	cfg.Append("replica-announce-ip", fqdnName)
}

func applyTLSConfig(cfg *agentutil.Config, opts bootstrapOptions) {
	if opts.tlsMode != "true" {
		fmt.Println("Running without TLS mode")
		return
	}
	cfg.Append("tls-cert-file", util.CoalesceEnv1("REDIS_TLS_CERT", ""))
	cfg.Append("tls-key-file", util.CoalesceEnv1("REDIS_TLS_CERT_KEY", ""))
	if caCert := util.CoalesceEnv1("REDIS_TLS_CA_CERT", ""); caCert != "" {
		cfg.Append("tls-ca-cert-file", caCert)
	}
	cfg.Append("tls-auth-clients", "optional")
	cfg.Append("tls-replication", "yes")
	if opts.clusterMode != "cluster" {
		return
	}
	cfg.Append("tls-cluster", "yes")
	if util.IsRedisVersionAtLeastV7(opts.redisMajorVersion) && opts.nodeport == "false" {
		cfg.Append("cluster-preferred-endpoint-type", "hostname")
	}
}

func applyACLFileConfig(cfg *agentutil.Config, opts bootstrapOptions) {
	if opts.aclMode == "true" {
		fmt.Println("ACL_MODE is true, modifying ACL file path to", opts.aclFilePath)
		cfg.Append("aclfile", opts.aclFilePath)
		return
	}
	fmt.Println("ACL_MODE is not true, skipping ACL file modification")
}

func applyPersistenceConfig(cfg *agentutil.Config, opts bootstrapOptions) error {
	if opts.persistenceEnabled != "true" {
		fmt.Println("Running without persistence mode")
		return nil
	}
	aofDataDir := opts.dataDir
	if aofDataRoot := os.Getenv(consts.ENV_KEY_AOF_DATA_ROOT); aofDataRoot != "" {
		aofDataDir = filepath.Join(aofDataRoot, opts.dataDir)
	}
	appendFilename, err := resolveAppendFilename(aofDataDir)
	if err != nil {
		return err
	}
	cfg.Append("save", "900 1")
	cfg.Append("save", "300 10")
	cfg.Append("save", "60 10000")
	cfg.Append("appendonly", "yes")
	cfg.Append("appendfilename", fmt.Sprintf("%q", appendFilename))
	cfg.Append("dir", opts.dataDir)
	return nil
}

func applyPortConfig(cfg *agentutil.Config, opts bootstrapOptions) {
	if opts.tlsMode == "true" {
		cfg.Append("port", "0")
		cfg.Append("tls-port", opts.redisPort)
		return
	}
	cfg.Append("port", opts.redisPort)
}

func applyNodePortConfig(cfg *agentutil.Config, opts bootstrapOptions) {
	if opts.nodeport != "true" {
		return
	}
	podHostname, _ := os.Hostname()
	announcePortVar := "announce_port_" + strings.ReplaceAll(podHostname, "-", "_")
	announceBusPortVar := "announce_bus_port_" + strings.ReplaceAll(podHostname, "-", "_")

	clusterAnnouncePort := os.Getenv(announcePortVar)
	clusterAnnounceBusPort := os.Getenv(announceBusPortVar)

	if clusterAnnouncePort != "" {
		cfg.Append("cluster-announce-port", clusterAnnouncePort)
		if opts.tlsMode == "true" {
			cfg.Append("cluster-announce-tls-port", clusterAnnouncePort)
		}
	}
	if clusterAnnounceBusPort != "" {
		cfg.Append("cluster-announce-bus-port", clusterAnnounceBusPort)
	}
}

// updateMyselfIP rewrites the address of the "myself" entry in nodes.conf to
// newIP. The endpoint field has the form <addr>:<port>@<cport>[,<hostname>,...],
// so the address is everything before the last ':' preceding '@'. Matching by
// position instead of by IP format keeps this address-family agnostic (IPv4,
// IPv6 and announced hostnames are all rewritten); the previous IPv4-only
// regexp silently never matched on IPv6 clusters, leaving stale addresses
// behind forever (#1898).
func updateMyselfIP(nodesConfPath, newIP string) (updated []byte, err error) {
	raw, err := os.ReadFile(nodesConfPath)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	changed := false

	for scanner.Scan() {
		line := scanner.Text()
		if isMyselfLine(line) {
			if replaced := replaceEndpointAddr(line, newIP); replaced != line {
				changed = true
				line = replaced
			}
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if changed {
		return out.Bytes(), os.WriteFile(nodesConfPath, out.Bytes(), 0o644)
	}
	return nil, nil
}

func isMyselfLine(line string) bool {
	fields := strings.Fields(line)
	if len(fields) < 3 {
		return false
	}
	return slices.Contains(strings.Split(fields[2], ","), "myself")
}

func replaceEndpointAddr(line, newAddr string) string {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return line
	}
	endpoint := fields[1]
	addrPortEnd := len(endpoint)
	if at := strings.IndexByte(endpoint, '@'); at >= 0 && at < addrPortEnd {
		addrPortEnd = at
	}
	if comma := strings.IndexByte(endpoint, ','); comma >= 0 && comma < addrPortEnd {
		addrPortEnd = comma
	}
	portIdx := strings.LastIndexByte(endpoint[:addrPortEnd], ':')
	if portIdx < 0 {
		return line
	}
	newEndpoint := newAddr + endpoint[portIdx:]
	return strings.Replace(line, endpoint, newEndpoint, 1)
}

func validateACLDefaultUser(path, password string) error {
	password = agentutil.SanitizeConfigValue(password)
	if password == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("ACL file %s is not readable: %w", path, err)
	}
	sum := sha256.Sum256([]byte(password))
	hash := "#" + hex.EncodeToString(sum[:])
	for _, line := range strings.Split(string(raw), "\n") {
		rules := strings.Fields(line)
		if !isDefaultACLRule(rules) {
			continue
		}
		return validateACLDefaultRuleLine(path, line, rules, password, hash)
	}
	return fmt.Errorf("ACL file %s does not define the default user; when redisSecret is set the ACL file must contain a line like \"user default on >password ~* &* +@all\" with the same password", path)
}

func isDefaultACLRule(rules []string) bool {
	return len(rules) >= 2 && rules[0] == "user" && rules[1] == "default"
}

func validateACLDefaultRuleLine(path, line string, rules []string, password, hash string) error {
	if strings.ContainsAny(line, `"'`) {
		if aclDefaultUserDisabled(rules) {
			return fmt.Errorf("ACL file %s must define the default user as on with a password; the operator authenticates as default with the redisSecret password", path)
		}
		log.Printf("Warning: ACL file %s defines the default user with quoted arguments; skipping password comparison", path)
		return nil
	}
	enabled, passwords := aclDefaultUserState(rules[2:])
	if !enabled || len(passwords) == 0 {
		return fmt.Errorf("ACL file %s must define the default user as on with a password; the operator authenticates as default with the redisSecret password", path)
	}
	if passwords[">"+password] || passwords[hash] {
		return nil
	}
	return fmt.Errorf("ACL file %s defines the default user with a password that does not match redisSecret; add >password or #sha256 for the redisSecret password", path)
}

func aclDefaultUserState(rules []string) (bool, map[string]bool) {
	enabled := false
	passwords := map[string]bool{}
	for _, r := range rules {
		switch {
		case r == "on":
			enabled = true
		case r == "off":
			enabled = false
		case r == "nopass", r == "resetpass":
			clear(passwords)
		case r == "reset":
			enabled = false
			clear(passwords)
		case r[0] == '>', r[0] == '#':
			passwords[r] = true
		case r[0] == '<':
			delete(passwords, ">"+r[1:])
		case r[0] == '!':
			delete(passwords, "#"+r[1:])
		}
	}
	return enabled, passwords
}

func aclDefaultUserDisabled(rules []string) bool {
	if !slices.Contains(rules, "on") {
		return true
	}
	return slices.ContainsFunc(rules, func(r string) bool {
		return r == "off" || r == "nopass" || r == "reset" || r == "resetpass" || r[0] == '<' || r[0] == '!'
	})
}
