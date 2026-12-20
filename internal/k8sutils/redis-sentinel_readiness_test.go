package k8sutils

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	common "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rsvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redissentinel/v1beta2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func sentinelWithConfig() *rsvb2.RedisSentinel {
	return &rsvb2.RedisSentinel{
		Spec: rsvb2.RedisSentinelSpec{
			RedisSentinelConfig: &rsvb2.RedisSentinelConfig{
				RedisSentinelConfig: common.RedisSentinelConfig{
					RedisReplicationName: "my-replication",
					MasterGroupName:      "myMaster",
				},
			},
		},
	}
}

func renderedSentinelProbes(t *testing.T, sentinel *rsvb2.RedisSentinel) (*corev1.Probe, *corev1.Probe) {
	t.Helper()
	params, err := generateRedisSentinelContainerParams(context.TODO(), nil, sentinel, sentinel.Spec.ReadinessProbe, sentinel.Spec.LivenessProbe, nil)
	require.NoError(t, err)
	containers := generateContainerDef("sentinel", params, false, false, false, nil, nil, nil, nil)
	return containers[0].ReadinessProbe, containers[0].LivenessProbe
}

func probeScript(t *testing.T, probe *corev1.Probe) string {
	t.Helper()
	require.NotNil(t, probe)
	require.NotNil(t, probe.Exec)
	require.Len(t, probe.Exec.Command, 3)
	return probe.Exec.Command[2]
}

func TestSentinelDefaultReadinessChecksMonitoredMaster(t *testing.T) {
	readiness, liveness := renderedSentinelProbes(t, sentinelWithConfig())

	assert.Contains(t, probeScript(t, readiness), `sentinel get-master-addr-by-name "${MASTER_GROUP_NAME}"`)
	assert.Contains(t, probeScript(t, liveness), `[ "$RESP" = "PONG" ]`)
	assert.NotContains(t, probeScript(t, liveness), "get-master-addr-by-name")
}

func TestSentinelReadinessKeepsUserProbeTimings(t *testing.T) {
	sentinel := sentinelWithConfig()
	sentinel.Spec.ReadinessProbe = &corev1.Probe{InitialDelaySeconds: 5, PeriodSeconds: 7}

	readiness, _ := renderedSentinelProbes(t, sentinel)

	assert.Equal(t, int32(5), readiness.InitialDelaySeconds)
	assert.Equal(t, int32(7), readiness.PeriodSeconds)
	assert.Contains(t, probeScript(t, readiness), "get-master-addr-by-name")
	assert.Nil(t, sentinel.Spec.ReadinessProbe.Exec, "the CR probe must not be modified")
}

func TestSentinelReadinessKeepsUserHandler(t *testing.T) {
	sentinel := sentinelWithConfig()
	userCommand := []string{"sh", "-c", "custom-check"}
	sentinel.Spec.ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: userCommand}}}

	readiness, _ := renderedSentinelProbes(t, sentinel)

	assert.Equal(t, userCommand, readiness.Exec.Command)
}

func TestSentinelWithoutReplicationKeepsPingReadiness(t *testing.T) {
	readiness, _ := renderedSentinelProbes(t, &rsvb2.RedisSentinel{})

	assert.Contains(t, probeScript(t, readiness), `[ "$RESP" = "PONG" ]`)
	assert.NotContains(t, probeScript(t, readiness), "get-master-addr-by-name")
}

func TestSentinelReadinessTLSFlags(t *testing.T) {
	sentinel := sentinelWithConfig()
	sentinel.Spec.TLS = &common.TLSConfig{CaCertFile: "ca.crt", CertKeyFile: "tls.crt", KeyFile: "tls.key"}

	readiness, _ := renderedSentinelProbes(t, sentinel)

	assert.Contains(t, probeScript(t, readiness), `--tls --cert ${REDIS_TLS_CERT} --key ${REDIS_TLS_CERT_KEY}`)
}

// TestSentinelReadinessScript runs the rendered readiness script against a
// stub redis-cli that prints what a Sentinel would answer.
func TestSentinelReadinessScript(t *testing.T) {
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	readiness, _ := renderedSentinelProbes(t, sentinelWithConfig())
	script := probeScript(t, readiness)

	cases := []struct {
		name   string
		reply  string
		exit   int
		wantOK bool
	}{
		{name: "master IP", reply: "10.0.0.12\n6379\n", wantOK: true},
		{name: "master hostname", reply: "my-replication-0.my-replication-headless.ns.svc.cluster.local\n6379\n", wantOK: true},
		{name: "bootstrap address", reply: "0.0.0.0\n6379\n"},
		{name: "IPv6 unspecified address", reply: "::\n6379\n"},
		{name: "unknown master group", reply: "\n"},
		{name: "authentication error", reply: "NOAUTH Authentication required.\n"},
		{name: "error reply", reply: "ERR No such master with that name\n"},
		{name: "non-numeric port", reply: "10.0.0.12\nport\n"},
		{name: "sentinel unreachable", reply: "", exit: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			replyFile := filepath.Join(bin, "reply")
			require.NoError(t, os.WriteFile(replyFile, []byte(tc.reply), 0o600))
			stub := "#!/bin/sh\ncat " + replyFile + "\nexit " + map[bool]string{true: "1", false: "0"}[tc.exit != 0] + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(bin, "redis-cli"), []byte(stub), 0o700)) //nolint:gosec // test stub must be executable

			cmd := exec.CommandContext(t.Context(), shell, "-ec", script) //nolint:gosec // runs the rendered probe script
			cmd.Dir = bin
			cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "SENTINEL_PORT=26379", "MASTER_GROUP_NAME=myMaster"}
			out, err := cmd.CombinedOutput()
			if tc.wantOK {
				assert.NoError(t, err, "output: %s", strings.TrimSpace(string(out)))
			} else {
				assert.Error(t, err, "output: %s", strings.TrimSpace(string(out)))
			}
		})
	}
}
