package k8sutils

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const preStopRedisCLI = `#!/bin/sh
printf '%s\n' "$* auth=$REDISCLI_AUTH" >> "$CLI_TRACE"
case "$*" in
    *"info replication")
        if [ -f "$FAILOVER_TRACE" ]; then
            echo "demotion checked" >&2
            echo "role:slave"
        else
            printf '%s\n' "$REPLICATION_INFO"
        fi
        ;;
    *"cluster nodes")
        printf '%s\n' "$CLUSTER_NODES"
        exit "$TOPOLOGY_STATUS"
        ;;
    *"cluster failover")
        : > "$FAILOVER_TRACE"
        printf '%s\n' "$FAILOVER_REPLY"
        ;;
    *) exit 2 ;;
esac
`

const (
	loopbackInfo    = "role:master\nslave0:ip=127.0.0.6,port=6379,state=online,offset=100,lag=0"
	preStopMaster   = "local 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-5460"
	preStopReplica  = "replica 10.0.0.2:6379@16379 slave local 0 0 1 connected"
	badLeadingIPv6  = "leading :fd00::5:6380@16380 slave local 0 0 1 connected\n"
	badTrailingIPv6 = "trailing fd00::5::6380@16380 slave local 0 0 1 connected\n"
)

const preStopUnsuitable = `other 10.0.0.3:6379@16379 slave other-master 0 0 1 connected
down 10.0.0.4:6379@16379 slave local 0 0 1 disconnected
failed 10.0.0.5:6379@16379 slave,fail local 0 0 1 connected
suspected 10.0.0.6:6379@16379 slave,fail? local 0 0 1 connected
unknown :0@0 slave,noaddr local 0 0 1 connected
missing-host :6379@16379 slave local 0 0 1 connected
bad-port 10.0.0.7:65536@16379 slave local 0 0 1 connected
bad-ip 10.0.0.256:6379@16379 slave local 0 0 1 connected
bad-ipv6 fd00:::5:6379@16379 slave local 0 0 1 connected
loopback 127.0.0.2:6379@16379 slave local 0 0 1 connected
loopback-v6 [0:0:0:0:0:0:0:1]:6379@16379 slave local 0 0 1 connected
mapped-loopback ::ffff:7f00:1:6379@16379 slave local 0 0 1 connected
`

const preStopDirectInfo = `role:master
slave0:ip=10.0.0.2,port=6379,state=online,offset=100,lag=0
slave1:ip=127.0.0.6,port=6379,state=online,offset=90,lag=0
slave2:ip=10.0.0.3,port=6384,state=online,offset=200,lag=0
slave3:ip=10.0.0.4,port=6379,state=online,offset=150,lag=0`
const preStopTLSArgs = "--tls --cert /tls/cert --key /tls/key --cacert /tls/ca"

type clusterPreStopCase struct {
	name          string
	replication   string
	redisPort     string
	topology      string
	topologyError bool
	tls           bool
	rejected      bool
	wantLookup    bool
	wantEndpoint  string
}

func TestClusterPreStopReplicaEndpoint(t *testing.T) {
	tests := []clusterPreStopCase{
		{name: "loopback", topology: preStopReplica + "\n" + preStopMaster, wantLookup: true, wantEndpoint: "-h 10.0.0.2 -p 6379"},
		{name: "manual failover with nofailover replica", topology: preStopMaster + "\n" + "replica 10.0.0.9:6379@16379 slave,nofailover local 0 0 1 connected", wantLookup: true, wantEndpoint: "-h 10.0.0.9 -p 6379"},
		{name: "malformed IPv6 before compressed replica", topology: preStopMaster + "\n" + badLeadingIPv6 + badTrailingIPv6 + "replica fd00::7:6380@16380 slave local 0 0 1 connected", wantLookup: true, wantEndpoint: "-h fd00::7 -p 6380"},
		{name: "malformed IPv6 before uncompressed replica", topology: preStopMaster + "\n" + badTrailingIPv6 + badLeadingIPv6 + "replica fd00:0:0:0:0:0:0:7:6380@16380 slave local 0 0 1 connected", wantLookup: true, wantEndpoint: "-h fd00:0:0:0:0:0:0:7 -p 6380"},
		{name: "direct keeps highest offset and configured port", replication: preStopDirectInfo, redisPort: "6381", wantEndpoint: "-h 10.0.0.3 -p 6381"},
		{name: "direct with TLS", replication: preStopDirectInfo, tls: true, wantEndpoint: "-h 10.0.0.3 -p 6379"},
		{name: "direct localhost", replication: strings.Replace(loopbackInfo, "127.0.0.6", "localhost", 1), topology: preStopReplica + "\n" + preStopMaster, wantEndpoint: "-h localhost -p 6379"},
		{name: "direct localhost with trailing dot", replication: strings.Replace(loopbackInfo, "127.0.0.6", "localhost.", 1), wantEndpoint: "-h localhost. -p 6379"},
		{name: "direct invalid IPv4 loopback octet", replication: strings.Replace(loopbackInfo, "127.0.0.6", "127.0.0.256", 1), wantEndpoint: "-h 127.0.0.256 -p 6379"},
		{name: "filters unsuitable candidates", topology: preStopUnsuitable + preStopReplica + "\n" + preStopMaster, wantLookup: true, wantEndpoint: "-h 10.0.0.2 -p 6379"},
		{name: "no suitable candidate", topology: preStopUnsuitable + preStopMaster, wantLookup: true},
		{name: "missing local master", topology: preStopReplica, wantLookup: true},
		{name: "Redis rejects topology command", topology: "NOPERM this user has no permissions", wantLookup: true},
		{name: "failed topology command with partial output", topology: preStopReplica + "\n" + preStopMaster, topologyError: true, wantLookup: true},
		{name: "unbracketed IPv6 with TLS and custom port", topology: preStopMaster + "\n" + "replica fd00::5:6380@16380,replica.example slave local 0 0 1 connected", tls: true, wantLookup: true, wantEndpoint: "-h fd00::5 -p 6380"},
		{name: "bracketed IPv6", topology: preStopMaster + "\n" + "replica [fd00::5]:6380@16380 slave local 0 0 1 connected", wantLookup: true, wantEndpoint: "-h fd00::5 -p 6380"},
		{name: "native IPv6 with ffff before mapped position", topology: preStopMaster + "\n" + "replica ::ffff:1:2:3:6380@16380 slave local 0 0 1 connected", wantLookup: true, wantEndpoint: "-h ::ffff:1:2:3 -p 6380"},
		{name: "rejected failover", topology: preStopReplica + "\n" + preStopMaster, rejected: true, wantLookup: true, wantEndpoint: "-h 10.0.0.2 -p 6379"},
		{name: "local replica skips failover", replication: "role:slave"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			output, calls := runClusterPreStop(t, tc)
			assertClusterPreStopCalls(t, tc, calls)
			switch {
			case tc.rejected:
				assert.Equal(t, "preStop: cluster failover declined: ERR failover declined\n", output)
			case tc.wantEndpoint != "":
				assert.Equal(t, "demotion checked\n", output)
			default:
				assert.Empty(t, output)
			}
		})
	}
}

func runClusterPreStop(t *testing.T, tc clusterPreStopCase) (output, calls string) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "redis-cli"), []byte(preStopRedisCLI), 0o755))

	replication := tc.replication
	if replication == "" {
		replication = loopbackInfo
	}
	topologyStatus := "0"
	if tc.topologyError {
		topologyStatus = "1"
	}
	failoverReply := "OK"
	if tc.rejected {
		failoverReply = "ERR failover declined"
	}
	auth := ""
	if tc.tls {
		auth = "password\r\n"
	}
	trace := filepath.Join(dir, "redis-cli.log")
	redisPort := tc.redisPort
	if redisPort == "" {
		redisPort = "6379"
	}
	script := GeneratePreStopCommand(PreStopConfig{Role: "cluster", EnableTLS: tc.tls, WaitSeconds: 5})
	cmd := exec.CommandContext(t.Context(), "sh", "-c", script)
	cmd.Env = append(os.Environ(),
		"PATH="+dir+":"+os.Getenv("PATH"), "REDIS_PORT="+redisPort, "REDISCLI_AUTH="+auth,
		"REDIS_TLS_CERT=/tls/cert", "REDIS_TLS_CERT_KEY=/tls/key", "REDIS_TLS_CA_CERT=/tls/ca",
		"REPLICATION_INFO="+replication, "CLUSTER_NODES="+tc.topology,
		"TOPOLOGY_STATUS="+topologyStatus, "FAILOVER_REPLY="+failoverReply,
		"CLI_TRACE="+trace, "FAILOVER_TRACE="+filepath.Join(dir, "failover"))
	result, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", result)
	traceBytes, err := os.ReadFile(trace)
	require.NoError(t, err)
	return string(result), string(traceBytes)
}

func assertClusterPreStopCalls(t *testing.T, tc clusterPreStopCase, calls string) {
	t.Helper()
	wantAuth, wantTLS := "", ""
	if tc.tls {
		wantAuth, wantTLS = "password", " "+preStopTLSArgs
		assert.Equal(t, strings.Count(calls, "\n"), strings.Count(calls, wantTLS+" "))
	}
	assert.Equal(t, strings.Count(calls, "\n"), strings.Count(calls, " auth="+wantAuth+"\n"))
	lookups := strings.Count(calls, " cluster nodes auth=")
	if tc.wantLookup {
		assert.Equal(t, 1, lookups)
	} else {
		assert.Zero(t, lookups)
	}
	attempts := strings.Count(calls, " cluster failover auth=")
	if tc.wantEndpoint == "" {
		assert.Zero(t, attempts)
		return
	}
	assert.Equal(t, 1, attempts)
	assert.Contains(t, "\n"+calls, "\n"+tc.wantEndpoint+wantTLS+" cluster failover auth="+wantAuth+"\n")
}
