package bootstrap

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OT-CONTAINER-KIT/redis-operator/internal/consts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_GenerateConfig_TLS_CACertFile(t *testing.T) {
	tests := []struct {
		name           string
		caCertEnv      string
		setCACertEnv   bool
		expectCALine   bool
		expectedCAPath string
	}{
		{
			name:           "explicit CA cert env set - writes provided path",
			caCertEnv:      "/tls/ca.crt",
			setCACertEnv:   true,
			expectCALine:   true,
			expectedCAPath: "/tls/ca.crt",
		},
		{
			name:         "CA cert env not set - omits tls-ca-cert-file",
			setCACertEnv: false,
			expectCALine: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			confPath := filepath.Join(t.TempDir(), "redis.conf")

			t.Setenv("REDIS_CONFIG_FILE", confPath)
			t.Setenv("TLS_MODE", "true")
			t.Setenv("REDIS_TLS_CERT", "/tls/tls.crt")
			t.Setenv("REDIS_TLS_CERT_KEY", "/tls/tls.key")
			// Keep the run in standalone mode so GenerateConfig does not try to
			// reach the network / read nodes.conf for cluster bootstrapping.
			t.Setenv("SETUP_MODE", "standalone")
			if tt.setCACertEnv {
				t.Setenv("REDIS_TLS_CA_CERT", tt.caCertEnv)
			} else {
				os.Unsetenv("REDIS_TLS_CA_CERT")
			}

			require.NoError(t, GenerateConfig())

			raw, err := os.ReadFile(confPath)
			require.NoError(t, err)
			conf := string(raw)

			// TLS should always be configured when TLS_MODE is true.
			assert.Contains(t, conf, "tls-cert-file /tls/tls.crt")
			assert.Contains(t, conf, "tls-key-file /tls/tls.key")

			if tt.expectCALine {
				assert.Contains(t, conf, "tls-ca-cert-file "+tt.expectedCAPath)
			} else {
				assert.NotContains(t, conf, "tls-ca-cert-file")
			}
		})
	}
}

func Test_GenerateConfig_AppendOnlyFilename_MatchesRedisDefault(t *testing.T) {
	confPath := filepath.Join(t.TempDir(), "redis.conf")

	t.Setenv("REDIS_CONFIG_FILE", confPath)
	t.Setenv("PERSISTENCE_ENABLED", "true")
	t.Setenv("DATA_DIR", t.TempDir())
	t.Setenv(consts.ENV_KEY_AOF_DATA_ROOT, "")
	t.Setenv("SETUP_MODE", "standalone")
	t.Setenv("TLS_MODE", "false")

	require.NoError(t, GenerateConfig())

	raw, err := os.ReadFile(confPath)
	require.NoError(t, err)
	conf := string(raw)

	assert.Contains(t, conf, `appendfilename "appendonly.aof"`)
}

func Test_GenerateConfig_AppendOnlyFilename_KeepsExistingAOF(t *testing.T) {
	tests := []struct {
		name    string
		files   []string
		missing bool
		want    string
	}{
		{name: "missing data dir uses the Redis default", missing: true, want: "appendonly.aof"},
		{name: "empty data dir uses the Redis default", want: "appendonly.aof"},
		{
			name:  "legacy multi-part AOF keeps the legacy name",
			files: []string{"appendonlydir/Appendonly.aof.manifest", "appendonlydir/Appendonly.aof.1.base.rdb"},
			want:  "Appendonly.aof",
		},
		{name: "legacy single-file AOF keeps the legacy name", files: []string{"Appendonly.aof"}, want: "Appendonly.aof"},
		{
			name:  "default AOF uses the default name",
			files: []string{"appendonlydir/appendonly.aof.manifest"},
			want:  "appendonly.aof",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmp := t.TempDir()
			dataDir := filepath.Join(tmp, "data")
			if !tt.missing {
				require.NoError(t, os.MkdirAll(dataDir, 0o755))
			}
			for _, f := range tt.files {
				p := filepath.Join(dataDir, f)
				require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
				require.NoError(t, os.WriteFile(p, nil, 0o644))
			}
			confPath := filepath.Join(tmp, "redis.conf")

			t.Setenv("REDIS_CONFIG_FILE", confPath)
			t.Setenv("PERSISTENCE_ENABLED", "true")
			t.Setenv("DATA_DIR", dataDir)
			t.Setenv(consts.ENV_KEY_AOF_DATA_ROOT, "")
			t.Setenv("SETUP_MODE", "standalone")
			t.Setenv("TLS_MODE", "false")

			require.NoError(t, GenerateConfig())

			raw, err := os.ReadFile(confPath)
			require.NoError(t, err)
			assert.Contains(t, string(raw), `appendfilename "`+tt.want+`"`)
		})
	}
}

func Test_GenerateConfig_AppendOnlyFilename_InspectionRoot(t *testing.T) {
	for _, dataDir := range []string{"/data", "/data/nested"} {
		t.Run(dataDir, func(t *testing.T) {
			root := t.TempDir()
			manifest := filepath.Join(root, dataDir, "appendonlydir", "Appendonly.aof.manifest")
			require.NoError(t, os.MkdirAll(filepath.Dir(manifest), 0o755))
			require.NoError(t, os.WriteFile(manifest, nil, 0o644))
			confPath := filepath.Join(t.TempDir(), "redis.conf")
			t.Setenv("REDIS_CONFIG_FILE", confPath)
			t.Setenv("PERSISTENCE_ENABLED", "true")
			t.Setenv("DATA_DIR", dataDir)
			t.Setenv(consts.ENV_KEY_AOF_DATA_ROOT, root)
			t.Setenv("SETUP_MODE", "standalone")
			t.Setenv("TLS_MODE", "false")

			require.NoError(t, GenerateConfig())
			raw, err := os.ReadFile(confPath)
			require.NoError(t, err)
			assert.Contains(t, string(raw), `appendfilename "Appendonly.aof"`)
			assert.Contains(t, string(raw), "\ndir "+dataDir+"\n")
			assert.NotContains(t, string(raw), root)
		})
	}
}

func Test_GenerateConfig_AppendOnlyFilename_UnreadableData(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires a non-root user to exercise directory permissions")
	}
	for _, blockedDir := range []string{"data", "data/appendonlydir"} {
		t.Run(blockedDir, func(t *testing.T) {
			root := t.TempDir()
			manifest := filepath.Join(root, "data/appendonlydir/Appendonly.aof.manifest")
			require.NoError(t, os.MkdirAll(filepath.Dir(manifest), 0o755))
			require.NoError(t, os.WriteFile(manifest, nil, 0o644))
			blockedPath := filepath.Join(root, blockedDir)
			require.NoError(t, os.Chmod(blockedPath, 0o000))
			t.Cleanup(func() { require.NoError(t, os.Chmod(blockedPath, 0o755)) })
			confPath := filepath.Join(t.TempDir(), "redis.conf")
			t.Setenv("REDIS_CONFIG_FILE", confPath)
			t.Setenv("PERSISTENCE_ENABLED", "true")
			t.Setenv("DATA_DIR", "/data")
			t.Setenv(consts.ENV_KEY_AOF_DATA_ROOT, root)
			t.Setenv("SETUP_MODE", "standalone")
			t.Setenv("TLS_MODE", "false")

			err := GenerateConfig()
			require.ErrorIs(t, err, os.ErrPermission)
			assert.ErrorContains(t, err, blockedPath)
			assert.NoFileExists(t, confPath)
		})
	}
}

func Test_GenerateConfig_AppendOnlyFilename_InvalidDataDirectory(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	require.NoError(t, os.WriteFile(dataDir, nil, 0o644))
	confPath := filepath.Join(t.TempDir(), "redis.conf")
	t.Setenv("REDIS_CONFIG_FILE", confPath)
	t.Setenv("PERSISTENCE_ENABLED", "true")
	t.Setenv("DATA_DIR", dataDir)
	t.Setenv(consts.ENV_KEY_AOF_DATA_ROOT, "")
	t.Setenv("SETUP_MODE", "standalone")
	t.Setenv("TLS_MODE", "false")

	require.ErrorContains(t, GenerateConfig(), "cannot inspect AOF directory")
	assert.NoFileExists(t, confPath)
}

const fakeReplicationFQDN = "redis-replication-0.redis-replication-headless.ns.svc.cluster.local"

var replicaAnnounceIPTests = []struct {
	name      string
	setupMode string
	announce  string
	resolve   string
	resolver  func() (string, error)
	want      bool
}{
	{
		name:      "replication with hostnames enabled announces the FQDN",
		setupMode: "replication", announce: "yes", resolve: "yes",
		resolver: func() (string, error) { return fakeReplicationFQDN, nil },
		want:     true,
	},
	{
		name:      "replication with resolve-hostnames off stays on IPs",
		setupMode: "replication", announce: "yes", resolve: "no",
		resolver: func() (string, error) { return fakeReplicationFQDN, nil },
		want:     false,
	},
	{
		name:      "replication with announce-hostnames off stays on IPs",
		setupMode: "replication", announce: "no", resolve: "yes",
		resolver: func() (string, error) { return fakeReplicationFQDN, nil },
		want:     false,
	},
	{
		name:      "replication with both off (the default) stays on IPs",
		setupMode: "replication", announce: "no", resolve: "no",
		resolver: func() (string, error) { return fakeReplicationFQDN, nil },
		want:     false,
	},
	{
		name:      "resolver failure omits the directive",
		setupMode: "replication", announce: "yes", resolve: "yes",
		resolver: func() (string, error) { return "", errors.New("boom") },
		want:     false,
	},
	{
		name:      "unqualified hostname is rejected",
		setupMode: "replication", announce: "yes", resolve: "yes",
		resolver: func() (string, error) { return "redis-replication-0", nil },
		want:     false,
	},
	{
		name:      "standalone never announces",
		setupMode: "standalone", announce: "yes", resolve: "yes",
		resolver: func() (string, error) { return fakeReplicationFQDN, nil },
		want:     false,
	},
}

func Test_GenerateConfig_ReplicaAnnounceIP(t *testing.T) {
	for _, tt := range replicaAnnounceIPTests {
		t.Run(tt.name, func(t *testing.T) {
			orig := fqdnHostname
			fqdnHostname = tt.resolver
			t.Cleanup(func() { fqdnHostname = orig })

			confPath := filepath.Join(t.TempDir(), "redis.conf")
			t.Setenv("REDIS_CONFIG_FILE", confPath)
			t.Setenv("SETUP_MODE", tt.setupMode)
			t.Setenv("ANNOUNCE_HOSTNAMES", tt.announce)
			t.Setenv("RESOLVE_HOSTNAMES", tt.resolve)

			require.NoError(t, GenerateConfig())

			raw, err := os.ReadFile(confPath)
			require.NoError(t, err)
			conf := string(raw)

			if tt.want {
				assert.Contains(t, conf, "replica-announce-ip "+fakeReplicationFQDN)
			} else {
				assert.NotContains(t, conf, "replica-announce-ip")
			}
		})
	}
}

func Test_GenerateConfig_ExternalConfig_ExpandsEnvPlaceholders(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "redis.conf")
	externalPath := filepath.Join(dir, "redis-additional.conf")

	// MAXMEMORY_POLICY is not something GenerateConfig writes itself, so the
	// value can only reach the config through expansion of the external file.
	external := "maxmemory-policy ${MAXMEMORY_POLICY}\nslowlog-max-len 158\n"
	require.NoError(t, os.WriteFile(externalPath, []byte(external), 0o644))

	t.Setenv("REDIS_CONFIG_FILE", confPath)
	t.Setenv("EXTERNAL_CONFIG_FILE", externalPath)
	t.Setenv("SETUP_MODE", "standalone")
	t.Setenv("TLS_MODE", "false")
	t.Setenv("MAXMEMORY_POLICY", "allkeys-lru")
	t.Setenv("EXPAND_EXTERNAL_CONFIG", "true")

	require.NoError(t, GenerateConfig())

	raw, err := os.ReadFile(confPath)
	require.NoError(t, err)
	conf := string(raw)

	// The include must point at an expanded copy, not the raw placeholder file.
	expandedPath := filepath.Join(dir, "redis-additional.expanded.conf")
	assert.Contains(t, conf, "include "+expandedPath)
	assert.NotContains(t, conf, "include "+externalPath)

	includedRaw, err := os.ReadFile(expandedPath)
	require.NoError(t, err)
	included := string(includedRaw)

	assert.Contains(t, included, "maxmemory-policy allkeys-lru")
	assert.NotContains(t, included, "${MAXMEMORY_POLICY}")
	// Non-placeholder directives are preserved unchanged.
	assert.Contains(t, included, "slowlog-max-len 158")
}

func Test_GenerateConfig_ExternalConfig_GateOff_IncludesVerbatim(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "redis.conf")
	externalPath := filepath.Join(dir, "redis-additional.conf")

	require.NoError(t, os.WriteFile(externalPath, []byte("maxmemory-policy ${MAXMEMORY_POLICY}\n"), 0o644))

	t.Setenv("REDIS_CONFIG_FILE", confPath)
	t.Setenv("EXTERNAL_CONFIG_FILE", externalPath)
	t.Setenv("SETUP_MODE", "standalone")
	t.Setenv("TLS_MODE", "false")
	t.Setenv("MAXMEMORY_POLICY", "allkeys-lru")
	// Gate off (default) — must include the raw file, no expanded copy written.
	os.Unsetenv("EXPAND_EXTERNAL_CONFIG")

	require.NoError(t, GenerateConfig())

	raw, err := os.ReadFile(confPath)
	require.NoError(t, err)
	conf := string(raw)

	// Historical behaviour: include points at the original mount, untouched.
	assert.Contains(t, conf, "include "+externalPath)
	_, statErr := os.Stat(filepath.Join(dir, "redis-additional.expanded.conf"))
	assert.True(t, os.IsNotExist(statErr), "no expanded copy should be written when gate is off")
}

func Test_GenerateConfig_ExternalConfig_MissingVarBecomesEmpty(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "redis.conf")
	externalPath := filepath.Join(dir, "redis-additional.conf")

	require.NoError(t, os.WriteFile(externalPath, []byte("maxmemory-policy ${NOT_SET_VAR}\n"), 0o644))

	t.Setenv("REDIS_CONFIG_FILE", confPath)
	t.Setenv("EXTERNAL_CONFIG_FILE", externalPath)
	t.Setenv("SETUP_MODE", "standalone")
	t.Setenv("TLS_MODE", "false")
	t.Setenv("EXPAND_EXTERNAL_CONFIG", "true")
	os.Unsetenv("NOT_SET_VAR")

	require.NoError(t, GenerateConfig())

	includedRaw, err := os.ReadFile(filepath.Join(dir, "redis-additional.expanded.conf"))
	require.NoError(t, err)
	assert.NotContains(t, string(includedRaw), "${NOT_SET_VAR}")
	assert.Contains(t, string(includedRaw), "maxmemory-policy \n")
}

var updateMyselfIPTests = []struct {
	name      string
	nodesConf string
	newAddr   string
	expected  string
}{
	{
		name: "IPv4 myself address is rewritten",
		nodesConf: `7a6b5f4f99496c97f4e32c30c077aa95cab92664 10.244.0.246:0@16379,,tls-port=6379,shard-id=a03445a0d3f6d405af261041e0cb77a8a176f42b slave b66f2fa597eeda567cf05f3701419be9a3b2f50e 0 1756463509000 1 connected
93ad60e9ce21430683a3534d2c96ab1b8077cfe8 10.244.0.237:0@16379,,tls-port=6379,shard-id=2f177491b895051f91e91e554a2a9da2cd167aeb master - 0 1756463509685 2 connected 5461-10922
b66f2fa597eeda567cf05f3701419be9a3b2f50e 10.244.0.222:0@16379,,tls-port=6379,shard-id=a03445a0d3f6d405af261041e0cb77a8a176f42b myself,master - 0 0 1 connected 0-5460
88456cac1830f3e00f6ab681fb819b4b1d7ad36b 10.244.0.252:0@16379,,tls-port=6379,shard-id=b61110535f09b9c0703517f79da79118fee8d1a4 slave 580e234a8dcd74717c37d01ed8097929c64536ff 0 1756463509691 3 connected
580e234a8dcd74717c37d01ed8097929c64536ff 10.244.0.240:0@16379,,tls-port=6379,shard-id=b61110535f09b9c0703517f79da79118fee8d1a4 master - 0 1756463509583 3 connected 10923-16383
c0fc3c21460fec045775d2dcde220fb26ca668c1 10.244.0.249:0@16379,,tls-port=6379,shard-id=2f177491b895051f91e91e554a2a9da2cd167aeb slave 93ad60e9ce21430683a3534d2c96ab1b8077cfe8 0 1756463509583 2 connected
vars currentEpoch 3 lastVoteEpoch 0
`,
		newAddr: "10.244.0.9",
		expected: `7a6b5f4f99496c97f4e32c30c077aa95cab92664 10.244.0.246:0@16379,,tls-port=6379,shard-id=a03445a0d3f6d405af261041e0cb77a8a176f42b slave b66f2fa597eeda567cf05f3701419be9a3b2f50e 0 1756463509000 1 connected
93ad60e9ce21430683a3534d2c96ab1b8077cfe8 10.244.0.237:0@16379,,tls-port=6379,shard-id=2f177491b895051f91e91e554a2a9da2cd167aeb master - 0 1756463509685 2 connected 5461-10922
b66f2fa597eeda567cf05f3701419be9a3b2f50e 10.244.0.9:0@16379,,tls-port=6379,shard-id=a03445a0d3f6d405af261041e0cb77a8a176f42b myself,master - 0 0 1 connected 0-5460
88456cac1830f3e00f6ab681fb819b4b1d7ad36b 10.244.0.252:0@16379,,tls-port=6379,shard-id=b61110535f09b9c0703517f79da79118fee8d1a4 slave 580e234a8dcd74717c37d01ed8097929c64536ff 0 1756463509691 3 connected
580e234a8dcd74717c37d01ed8097929c64536ff 10.244.0.240:0@16379,,tls-port=6379,shard-id=b61110535f09b9c0703517f79da79118fee8d1a4 master - 0 1756463509583 3 connected 10923-16383
c0fc3c21460fec045775d2dcde220fb26ca668c1 10.244.0.249:0@16379,,tls-port=6379,shard-id=2f177491b895051f91e91e554a2a9da2cd167aeb slave 93ad60e9ce21430683a3534d2c96ab1b8077cfe8 0 1756463509583 2 connected
vars currentEpoch 3 lastVoteEpoch 0
`,
	},
	{
		name: "IPv6 myself address is rewritten",
		nodesConf: `c1d5280a4b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e fd00:177:177::5d3a:6379@16379 master - 0 1789002849590 15 connected 10923-16383
2c14588c4b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e fd00:177:177::5d25:6379@16379 myself,slave 37b8a6f14b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e 0 1789002848000 14 connected
37b8a6f14b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e fd00:177:177::e04:6379@16379 master - 0 1789002849000 14 connected 0-5460
vars currentEpoch 15 lastVoteEpoch 0
`,
		newAddr: "fd00:177:177::5d23",
		expected: `c1d5280a4b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e fd00:177:177::5d3a:6379@16379 master - 0 1789002849590 15 connected 10923-16383
2c14588c4b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e fd00:177:177::5d23:6379@16379 myself,slave 37b8a6f14b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e 0 1789002848000 14 connected
37b8a6f14b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e fd00:177:177::e04:6379@16379 master - 0 1789002849000 14 connected 0-5460
vars currentEpoch 15 lastVoteEpoch 0
`,
	},
	{
		name: "IPv6 myself address with trailing hostname is rewritten",
		nodesConf: `2c14588c4b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e fd00:177:177::5d25:6379@16379,redis-cluster-leader-0.redis-cluster-leader-headless.ns.svc.cluster.local myself,master - 0 0 14 connected 0-5460
vars currentEpoch 14 lastVoteEpoch 0
`,
		newAddr: "fd00:177:177::5d23",
		expected: `2c14588c4b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e fd00:177:177::5d23:6379@16379,redis-cluster-leader-0.redis-cluster-leader-headless.ns.svc.cluster.local myself,master - 0 0 14 connected 0-5460
vars currentEpoch 14 lastVoteEpoch 0
`,
	},
	{
		name: "hostname myself address is rewritten to the announced hostname",
		nodesConf: `2c14588c4b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e old-hostname.ns.svc.cluster.local:6379@16379 myself,master - 0 0 14 connected 0-5460
vars currentEpoch 14 lastVoteEpoch 0
`,
		newAddr: "redis-cluster-leader-0.redis-cluster-leader-headless.ns.svc.cluster.local",
		expected: `2c14588c4b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e redis-cluster-leader-0.redis-cluster-leader-headless.ns.svc.cluster.local:6379@16379 myself,master - 0 0 14 connected 0-5460
vars currentEpoch 14 lastVoteEpoch 0
`,
	},
	{
		name: "myself address already current leaves the file untouched",
		nodesConf: `2c14588c4b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e fd00:177:177::5d23:6379@16379 myself,master - 0 0 14 connected 0-5460
vars currentEpoch 14 lastVoteEpoch 0
`,
		newAddr:  "fd00:177:177::5d23",
		expected: "",
	},
	{
		name: "no myself entry leaves the file untouched",
		nodesConf: `c1d5280a4b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e fd00:177:177::5d3a:6379@16379 master - 0 1789002849590 15 connected 10923-16383
vars currentEpoch 15 lastVoteEpoch 0
`,
		newAddr:  "fd00:177:177::5d23",
		expected: "",
	},
	{
		name: "peer hostname containing myself is not rewritten",
		nodesConf: `c1d5280a4b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e fd00::2:6379@16379,redis-1.myself.svc.cluster.local master - 0 1789002849590 15 connected 10923-16383
2c14588c4b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e fd00::1:6379@16379,redis-0.myself.svc.cluster.local myself,master - 0 0 14 connected 0-5460
vars currentEpoch 15 lastVoteEpoch 0
`,
		newAddr: "fd00::99",
		expected: `c1d5280a4b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e fd00::2:6379@16379,redis-1.myself.svc.cluster.local master - 0 1789002849590 15 connected 10923-16383
2c14588c4b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e fd00::99:6379@16379,redis-0.myself.svc.cluster.local myself,master - 0 0 14 connected 0-5460
vars currentEpoch 15 lastVoteEpoch 0
`,
	},
	{
		name: "IPv4 myself entry without explicit bus port is rewritten",
		nodesConf: `2c14588c4b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e 10.244.0.222:6379 myself,master - 0 0 14 connected 0-5460
vars currentEpoch 14 lastVoteEpoch 0
`,
		newAddr: "10.244.0.9",
		expected: `2c14588c4b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e 10.244.0.9:6379 myself,master - 0 0 14 connected 0-5460
vars currentEpoch 14 lastVoteEpoch 0
`,
	},
	{
		name: "IPv6 myself entry without explicit bus port is rewritten",
		nodesConf: `2c14588c4b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e fd00::1:6379 myself,master - 0 0 14 connected 0-5460
vars currentEpoch 14 lastVoteEpoch 0
`,
		newAddr: "fd00::2",
		expected: `2c14588c4b0e0b0e0b0e0b0e0b0e0b0e0b0e0b0e fd00::2:6379 myself,master - 0 0 14 connected 0-5460
vars currentEpoch 14 lastVoteEpoch 0
`,
	},
}

func Test_updateMyselfIP(t *testing.T) {
	for _, tt := range updateMyselfIPTests {
		t.Run(tt.name, func(t *testing.T) {
			tmpFile := filepath.Join(t.TempDir(), "nodes.conf")
			require.NoError(t, os.WriteFile(tmpFile, []byte(tt.nodesConf), 0o644))

			updated, err := updateMyselfIP(tmpFile, tt.newAddr)
			require.NoError(t, err)

			if tt.expected == "" {
				assert.Nil(t, updated, "no change expected, file must not be rewritten")
				raw, err := os.ReadFile(tmpFile)
				require.NoError(t, err)
				assert.Equal(t, tt.nodesConf, string(raw))
				return
			}

			require.NotNil(t, updated, "expected changes to be made")
			assert.Equal(t, tt.expected, string(updated))

			raw, err := os.ReadFile(tmpFile)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, string(raw))
		})
	}
}

func Test_GenerateConfig_RedisMajorVersionGates(t *testing.T) {
	tests := []struct {
		name              string
		redisMajorVersion string
		expectV7Features  bool
	}{
		{name: "v6 keeps the pre-7 configuration", redisMajorVersion: "v6", expectV7Features: false},
		{name: "v7 enables hostname based clustering", redisMajorVersion: "v7", expectV7Features: true},
		{name: "v8 also enables hostname based clustering", redisMajorVersion: "v8", expectV7Features: true},
		{name: "v10 is not compared lexically", redisMajorVersion: "v10", expectV7Features: true},
		{name: "unparseable version falls back to the v7 default", redisMajorVersion: "latest", expectV7Features: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmp := t.TempDir()
			confPath := filepath.Join(tmp, "redis.conf")

			t.Setenv("REDIS_CONFIG_FILE", confPath)
			t.Setenv("SETUP_MODE", "cluster")
			t.Setenv("NODE_CONF_DIR", tmp)
			t.Setenv("NODEPORT", "false")
			t.Setenv("TLS_MODE", "true")
			t.Setenv("REDIS_TLS_CERT", "/tls/tls.crt")
			t.Setenv("REDIS_TLS_CERT_KEY", "/tls/tls.key")
			t.Setenv("REDIS_MAJOR_VERSION", tt.redisMajorVersion)

			require.NoError(t, GenerateConfig())

			raw, err := os.ReadFile(confPath)
			require.NoError(t, err)
			conf := string(raw)

			if tt.expectV7Features {
				assert.Contains(t, conf, "cluster-preferred-endpoint-type hostname")
				// cluster-announce-hostname is only written when the FQDN lookup
				// succeeds, which is environment dependent, so it is not asserted here.
			} else {
				assert.NotContains(t, conf, "cluster-preferred-endpoint-type")
				assert.NotContains(t, conf, "cluster-announce-hostname")
			}
		})
	}
}

func Test_validateACLDefaultUser(t *testing.T) {
	tests := []struct {
		name     string
		acl      string
		password string
		wantErr  string
	}{
		{name: "plaintext password matches", acl: "user alice on >alicepass ~* &* +@all\nuser default on >secret ~* &* +@all\n", password: "secret"},
		{name: "sha256 hash matches", acl: "user default on #2bb80d537b1da3e38bd30361aa855686bde0eacd7162fef6a25fe97bf527a25b ~* &* +@all\n", password: "secret"},
		{name: "trailing newline from secret is trimmed", acl: "user default on >secret ~* &* +@all\n", password: "secret\n"},
		{name: "quoted arguments skip password comparison", acl: "user default on \">my secret\" ~* &* +@all\n", password: "other"},
		{name: "empty password skips validation", acl: "user alice on >alicepass ~* &* +@all\n", password: ""},
		{name: "file missing", password: "secret", wantErr: "not readable"},
		{name: "default user missing", acl: "user alice on >alicepass ~* &* +@all\n", password: "secret", wantErr: "does not define the default user"},
		{name: "default user nopass", acl: "user default on nopass ~* &* +@all\n", password: "secret", wantErr: "must define the default user as on with a password"},
		{name: "default user off", acl: "user default off >secret ~* &* +@all\n", password: "secret", wantErr: "must define the default user as on with a password"},
		{name: "default user without on", acl: "user default >secret ~* &* +@all\n", password: "secret", wantErr: "must define the default user as on with a password"},
		{name: "password mismatch", acl: "user default on >wrong ~* &* +@all\n", password: "secret", wantErr: "does not match"},
		{name: "resetpass after password", acl: "user default on >secret resetpass ~* &* +@all\n", password: "secret", wantErr: "must define the default user as on with a password"},
		{name: "password removed again", acl: "user default on >secret <secret ~* &* +@all\n", password: "secret", wantErr: "must define the default user as on with a password"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "user.acl")
			if tt.acl != "" {
				require.NoError(t, os.WriteFile(path, []byte(tt.acl), 0o600))
			}

			err := validateACLDefaultUser(path, tt.password)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.NotContains(t, err.Error(), "secret")
		})
	}
}

func Test_GenerateConfig_ACLMode_RejectsMissingDefaultUser(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "redis.conf")
	aclPath := filepath.Join(dir, "user.acl")
	require.NoError(t, os.WriteFile(aclPath, []byte("user alice on >alicepass ~* &* +@all\n"), 0o600))

	t.Setenv("REDIS_CONFIG_FILE", confPath)
	t.Setenv("SETUP_MODE", "standalone")
	t.Setenv("TLS_MODE", "false")
	t.Setenv("ACL_MODE", "true")
	t.Setenv("ACL_FILE_PATH", aclPath)
	t.Setenv("REDIS_PASSWORD", "secret")

	require.Error(t, GenerateConfig())
	assert.NoFileExists(t, confPath)
}

func TestGenerateConfigClusterReplicaAnnouncement(t *testing.T) {
	for _, nodeport := range []string{"false", "true"} {
		t.Run("nodeport="+nodeport, func(t *testing.T) {
			dir := t.TempDir()
			conf := filepath.Join(dir, "redis.conf")
			external := filepath.Join(dir, "external.conf")
			require.NoError(t, os.WriteFile(external, []byte("replica-announce-ip 192.0.2.99\n"), 0o600))
			t.Setenv("REDIS_CONFIG_FILE", conf)
			t.Setenv("EXTERNAL_CONFIG_FILE", external)
			t.Setenv("EXPAND_EXTERNAL_CONFIG", "false")
			t.Setenv("SETUP_MODE", "cluster")
			t.Setenv("NODEPORT", nodeport)
			t.Setenv("HOST_IP", "192.0.2.20")
			t.Setenv("NODE_CONF_DIR", dir)

			require.NoError(t, GenerateConfig())
			raw, err := os.ReadFile(conf)
			require.NoError(t, err)
			before, _, found := strings.Cut(string(raw), "\ninclude "+external)
			require.True(t, found)
			if nodeport == "true" {
				assert.Contains(t, before, "\ncluster-announce-ip 192.0.2.20")
				assert.NotContains(t, before, "\nreplica-announce-ip ")
				return
			}
			_, address, found := strings.Cut(before, "\ncluster-announce-ip ")
			if !found {
				assert.NotContains(t, before, "\nreplica-announce-ip ")
				t.Skip("no local address available for positive announcement check")
			}
			ip, _, _ := strings.Cut(address, "\n")
			assert.Contains(t, before, "\nreplica-announce-ip "+ip)
		})
	}
}
