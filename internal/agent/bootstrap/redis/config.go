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

// GenerateConfig generates Redis configuration file
func GenerateConfig() error {
	confPath := util.CoalesceEnv1("REDIS_CONFIG_FILE", "/etc/redis/redis.conf")
	cfg := agentutil.NewConfig(confPath, defaultRedisConfig)

	var (
		persistenceEnabled = util.CoalesceEnv1("PERSISTENCE_ENABLED", "false")
		dataDir            = util.CoalesceEnv1("DATA_DIR", "/data")
		nodeConfDir        = util.CoalesceEnv1("NODE_CONF_DIR", "/node-conf")
		externalConfigFile = util.CoalesceEnv1("EXTERNAL_CONFIG_FILE", "/etc/redis/external.conf.d/redis-additional.conf")
		redisMajorVersion  = util.CoalesceEnv1("REDIS_MAJOR_VERSION", "v7")
		redisPort          = util.CoalesceEnv1("REDIS_PORT", "6379")
		nodeport           = util.CoalesceEnv1("NODEPORT", "false")
		tlsMode            = util.CoalesceEnv1("TLS_MODE", "false")
		clusterMode        = util.CoalesceEnv1("SETUP_MODE", "standalone")
		aclMode            = util.CoalesceEnv1("ACL_MODE", "")
		aclFilePath        = util.CoalesceEnv1("ACL_FILE_PATH", "/etc/redis/user.acl")
		expandExternal     = util.CoalesceEnv1(consts.ENV_KEY_EXPAND_EXTERNAL_CONFIG, "false")
	)

	redisPassword := util.CoalesceEnv1("REDIS_PASSWORD", "")
	if aclMode == "true" {
		if err := validateACLDefaultUser(aclFilePath, redisPassword); err != nil {
			return err
		}
	}
	if redisPassword != "" {
		cfg.Append("masterauth", redisPassword)
		cfg.Append("requirepass", redisPassword)
		cfg.Append("protected-mode", "yes")
	} else {
		fmt.Println("Redis is running without password which is not recommended")
		cfg.Append("protected-mode", "no")
	}

	switch clusterMode {
	case "cluster":
		nodeConfPath := filepath.Join(nodeConfDir, "nodes.conf")

		// cluster-node-timeout is raised from 5000ms to 15000ms (configurable
		// via CLUSTER_NODE_TIMEOUT) to give gossip time to converge after
		// pod restarts before marking nodes as failed.
		clusterNodeTimeout := util.CoalesceEnv1("CLUSTER_NODE_TIMEOUT", "15000")

		cfg.Append("cluster-enabled", "yes")
		cfg.Append("cluster-node-timeout", clusterNodeTimeout)
		cfg.Append("cluster-require-full-coverage", "no")
		cfg.Append("cluster-migration-barrier", "1")
		cfg.Append("cluster-config-file", nodeConfPath)

		if ip, err := util.GetLocalIP(); err != nil {
			log.Printf("Warning: Failed to get local IP: %v", err)
		} else {
			_, err = updateMyselfIP(nodeConfPath, strings.TrimSpace(ip))
			if err != nil {
				log.Printf("Warning: Failed to update nodes.conf: %v", err)
			}
		}

		var err error
		var clusterAnnounceIP string
		if nodeport == "true" {
			clusterAnnounceIP = os.Getenv("HOST_IP")
		} else {
			clusterAnnounceIP, err = util.GetLocalIP()
			if err != nil {
				log.Printf("Warning: Failed to get local IP: %v", err)
			}
		}
		if clusterAnnounceIP != "" {
			cfg.Append("cluster-announce-ip", clusterAnnounceIP)
		}
		if util.IsRedisVersionAtLeastV7(redisMajorVersion) {
			fqdnName, err := fqdn.FqdnHostname()
			if err != nil {
				log.Printf("Warning: Failed to get FQDN: %v", err)
			} else {
				cfg.Append("cluster-announce-hostname", fqdnName)
			}
		}
	case "replication":
		fmt.Println("Setting up redis in replication mode")
		announceHostnames := util.CoalesceEnv1("ANNOUNCE_HOSTNAMES", "no")
		resolveHostnames := util.CoalesceEnv1("RESOLVE_HOSTNAMES", "no")
		if announceHostnames == "yes" && resolveHostnames == "yes" {
			if fqdnName, err := announceHostname(); err != nil {
				log.Printf("Warning: Failed to get FQDN for replica-announce-ip: %v", err)
			} else {
				cfg.Append("replica-announce-ip", fqdnName)
			}
		}
	default:
		fmt.Println("Setting up redis in standalone mode")
	}

	if tlsMode == "true" {
		cfg.Append("tls-cert-file", util.CoalesceEnv1("REDIS_TLS_CERT", ""))
		cfg.Append("tls-key-file", util.CoalesceEnv1("REDIS_TLS_CERT_KEY", ""))
		if caCert := util.CoalesceEnv1("REDIS_TLS_CA_CERT", ""); caCert != "" {
			cfg.Append("tls-ca-cert-file", caCert)
		}
		cfg.Append("tls-auth-clients", "optional")
		cfg.Append("tls-replication", "yes")

		if clusterMode == "cluster" {
			cfg.Append("tls-cluster", "yes")
			if util.IsRedisVersionAtLeastV7(redisMajorVersion) && nodeport == "false" {
				cfg.Append("cluster-preferred-endpoint-type", "hostname")
			}
		}
	} else {
		fmt.Println("Running without TLS mode")
	}

	if aclMode == "true" {
		fmt.Println("ACL_MODE is true, modifying ACL file path to", aclFilePath)
		cfg.Append("aclfile", aclFilePath)
	} else {
		fmt.Println("ACL_MODE is not true, skipping ACL file modification")
	}

	if persistenceEnabled == "true" {
		aofDataDir := dataDir
		if aofDataRoot := os.Getenv(consts.ENV_KEY_AOF_DATA_ROOT); aofDataRoot != "" {
			aofDataDir = filepath.Join(aofDataRoot, dataDir)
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
		cfg.Append("dir", dataDir)
	} else {
		fmt.Println("Running without persistence mode")
	}

	if tlsMode == "true" {
		cfg.Append("port", "0")
		cfg.Append("tls-port", redisPort)
	} else {
		cfg.Append("port", redisPort)
	}

	if nodeport == "true" {
		podHostname, _ := os.Hostname()
		announcePortVar := "announce_port_" + strings.ReplaceAll(podHostname, "-", "_")
		announceBusPortVar := "announce_bus_port_" + strings.ReplaceAll(podHostname, "-", "_")

		// Get environment variables
		clusterAnnouncePort := os.Getenv(announcePortVar)
		clusterAnnounceBusPort := os.Getenv(announceBusPortVar)

		if clusterAnnouncePort != "" {
			cfg.Append("cluster-announce-port", clusterAnnouncePort)
			if tlsMode == "true" {
				cfg.Append("cluster-announce-tls-port", clusterAnnouncePort)
			}
		}
		if clusterAnnounceBusPort != "" {
			cfg.Append("cluster-announce-bus-port", clusterAnnounceBusPort)
		}
	}
	if maxMemory := util.CoalesceEnv1(consts.ENV_KEY_REDIS_MAX_MEMORY, ""); maxMemory != "" {
		cfg.Append("maxmemory", maxMemory)
	}

	// External configuration defined by user at the end
	cfg.AppendExternalConfig(externalConfigFile, expandExternal == "true")
	return cfg.Commit()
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
		if len(rules) < 2 || rules[0] != "user" || rules[1] != "default" {
			continue
		}
		if !slices.Contains(rules, "on") || slices.ContainsFunc(rules, func(r string) bool {
			return r == "off" || r == "nopass" || r == "reset" || r == "resetpass" || r[0] == '<' || r[0] == '!'
		}) {
			return fmt.Errorf("ACL file %s must define the default user as on with a password; the operator authenticates as default with the redisSecret password", path)
		}
		if strings.ContainsAny(line, `"'`) {
			log.Printf("Warning: ACL file %s defines the default user with quoted arguments; skipping password comparison", path)
			return nil
		}
		if slices.Contains(rules, ">"+password) || slices.Contains(rules, hash) {
			return nil
		}
		return fmt.Errorf("ACL file %s defines the default user with a password that does not match redisSecret; add >password or #sha256 for the redisSecret password", path)
	}
	return fmt.Errorf("ACL file %s does not define the default user; when redisSecret is set the ACL file must contain a line like \"user default on >password ~* &* +@all\" with the same password", path)
}
