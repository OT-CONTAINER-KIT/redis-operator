package k8sutils

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	common "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	rvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redis/v1beta2"
	rrvb2 "github.com/OT-CONTAINER-KIT/redis-operator/api/redisreplication/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/consts"
	controllercommon "github.com/OT-CONTAINER-KIT/redis-operator/internal/controller/common"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/features"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/testutil"
	"github.com/banzaicloud/k8s-objectmatcher/patch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	apimachinerytypes "k8s.io/apimachinery/pkg/types"
	k8sClientFake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

func TestGenerateAuthAndTLSArgs(t *testing.T) {
	tests := []struct {
		name        string
		enableTLS   bool
		expectedTLS string
	}{
		{"NoAuthNoTLS", false, ""},
		{"AuthOnly", false, ""},
		{"TLSOnly", true, " --tls --cert \"${REDIS_TLS_CERT}\" --key \"${REDIS_TLS_CERT_KEY}\"${REDIS_TLS_CA_CERT:+ --cacert \"${REDIS_TLS_CA_CERT}\"}"},
		{"AuthAndTLS", true, " --tls --cert \"${REDIS_TLS_CERT}\" --key \"${REDIS_TLS_CERT_KEY}\"${REDIS_TLS_CA_CERT:+ --cacert \"${REDIS_TLS_CA_CERT}\"}"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tlsArgs := GenerateTLSArgs(tt.enableTLS)
			if tlsArgs != tt.expectedTLS {
				t.Errorf("expected TLS args %q, got %q", tt.expectedTLS, tlsArgs)
			}
		})
	}
}

func TestStorageHasVolumeClaimTemplate(t *testing.T) {
	tests := []struct {
		name    string
		storage *common.Storage
		want    bool
	}{
		{"nil storage", nil, false},
		{"empty VolumeClaimTemplate", &common.Storage{}, false},
		{"only volumeMount", &common.Storage{
			VolumeMount: common.AdditionalVolume{
				Volume:    []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
				MountPath: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}},
			},
		}, false},
		{"with AccessModes", &common.Storage{
			VolumeClaimTemplate: corev1.PersistentVolumeClaim{
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				},
			},
		}, true},
		{"with Resources.Requests", &common.Storage{
			VolumeClaimTemplate: corev1.PersistentVolumeClaim{
				Spec: corev1.PersistentVolumeClaimSpec{
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse("1Gi"),
						},
					},
				},
			},
		}, true},
		{"with StorageClassName", &common.Storage{
			VolumeClaimTemplate: corev1.PersistentVolumeClaim{
				Spec: corev1.PersistentVolumeClaimSpec{
					StorageClassName: ptr.To("standard"),
				},
			},
		}, true},
		{"with VolumeName", &common.Storage{
			VolumeClaimTemplate: corev1.PersistentVolumeClaim{
				Spec: corev1.PersistentVolumeClaimSpec{
					VolumeName: "pv-data",
				},
			},
		}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := storageHasVolumeClaimTemplate(tt.storage)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestGeneratePreStopCommand(t *testing.T) {
	sentinelCfg := PreStopConfig{
		Role:               "replication",
		EnableTLS:          true,
		SentinelService:    "my-replication-s-hl",
		SentinelMasterName: "mymaster",
		SentinelPort:       26379,
		WaitSeconds:        20,
	}

	tests := []struct {
		name        string
		cfg         PreStopConfig
		expectEmpty bool
	}{
		{"ClusterRole", PreStopConfig{Role: "cluster", EnableTLS: true, WaitSeconds: 20}, false},
		{"ReplicationWithSentinel", sentinelCfg, false},
		// Embedded Sentinel disabled => no service => no hook, so master
		// terminations of non-Sentinel replication never block on a missing svc.
		{"ReplicationWithoutSentinel", PreStopConfig{Role: "replication", EnableTLS: true}, true},
		{"SentinelRole", PreStopConfig{Role: "sentinel"}, true},
		{"StandaloneRole", PreStopConfig{Role: "standalone"}, true},
		{"UnknownRole", PreStopConfig{Role: "unknown"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := GeneratePreStopCommand(tt.cfg)
			if (result == "") != tt.expectEmpty {
				t.Errorf("expected empty: %v, got: %q", tt.expectEmpty, result)
			}
			// Every generated hook must sanitize REDISCLI_AUTH before the
			// first redis-cli call: secrets commonly carry a trailing newline
			// that the server-side password never has (see redisCLIAuthSanitizer).
			if result != "" && !strings.Contains(result, redisCLIAuthSanitizer) {
				t.Errorf("preStop script missing REDISCLI_AUTH sanitizer:\n%s", result)
			}
		})
	}
}

func TestGenerateContainerDefAddsMaxMemoryEnv(t *testing.T) {
	percent := 80
	memLimit := resource.MustParse("512Mi")
	containers := generateContainerDef(
		"redis",
		containerParameters{
			Role:  "redis",
			Image: "redis:latest",
			Resources: &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceMemory: memLimit,
				},
			},
			MaxMemoryPercentOfLimit: &percent,
		},
		false,
		false,
		false,
		nil,
		nil,
		nil,
		nil,
	)

	require.Len(t, containers, 1)
	expectedValue := strconv.FormatInt(memLimit.Value()*int64(percent)/100, 10)
	assert.Contains(t, containers[0].Env, corev1.EnvVar{Name: consts.ENV_KEY_REDIS_MAX_MEMORY, Value: expectedValue})
}

func TestGenerateReplicationPreStopContent(t *testing.T) {
	cfg := PreStopConfig{
		Role:               "replication",
		EnableTLS:          false,
		SentinelService:    "my-replication-s-hl",
		SentinelMasterName: "customMaster",
		SentinelPort:       26379,
		WaitSeconds:        20,
	}

	script := GeneratePreStopCommand(cfg)
	require.NotEmpty(t, script)

	// Discovery, probing, and failover target the injected service, port, and
	// master group rather than values derived in shell, and share one deadline
	// with the demotion wait.
	assert.Contains(t, script, `SENTINEL_SERVICE="my-replication-s-hl"`)
	assert.Contains(t, script, `getent ahosts "$SENTINEL_SERVICE"`)
	assert.Contains(t, script, `sentinel_cli -h "$SENTINEL_HOST" -p 26379 SENTINEL GET-MASTER-ADDR-BY-NAME customMaster`)
	assert.Contains(t, script, `sentinel_cli -h "$SENTINEL_TARGET" -p 26379 SENTINEL FAILOVER customMaster`)
	assert.Contains(t, script, "DEADLINE=$(( $(date +%s) + 20 ))")
	// Sentinel declining the failover (-NOGOODSLAVE, -INPROGRESS) must skip the
	// wait instead of burning the whole grace budget on a demotion that is
	// never coming.
	assert.Contains(t, script, "FAILOVER_RESULT=$(")
	assert.Contains(t, script, "OK*) ;;")
	assert.Less(t, strings.Index(script, "DEADLINE="), strings.Index(script, "SENTINEL GET-MASTER-ADDR-BY-NAME"),
		"the shared deadline must be computed before probing Sentinels")
	assert.Less(t, strings.Index(script, "SENTINEL GET-MASTER-ADDR-BY-NAME"), strings.Index(script, "SENTINEL FAILOVER"),
		"Sentinels must be probed read-only before triggering failover")
	assert.Less(t, strings.Index(script, "SENTINEL FAILOVER"), strings.Index(script, `while [ "$(date +%s)" -lt "$DEADLINE" ]; do`),
		"the demotion wait must follow the failover")

	// No shell-side derivation of the service name or master group remains.
	assert.NotContains(t, script, "CR_NAME")
	assert.NotContains(t, script, "${CR_NAME}-s-hl")
	assert.NotContains(t, script, "FAILOVER mymaster")
	// Aligned with the cluster hook, which does not pass --no-auth-warning.
	assert.NotContains(t, script, "--no-auth-warning")
}

func TestGenerateClusterPreStopContent(t *testing.T) {
	script := GeneratePreStopCommand(PreStopConfig{
		Role:        "cluster",
		EnableTLS:   false,
		WaitSeconds: 25,
	})
	require.NotEmpty(t, script)

	// The hook still triggers a failover to the best slave...
	assert.Contains(t, script, `redis-cli -h "$BEST_SLAVE" -p ${REDIS_PORT}  cluster failover 2>&1`)
	// ...then waits for the local node to be demoted so the kubelet does not
	// SIGKILL the old master mid-failover. The wait is bounded by WaitSeconds
	// and by a wall-clock deadline, not an iteration count: counting iterations
	// bounds the wait from below, which is the wrong direction for a hook that
	// must return before terminationGracePeriodSeconds.
	assert.Contains(t, script, "DEADLINE=$(( $(date +%s) + 25 ))")
	assert.Contains(t, script, `while [ "$(date +%s)" -lt "$DEADLINE" ]; do`)
	assert.Contains(t, script, `awk -F: '/role:slave/ {print "slave"}'`)

	// Redis declines a manual failover routinely (replica link down, slots
	// already resharded away, lost election). Waiting anyway burns the whole
	// budget and halves the SIGTERM shutdown window, so the wait is gated on
	// the reply.
	assert.Contains(t, script, "FAILOVER_RESULT=$(")
	assert.Contains(t, script, "OK*) ;;")
	assert.Contains(t, script, "exit 0")

	// The nine positional Sprintf arguments are all strings but one, so go vet
	// cannot catch a mis-ordering. Pin the order explicitly.
	assert.Less(t, strings.Index(script, "BEST_SLAVE=$("), strings.Index(script, "cluster failover"),
		"the best slave must be selected before the failover is triggered")
	assert.Less(t, strings.Index(script, "cluster failover"), strings.Index(script, "FAILOVER_RESULT"+`" in`),
		"the failover result must be inspected after the failover is triggered")
	assert.Less(t, strings.Index(script, "cluster failover"), strings.Index(script, "DEADLINE="),
		"the demotion wait must follow the failover, never precede it")
}

func TestGenerateClusterPreStopThreadsTLSIntoEveryCall(t *testing.T) {
	script := GeneratePreStopCommand(PreStopConfig{
		Role:        "cluster",
		EnableTLS:   true,
		WaitSeconds: 25,
	})
	require.NotEmpty(t, script)

	tlsArgs := GenerateTLSArgs(true)
	// Every redis-cli invocation in the hook must carry the TLS flags -- one
	// that does not simply fails against a TLS-only Redis, silently skipping
	// the failover or the demotion wait it guards.
	for _, want := range []string{
		fmt.Sprintf(`ROLE=$(redis-cli -h $(hostname) -p ${REDIS_PORT} %s info replication`, tlsArgs),
		fmt.Sprintf(`BEST_SLAVE=$(redis-cli -h $(hostname) -p ${REDIS_PORT} %s info replication`, tlsArgs),
		fmt.Sprintf(`redis-cli -h "$BEST_SLAVE" -p ${REDIS_PORT} %s cluster failover`, tlsArgs),
		fmt.Sprintf(`NEW_ROLE=$(redis-cli -h $(hostname) -p ${REDIS_PORT} %s info replication`, tlsArgs),
	} {
		assert.Contains(t, script, want)
	}
	assert.Equal(t, 4, strings.Count(script, "--tls --cert"), "every redis-cli call should be TLS-enabled")
}

// TestClusterPreStopFailsOverToBestReplica runs the cluster hook in a real shell
// against a fake redis-cli that records which replica receives CLUSTER FAILOVER.
func TestClusterPreStopFailsOverToBestReplica(t *testing.T) {
	tests := []struct {
		name  string
		other string
		best  string
	}{
		{"IPv4", "10.244.1.15", "10.244.2.7"},
		{"IPv6", "fd00:10:96::a", "fd00:10:96::b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			binDir, state := t.TempDir(), t.TempDir()
			writeFakeShellTool(t, binDir, "redis-cli", fmt.Sprintf(`#!/bin/sh
case "$*" in
  *"info replication"*)
    if [ -f "$STATE/failovers" ]; then printf 'role:slave\r\n'; exit 0; fi
    printf 'role:master\r\nconnected_slaves:2\r\n'
    printf 'slave0:ip=%s,port=6379,state=online,offset=100,lag=0\r\n'
    printf 'slave1:ip=%s,port=6379,state=online,offset=200,lag=0\r\n'
    ;;
  *"cluster failover"*) echo "$2" >> "$STATE/failovers"; echo OK ;;
esac
`, tt.other, tt.best))

			out, err := runPreStopScript(t, binDir, state, GeneratePreStopCommand(PreStopConfig{Role: "cluster", WaitSeconds: 5}))

			require.NoError(t, err, string(out))
			failovers, readErr := os.ReadFile(filepath.Join(state, "failovers"))
			require.NoError(t, readErr)
			assert.Equal(t, tt.best+"\n", string(failovers), "the failover must go to the replica with the highest offset")
		})
	}
}

func TestGenerateReplicationPreStopTLS(t *testing.T) {
	tests := []struct {
		name         string
		enableTLS    bool
		wantProbe    string
		wantFailover string
		wantTLSCalls int
	}{
		{
			name:         "without TLS",
			enableTLS:    false,
			wantProbe:    `PROBE_OUT=$(sentinel_cli -h "$SENTINEL_HOST" -p 26379 SENTINEL GET-MASTER-ADDR-BY-NAME mymaster 2>&1)`,
			wantFailover: `FAILOVER_RESULT=$(sentinel_cli -h "$SENTINEL_TARGET" -p 26379 SENTINEL FAILOVER mymaster 2>&1)`,
		},
		{
			// The embedded Sentinel only listens on TLS and requires a client
			// certificate, so both the probe and failover calls need the same
			// flags as the local calls or the hook never fails over.
			name:         "with TLS",
			enableTLS:    true,
			wantProbe:    `PROBE_OUT=$(sentinel_cli -h "$SENTINEL_HOST" -p 26379` + GenerateTLSArgs(true) + ` SENTINEL GET-MASTER-ADDR-BY-NAME mymaster 2>&1)`,
			wantFailover: `FAILOVER_RESULT=$(sentinel_cli -h "$SENTINEL_TARGET" -p 26379` + GenerateTLSArgs(true) + ` SENTINEL FAILOVER mymaster 2>&1)`,
			wantTLSCalls: 4,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			script := GeneratePreStopCommand(PreStopConfig{
				Role:               "replication",
				EnableTLS:          tt.enableTLS,
				SentinelService:    "my-replication-s-hl",
				SentinelMasterName: "mymaster",
				SentinelPort:       26379,
				WaitSeconds:        20,
			})

			assert.Contains(t, script, tt.wantProbe)
			assert.Contains(t, script, tt.wantFailover)
			// The local ROLE check, the Sentinel probe, the failover, and the demotion wait.
			assert.Equal(t, tt.wantTLSCalls, strings.Count(script, "--tls --cert"))
			if !tt.enableTLS {
				assert.NotContains(t, script, "--tls")
				assert.NotContains(t, script, "REDIS_TLS_")
			}
		})
	}
}

func TestGenerateContainerDefSentinelAuthEnv(t *testing.T) {
	sentinelSecret := &common.ExistingPasswordSecret{Name: ptr.To("sentinel-secret"), Key: ptr.To("password")}
	wantEnv := corev1.EnvVar{
		Name: sentinelCLIAuthEnv,
		ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "sentinel-secret"},
				Key:                  "password",
			},
		},
	}
	tests := []struct {
		name    string
		params  containerParameters
		wantSet bool
	}{
		{
			name: "replication with embedded sentinel and sentinel password",
			params: containerParameters{
				Role: "replication", SentinelService: "my-replication-s-hl", SentinelMasterName: "mymaster",
				SentinelPasswordSecret: sentinelSecret,
			},
			wantSet: true,
		},
		{
			name: "replication with embedded sentinel without sentinel password",
			params: containerParameters{
				Role: "replication", SentinelService: "my-replication-s-hl", SentinelMasterName: "mymaster",
			},
		},
		{
			// No Sentinel service means no hook, so nothing reads the variable.
			name:   "replication without sentinel",
			params: containerParameters{Role: "replication", SentinelPasswordSecret: sentinelSecret},
		},
		{
			name:   "cluster",
			params: containerParameters{Role: "cluster", SentinelPasswordSecret: sentinelSecret},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.params.Image = "redis:latest"
			containers := generateContainerDef("redis", tt.params, false, false, false, nil, nil, nil, nil)
			require.NotEmpty(t, containers)
			if tt.wantSet {
				assert.Contains(t, containers[0].Env, wantEnv)
				return
			}
			for _, env := range containers[0].Env {
				assert.NotEqual(t, sentinelCLIAuthEnv, env.Name)
			}
		})
	}
}

// TestSentinelCLIAuth runs sentinel_cli in a real shell against a fake
// redis-cli that reports the REDISCLI_AUTH it was started with.
func TestSentinelCLIAuth(t *testing.T) {
	binDir := t.TempDir()
	fakeCLI := `#!/bin/sh
if [ -n "${REDISCLI_AUTH+x}" ]; then echo "auth=[$REDISCLI_AUTH]"; else echo "auth unset"; fi
echo "args=$*"
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "redis-cli"), []byte(fakeCLI), 0o755))

	tests := []struct {
		name     string
		env      []string
		wantAuth string
	}{
		{
			// Distinct passwords: Sentinel must get its own, trimmed like REDISCLI_AUTH.
			name:     "sentinel password replaces the redis password",
			env:      []string{"REDISCLI_AUTH=redis-pass", sentinelCLIAuthEnv + "=sentinel-pass\n"},
			wantAuth: "auth=[sentinel-pass]",
		},
		{
			// A password-less Sentinel rejects any AUTH, so the Redis password must not leak through.
			name:     "no sentinel password unsets the redis password",
			env:      []string{"REDISCLI_AUTH=redis-pass"},
			wantAuth: "auth unset",
		},
		{
			name:     "empty sentinel password unsets the redis password",
			env:      []string{"REDISCLI_AUTH=redis-pass", sentinelCLIAuthEnv + "="},
			wantAuth: "auth unset",
		},
		{
			name:     "no passwords at all",
			wantAuth: "auth unset",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			script := sentinelCLIFunc + `
sentinel_cli -h "svc" -p 26379 SENTINEL FAILOVER mymaster
echo "outer=[${REDISCLI_AUTH:-}]"`
			cmd := exec.CommandContext(t.Context(), "sh", "-c", script)
			cmd.Env = append([]string{"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH")}, tt.env...)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))

			lines := strings.Split(strings.TrimSpace(string(out)), "\n")
			require.Len(t, lines, 3, string(out))
			assert.Equal(t, tt.wantAuth, lines[0])
			assert.Equal(t, "args=-h svc -p 26379 SENTINEL FAILOVER mymaster", lines[1])
			// The local redis-cli calls after the failover still need the Redis password.
			wantOuter := "outer=[]"
			for _, kv := range tt.env {
				if v, ok := strings.CutPrefix(kv, "REDISCLI_AUTH="); ok {
					wantOuter = "outer=[" + v + "]"
				}
			}
			assert.Equal(t, wantOuter, lines[2])
		})
	}
}

func requireCompatibleTimeout(t *testing.T) {
	t.Helper()
	if err := exec.CommandContext(t.Context(), "timeout", "1", "true").Run(); err != nil {
		t.Skip("compatible timeout not available")
	}
}

func writeFakeShellTool(t *testing.T, dir, name, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755))
}

func runPreStopScript(t *testing.T, binDir, state, script string) ([]byte, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "sh", "-c", script)
	cmd.Env = []string{
		"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"STATE=" + state,
		"REDIS_PORT=6379",
	}
	return cmd.CombinedOutput()
}

// TestReplicationPreStopSkipsAnUnreachableSentinel runs the replication hook
// in a real shell. The first resolved Sentinel never answers, as when DNS
// still returns the IP of a replaced Sentinel pod: the hook bounds the probe,
// selects the reachable Sentinel, and sends SENTINEL FAILOVER once.
func TestReplicationPreStopSkipsAnUnreachableSentinel(t *testing.T) {
	requireCompatibleTimeout(t)
	binDir, state := t.TempDir(), t.TempDir()
	writeFakeShellTool(t, binDir, "getent", "#!/bin/sh\nprintf '10.0.0.1 STREAM my-replication-s-hl\\n10.0.0.1 DGRAM\\n10.0.0.2 STREAM\\n'\n")
	writeFakeShellTool(t, binDir, "redis-cli", `#!/bin/sh
case "$*" in
  *"info replication"*) if [ -f "$STATE/demoted" ]; then echo role:slave; else echo role:master; fi ;;
  *"-h 10.0.0.1 "*) exec sleep 30 ;;
  *"-h 10.0.0.2 "*"SENTINEL GET-MASTER-ADDR-BY-NAME mymaster"*) printf '10.0.0.10\n6379\n' ;;
  *"-h 10.0.0.2 "*"SENTINEL FAILOVER mymaster"*) echo "10.0.0.2" >> "$STATE/failovers"; touch "$STATE/demoted"; echo OK ;;
esac
`)
	script := GeneratePreStopCommand(PreStopConfig{
		Role:               "replication",
		SentinelService:    "my-replication-s-hl",
		SentinelMasterName: "mymaster",
		SentinelPort:       26379,
		WaitSeconds:        20,
	})

	start := time.Now()
	out, err := runPreStopScript(t, binDir, state, script)

	require.NoError(t, err, string(out))
	assert.FileExists(t, filepath.Join(state, "demoted"), "the failover must go through the Sentinel that answers")
	failovers, readErr := os.ReadFile(filepath.Join(state, "failovers"))
	require.NoError(t, readErr)
	assert.Equal(t, "10.0.0.2\n", string(failovers))
	assert.Less(t, time.Since(start), 10*time.Second, "an unreachable Sentinel must not hold the hook")
}

func TestReplicationPreStopDoesNotRetryFailoverOnInProg(t *testing.T) {
	binDir, state := t.TempDir(), t.TempDir()
	writeFakeShellTool(t, binDir, "timeout", "#!/bin/sh\nif [ \"$1\" = \"1\" ] && [ \"$2\" = \"true\" ]; then exit 0; fi\nshift\nexec \"$@\"\n")
	writeFakeShellTool(t, binDir, "getent", "#!/bin/sh\nprintf '10.0.0.1 STREAM\\n10.0.0.2 STREAM\\n'\n")
	writeFakeShellTool(t, binDir, "redis-cli", `#!/bin/sh
case "$*" in
  *"info replication"*) echo role:master ;;
  *"SENTINEL GET-MASTER-ADDR-BY-NAME mymaster"*) printf '10.0.0.10\n6379\n' ;;
  *"-h 10.0.0.1 "*"SENTINEL FAILOVER mymaster"*) echo "10.0.0.1" >> "$STATE/failovers"; echo "-INPROG Failover already in progress" ;;
  *"-h 10.0.0.2 "*"SENTINEL FAILOVER mymaster"*) echo "10.0.0.2" >> "$STATE/failovers"; echo OK ;;
esac
`)
	script := GeneratePreStopCommand(PreStopConfig{
		Role:               "replication",
		SentinelService:    "my-replication-s-hl",
		SentinelMasterName: "mymaster",
		SentinelPort:       26379,
		WaitSeconds:        20,
	})

	out, err := runPreStopScript(t, binDir, state, script)

	require.NoError(t, err, string(out))
	assert.Contains(t, string(out), "INPROG")
	failovers, readErr := os.ReadFile(filepath.Join(state, "failovers"))
	require.NoError(t, readErr)
	assert.Equal(t, "10.0.0.1\n", string(failovers), "INPROG must not trigger a second forced failover on another Sentinel")
}

func TestReplicationPreStopFallsBackWithoutTimeout(t *testing.T) {
	binDir, state := t.TempDir(), t.TempDir()
	writeFakeShellTool(t, binDir, "timeout", "#!/bin/sh\nexit 1\n")
	writeFakeShellTool(t, binDir, "getent", "#!/bin/sh\nprintf '10.0.0.1 STREAM\\n'\n")
	writeFakeShellTool(t, binDir, "redis-cli", `#!/bin/sh
case "$*" in
  *"info replication"*) if [ -f "$STATE/demoted" ]; then echo role:slave; else echo role:master; fi ;;
  *"SENTINEL FAILOVER mymaster"*)
    while [ $# -gt 0 ]; do
      if [ "$1" = "-h" ]; then echo "$2" >> "$STATE/failovers"; host="$2"; fi
      shift
    done
    if [ "$host" = "my-replication-s-hl" ]; then touch "$STATE/demoted"; echo OK; fi
    ;;
esac
`)
	script := GeneratePreStopCommand(PreStopConfig{
		Role:               "replication",
		SentinelService:    "my-replication-s-hl",
		SentinelMasterName: "mymaster",
		SentinelPort:       26379,
		WaitSeconds:        20,
	})

	out, err := runPreStopScript(t, binDir, state, script)

	require.NoError(t, err, string(out))
	assert.FileExists(t, filepath.Join(state, "demoted"))
	failovers, readErr := os.ReadFile(filepath.Join(state, "failovers"))
	require.NoError(t, readErr)
	assert.Equal(t, "my-replication-s-hl\n", string(failovers), "without timeout(1) the hook must fall back directly to the Service")
}

func TestReplicationPreStopSharedDeadline(t *testing.T) {
	requireCompatibleTimeout(t)
	binDir, state := t.TempDir(), t.TempDir()
	writeFakeShellTool(t, binDir, "getent", "#!/bin/sh\nprintf '10.0.0.1 STREAM\\n10.0.0.2 STREAM\\n'\n")
	writeFakeShellTool(t, binDir, "redis-cli", `#!/bin/sh
case "$*" in
  *"info replication"*) echo role:master ;;
  *) exec sleep 30 ;;
esac
`)
	script := GeneratePreStopCommand(PreStopConfig{
		Role:               "replication",
		SentinelService:    "my-replication-s-hl",
		SentinelMasterName: "mymaster",
		SentinelPort:       26379,
		WaitSeconds:        4,
	})

	start := time.Now()
	out, err := runPreStopScript(t, binDir, state, script)

	require.NoError(t, err, string(out))
	assert.Less(t, time.Since(start), 7*time.Second, "all Sentinel probe attempts must stay inside the shared WaitSeconds deadline")
}

func TestReplicationPreStopUnchangedOnSentinelResize(t *testing.T) {
	cr := &rrvb2.RedisReplication{
		ObjectMeta: metav1.ObjectMeta{Name: "my-replication"},
		Spec: rrvb2.RedisReplicationSpec{
			Size: ptr.To(int32(3)),
			KubernetesConfig: common.KubernetesConfig{
				Image: "redis:latest",
			},
			Sentinel: &rrvb2.Sentinel{Size: 3},
		},
	}

	c3 := generateContainerDef("redis", generateRedisReplicationContainerParams(t.Context(), cr, nil), false, false, false, nil, nil, nil, nil)
	cr.Spec.Sentinel.Size = 5
	c5 := generateContainerDef("redis", generateRedisReplicationContainerParams(t.Context(), cr, nil), false, false, false, nil, nil, nil, nil)

	require.NotEmpty(t, c3)
	require.NotEmpty(t, c5)
	require.NotNil(t, c3[0].Lifecycle)
	require.NotNil(t, c3[0].Lifecycle.PreStop)
	require.NotNil(t, c5[0].Lifecycle)
	require.NotNil(t, c5[0].Lifecycle.PreStop)
	assert.Equal(t, c3[0].Lifecycle.PreStop.Exec.Command, c5[0].Lifecycle.PreStop.Exec.Command)
}

func TestGenerateClusterPreStopClampsZeroWait(t *testing.T) {
	// WaitSeconds: 0 would render `+ 0`, making the deadline already expired and
	// the wait a no-op, silently restoring the bug the hook exists to fix.
	script := GeneratePreStopCommand(PreStopConfig{Role: "cluster", WaitSeconds: 0})
	require.NotEmpty(t, script)
	assert.Contains(t, script, "DEADLINE=$(( $(date +%s) + 1 ))")
}

func TestPreStopWaitSeconds(t *testing.T) {
	tests := []struct {
		name  string
		grace *int64
		want  int
	}{
		{"NilGraceUsesDefault", nil, 20},
		{"ZeroGraceUsesDefault", ptr.To(int64(0)), 20},
		{"LargerGraceGetsMoreHeadroom", ptr.To(int64(60)), 50},
		{"SmallGraceClampedToOne", ptr.To(int64(5)), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, preStopWaitSeconds(tt.grace))
		})
	}
}

func TestGetVolumeMount(t *testing.T) {
	data := corev1.VolumeMount{Name: "persistent-volume", MountPath: "/data"}
	node := corev1.VolumeMount{Name: "node-conf", MountPath: "/node-conf"}
	config := corev1.VolumeMount{Name: "external-config", MountPath: "/etc/redis/external.conf.d"}
	tls := corev1.VolumeMount{Name: "tls-certs", MountPath: "/tls", ReadOnly: true}
	secret := corev1.VolumeMount{Name: "acl-secret", MountPath: "/etc/redis/user.acl", SubPath: "user.acl"}
	pvc := corev1.VolumeMount{Name: "acl-pvc", MountPath: "/data/redis"}
	additional := corev1.VolumeMount{Name: "additional-mount", MountPath: "/additional"}
	mounts := []corev1.VolumeMount{additional}
	aclSecret := &common.ACLConfig{Secret: &corev1.SecretVolumeSource{SecretName: "acl-secret"}}
	aclPVC := &common.ACLConfig{PersistentVolumeClaim: ptr.To("acl-pvc")}
	for _, tt := range []struct {
		name              string
		persistence       *bool
		cluster, nodeConf bool
		external          *string
		mounts            []corev1.VolumeMount
		tls               *common.TLSConfig
		acl               *common.ACLConfig
		want              []corev1.VolumeMount
	}{
		{name: "all disabled"},
		{name: "persistent cluster", persistence: ptr.To(true), cluster: true, nodeConf: true, want: []corev1.VolumeMount{data, node}},
		{name: "cluster with external config", persistence: ptr.To(true), cluster: true, external: ptr.To("some-config"), want: []corev1.VolumeMount{data, config}},
		{name: "node config outside cluster", persistence: ptr.To(true), nodeConf: true, mounts: mounts, want: []corev1.VolumeMount{data, additional}},
		{name: "TLS only", tls: &common.TLSConfig{}, want: []corev1.VolumeMount{tls}},
		{name: "ACL secret", acl: aclSecret, want: []corev1.VolumeMount{secret}},
		{name: "ACL PVC", acl: aclPVC, want: []corev1.VolumeMount{pvc}},
		{
			name: "cluster with TLS and ACL", persistence: ptr.To(true), cluster: true, nodeConf: true, mounts: mounts, tls: &common.TLSConfig{}, acl: aclSecret,
			want: []corev1.VolumeMount{data, node, tls, secret, additional},
		},
		{name: "external config only", external: ptr.To("some-config"), want: []corev1.VolumeMount{config}},
		{name: "persistent cluster with ACL", persistence: ptr.To(true), cluster: true, nodeConf: true, acl: aclSecret, want: []corev1.VolumeMount{data, node, secret}},
		{name: "persistent with TLS", persistence: ptr.To(true), mounts: mounts, tls: &common.TLSConfig{}, want: []corev1.VolumeMount{data, tls, additional}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := getVolumeMount("persistent-volume", tt.persistence, tt.cluster, tt.nodeConf, tt.external, tt.mounts, tt.tls, tt.acl)
			assert.ElementsMatch(t, tt.want, got)
		})
	}
}

func Test_GetStatefulSet(t *testing.T) {
	tests := []struct {
		name         string
		sts          appsv1.StatefulSet
		stsName      string
		stsNamespace string
		present      bool
	}{
		{
			name: "StatefulSet present",
			sts: appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sts",
					Namespace: "test-ns",
				},
			},
			stsName:      "test-sts",
			stsNamespace: "test-ns",
			present:      true,
		},
		{
			name:         "StatefulSet not present",
			sts:          appsv1.StatefulSet{},
			stsName:      "test-sts",
			stsNamespace: "test-ns",
			present:      false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := k8sClientFake.NewSimpleClientset(test.sts.DeepCopy())
			_, err := GetStatefulSet(context.TODO(), client, test.stsNamespace, test.stsName)
			if test.present {
				assert.Nil(t, err)
			} else {
				assert.NotNil(t, err)
			}
		})
	}
}

func Test_createStatefulSet(t *testing.T) {
	tests := []struct {
		name    string
		sts     appsv1.StatefulSet
		present bool
	}{
		{
			name: "StatefulSet present",
			sts: appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sts",
					Namespace: "test-ns",
				},
			},

			present: true,
		},
		{
			name: "StatefulSet not present",
			sts: appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sts",
					Namespace: "test-ns",
				},
			},
			present: false,
		},
	}

	for i := range tests {
		test := tests[i]
		t.Run(test.name, func(t *testing.T) {
			var client *k8sClientFake.Clientset
			if test.present {
				client = k8sClientFake.NewSimpleClientset(test.sts.DeepCopy())
			} else {
				client = k8sClientFake.NewSimpleClientset()
			}
			err := createStatefulSet(context.TODO(), client, test.sts.GetNamespace(), &test.sts)
			if test.present {
				assert.NotNil(t, err)
			} else {
				assert.Nil(t, err)
			}
		})
	}
}

func TestUpdateStatefulSet(t *testing.T) {
	replicas := func(n int32) appsv1.StatefulSetSpec { return appsv1.StatefulSetSpec{Replicas: &n} }
	withLabel := func(value string) appsv1.StatefulSetSpec {
		return appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"name": value}},
		}}
	}
	for _, tt := range []struct {
		name              string
		stored, desired   appsv1.StatefulSetSpec
		recreate, present bool
	}{
		{"update replicas", replicas(3), replicas(5), false, true},
		{"update replicas with recreation enabled", replicas(2), replicas(4), true, true},
		{"missing StatefulSet", replicas(2), replicas(4), false, false},
		{"update labels", withLabel("redis"), withLabel("redis-standalone"), false, true},
		{"missing StatefulSet with recreation enabled", replicas(2), replicas(4), true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			meta := metav1.ObjectMeta{Name: "test-sts", Namespace: "test-ns"}
			stored := &appsv1.StatefulSet{ObjectMeta: meta, Spec: tt.stored}
			desired := &appsv1.StatefulSet{ObjectMeta: meta, Spec: tt.desired}
			var objects []runtime.Object
			if tt.present {
				objects = append(objects, stored)
			}
			client := k8sClientFake.NewSimpleClientset(objects...)
			var propagation metav1.DeletionPropagation
			err := updateStatefulSet(t.Context(), client, meta.Namespace, desired, tt.recreate, &propagation)
			if !tt.present {
				assert.Equal(t, kerrors.NewNotFound(schema.GroupResource{Group: "apps", Resource: "statefulsets"}, meta.Name), err)
				return
			}
			require.NoError(t, err)
			got, err := client.AppsV1().StatefulSets(meta.Namespace).Get(t.Context(), meta.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, tt.desired, got.Spec)
		})
	}
}

func TestCreateOrUpdateStateFul(t *testing.T) {
	sidecars := []common.Sidecar{{Name: "redis-sidecare", Command: []string{"/bin/bash", "-c", "/app/restore.bash"}}}
	for _, tt := range []struct {
		name     string
		present  bool
		sidecars []common.Sidecar
	}{
		{"create", false, sidecars},
		{"update", true, sidecars},
		{"create without sidecars", false, []common.Sidecar{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			meta := metav1.ObjectMeta{Name: "test-sts"}
			var objects []runtime.Object
			if tt.present {
				meta.Namespace = "test-ns"
				objects = append(objects, &appsv1.StatefulSet{
					ObjectMeta: meta, Spec: appsv1.StatefulSetSpec{Replicas: ptr.To[int32](4)},
				})
			}
			client := k8sClientFake.NewSimpleClientset(objects...)
			params := containerParameters{
				Image:          "redis:latest",
				ReadinessProbe: &corev1.Probe{InitialDelaySeconds: 5},
				LivenessProbe:  &corev1.Probe{InitialDelaySeconds: 5},
			}
			err := CreateOrUpdateStateFul(t.Context(), client, meta.Namespace, meta,
				statefulSetParameters{Replicas: ptr.To[int32](4)}, metav1.OwnerReference{Name: meta.Name},
				initContainerParameters{Image: "redis-init:latest"}, params, &tt.sidecars)
			require.NoError(t, err)
			got, err := client.AppsV1().StatefulSets(meta.Namespace).Get(t.Context(), meta.Name, metav1.GetOptions{})
			require.NoError(t, err)
			require.Len(t, got.Spec.Template.Spec.Containers, 1+len(tt.sidecars))
			assert.Equal(t, params.Image, got.Spec.Template.Spec.Containers[0].Image)
		})
	}
}

func TestCreateOrUpdateResizingPVC(t *testing.T) {
	for _, tt := range []struct {
		name, newSize                  string
		recreate, wantAnnotationUpdate bool
		wantTemplateSize               string
	}{
		{"NoPVCSizeChangeResultsInNoSTSUpdate", "2Gi", true, false, "2Gi"},
		{"NoPVCSizeChangeResultsInNoSTSUpdate_2", "2Gi", false, false, "2Gi"},
		{"PVCSizeChangeResultsInSTSUpdate", "3Gi", true, true, "3Gi"},
		{"PVCResizeChangesAnnotationOnlyIfRecreateNotEnabled", "3Gi", false, true, "2Gi"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			meta := metav1.ObjectMeta{Name: "test-sts", Namespace: "test-ns", UID: "12345"}
			owner := metav1.OwnerReference{Name: meta.Name, Kind: "StatefulSet", APIVersion: "apps/v1", UID: meta.UID}
			params := statefulSetParameters{
				Replicas: ptr.To[int32](4), RecreateStatefulSet: tt.recreate, NodeConfVolume: true,
				NodeConfPersistentVolumeClaim: resizeTestClaim("node-conf", "1Gi"),
				PersistentVolumeClaim:         resizeTestClaim(meta.Name, "2Gi"),
			}
			client := k8sClientFake.NewSimpleClientset()
			reconcile := func() {
				t.Helper()
				err := CreateOrUpdateStateFul(t.Context(), client, meta.Namespace, meta, params, owner,
					initContainerParameters{Image: "redis-init:latest"}, containerParameters{PersistenceEnabled: ptr.To(true)}, &[]common.Sidecar{})
				require.NoError(t, err)
			}
			reconcile()
			sets := client.AppsV1().StatefulSets(meta.Namespace)
			created, err := sets.Get(t.Context(), meta.Name, metav1.GetOptions{})
			require.NoError(t, err)
			size := resource.MustParse(tt.newSize)
			params.PersistentVolumeClaim.Spec.Resources.Requests[corev1.ResourceStorage] = size
			reconcile()
			got, err := sets.Get(t.Context(), meta.Name, metav1.GetOptions{})
			require.NoError(t, err)
			wantCapacity := created.Annotations["storageCapacity"]
			if tt.wantAnnotationUpdate {
				wantCapacity = strconv.FormatInt(size.Value(), 10)
			}
			assert.Equal(t, wantCapacity, got.Annotations["storageCapacity"])
			assert.Equal(t, resource.MustParse(tt.wantTemplateSize), got.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[corev1.ResourceStorage])
		})
	}
}

func resizeTestClaim(name, size string) corev1.PersistentVolumeClaim {
	return corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
			"redis.opstreelabs.in": "true", "redis.opstreelabs.instance": "test-sts",
		}},
		Spec: corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)},
		}},
	}
}

func TestEnableRedisMonitoring(t *testing.T) {
	tests := []struct {
		name                  string
		redisExporterParams   containerParameters
		expectedRedisExporter corev1.Container
	}{
		{
			name: "Redis Monitoring",
			redisExporterParams: containerParameters{
				RedisExporterImage:           "redis-exporter:latest",
				RedisExporterImagePullPolicy: corev1.PullIfNotPresent,
				RedisExporterPort:            ptr.To(9121),
			},
			expectedRedisExporter: corev1.Container{
				Name:            "redis-exporter",
				Image:           "redis-exporter:latest",
				ImagePullPolicy: corev1.PullIfNotPresent,
				Env: []corev1.EnvVar{
					{
						Name:  "REDIS_EXPORTER_WEB_LISTEN_ADDRESS",
						Value: ":9121",
					},
				},
				Ports: []corev1.ContainerPort{
					{
						Name:          "redis-exporter",
						ContainerPort: 9121,
						Protocol:      corev1.ProtocolTCP,
					},
				},
			},
		},
	}

	for i := range tests {
		test := tests[i]
		t.Run(test.name, func(t *testing.T) {
			redisExporter := enableRedisMonitoring(test.redisExporterParams)
			assert.Equal(t, redisExporter, test.expectedRedisExporter, "Redis Exporter Configuration")
		})
	}
}

func expectedRedisProbe(tlsArgs string) *corev1.Probe {
	script := redisCLIAuthSanitizer + "\nRESP=\"$(redis-cli -h $(hostname) -p ${REDIS_PORT}" + tlsArgs + " ping)\"\n[ \"$RESP\" = \"PONG\" ]"
	return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
		Exec: &corev1.ExecAction{Command: []string{"sh", "-ec", script}},
	}}
}

func expectedRedisContainer() corev1.Container {
	probe := expectedRedisProbe("")
	return corev1.Container{
		Name: "redis", Image: "redis:latest", ImagePullPolicy: corev1.PullAlways,
		Env: []corev1.EnvVar{
			{Name: "REDIS_ADDR", Value: "redis://localhost:6379"},
			{Name: "REDIS_MAJOR_VERSION", Value: "1.0"},
			{Name: "SERVER_MODE"},
			{Name: "SETUP_MODE"},
		},
		ReadinessProbe: probe, LivenessProbe: probe,
	}
}

func TestGenerateContainerDef(t *testing.T) {
	extra := corev1.EnvVar{Name: "Add_ENV", Value: "Add_Value"}
	params := containerParameters{
		Image: "redis:latest", ImagePullPolicy: corev1.PullAlways,
		EnabledPassword: ptr.To(false), PersistenceEnabled: ptr.To(false),
		AdditionalEnvVariable: &[]corev1.EnvVar{extra},
	}
	got := generateContainerDef("redis", params, false, false, false, nil, ptr.To("1.0"), nil, nil)
	want := expectedRedisContainer()
	want.Env = append(want.Env, extra)
	assert.Equal(t, []corev1.Container{want}, got)
}

func TestGenerateContainerDefWithSidecarAndMetrics(t *testing.T) {
	resources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
	}
	params := containerParameters{
		Image: "redis:latest", ImagePullPolicy: corev1.PullAlways, Resources: &resources,
		EnabledPassword: ptr.To(false), PersistenceEnabled: ptr.To(false),
	}
	sidecar := common.Sidecar{
		Name: "redis-sidecare", Image: "redis-sidecar:latest", ImagePullPolicy: corev1.PullAlways,
		EnvVars:   &[]corev1.EnvVar{{Name: "REDISEXPORTER", Value: "ENVVALUE"}},
		Resources: &corev1.ResourceRequirements{}, Volumes: &[]corev1.VolumeMount{},
		Command: []string{"/bin/bash", "-c", "/app/restore.bash"},
		Ports:   &[]corev1.ContainerPort{{Name: "redis-sidecare", ContainerPort: 7000, Protocol: corev1.ProtocolTCP}},
	}
	got := generateContainerDef("redis", params, false, false, true, ptr.To("some-config"), ptr.To("1.0"), nil, []common.Sidecar{sidecar})
	redis := expectedRedisContainer()
	redis.Resources = resources
	redis.VolumeMounts = []corev1.VolumeMount{{Name: "external-config", MountPath: "/etc/redis/external.conf.d"}}
	assert.Equal(t, []corev1.Container{
		redis,
		expectedExporterContainer(),
		{
			Name: "redis-sidecare", Image: "redis-sidecar:latest", ImagePullPolicy: corev1.PullAlways,
			Env: *sidecar.EnvVars, VolumeMounts: []corev1.VolumeMount{}, Command: sidecar.Command, Ports: *sidecar.Ports,
		},
	}, got)
}

func expectedExporterContainer() corev1.Container {
	return corev1.Container{Name: "redis-exporter", Ports: []corev1.ContainerPort{
		{Name: "redis-exporter", ContainerPort: 9121, Protocol: corev1.ProtocolTCP},
	}}
}

func TestGenerateInitContainerDef(t *testing.T) {
	resources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("220m"), corev1.ResourceMemory: resource.MustParse("500Mi")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("500Mi")},
	}
	extra := corev1.VolumeMount{Name: "Redis-1", MountPath: "/data"}
	env := []corev1.EnvVar{{Name: "TLS_MODE", Value: "true"}}
	for _, tt := range []struct {
		name               string
		resources          *corev1.ResourceRequirements
		env                *[]corev1.EnvVar
		persistence        bool
		mounts, wantMounts []corev1.VolumeMount
		wantResources      corev1.ResourceRequirements
		wantEnv            []corev1.EnvVar
	}{
		{name: "resources and environment", resources: &resources, env: &env, wantResources: resources, wantEnv: env},
		{
			name: "volume", persistence: true, mounts: []corev1.VolumeMount{extra},
			wantMounts: []corev1.VolumeMount{{Name: "redis", MountPath: "/data"}, extra}, wantEnv: []corev1.EnvVar{},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			params := initContainerParameters{
				Enabled: ptr.To(true), Image: "redis-init-container:latest", ImagePullPolicy: corev1.PullAlways,
				Command: []string{"/bin/bash", "-c", "/app/restore.bash"}, PersistenceEnabled: &tt.persistence,
				Resources: tt.resources, AdditionalEnvVariable: tt.env,
			}
			got := generateInitContainerDef("", "redis", params, nil, tt.mounts, containerParameters{}, ptr.To("v6"))
			assert.Equal(t, []corev1.Container{{
				Name: "initredis", Image: params.Image, ImagePullPolicy: corev1.PullAlways, Command: params.Command,
				VolumeMounts: tt.wantMounts, Resources: tt.wantResources, Env: tt.wantEnv,
			}}, got)
		})
	}
}

func TestGenerateInitContainerDefWithSecurityContext(t *testing.T) {
	original := features.Enabled(features.GenerateConfigInInitContainer)
	t.Cleanup(func() {
		require.NoError(t, features.MutableFeatureGate.Set(fmt.Sprintf("GenerateConfigInInitContainer=%t", original)))
	})
	security := func(id int64) *corev1.SecurityContext {
		return &corev1.SecurityContext{RunAsUser: ptr.To(id), RunAsGroup: ptr.To(id)}
	}
	for _, tt := range []struct {
		name, role string
		enabled    bool
		security   *corev1.SecurityContext
		wantNames  []string
	}{
		{"enabled", "redis", true, security(1000), []string{"init-config", "initredis"}},
		{"disabled", "redis", false, security(1000), []string{"initredis"}},
		{"unspecified context", "redis", true, nil, []string{"init-config", "initredis"}},
		{"sentinel", "sentinel", true, security(999), []string{"init-config", "initsentinel"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, features.MutableFeatureGate.Set(fmt.Sprintf("GenerateConfigInInitContainer=%t", tt.enabled)))
			params := initContainerParameters{Enabled: ptr.To(true), SecurityContext: tt.security}
			got := generateInitContainerDef(tt.role, tt.role, params, nil, nil, containerParameters{}, ptr.To("v6"))
			require.Len(t, got, len(tt.wantNames))
			for i, name := range tt.wantNames {
				assert.Equal(t, name, got[i].Name)
				assert.Equal(t, tt.security, got[i].SecurityContext, name)
			}
		})
	}
}

func TestGenerateTLSEnvironmentVariables(t *testing.T) {
	tlsConfig := &common.TLSConfig{
		CaCertFile:  "test_ca.crt",
		CertKeyFile: "test_tls.crt",
		KeyFile:     "test_tls.key",
	}

	envVars := GenerateTLSEnvironmentVariables(tlsConfig)

	expectedEnvVars := []corev1.EnvVar{
		{
			Name:  "TLS_MODE",
			Value: "true",
		},
		{
			Name:  "REDIS_TLS_CA_CERT",
			Value: path.Join("/tls/", "test_ca.crt"),
		},
		{
			Name:  "REDIS_TLS_CERT",
			Value: path.Join("/tls/", "test_tls.crt"),
		},
		{
			Name:  "REDIS_TLS_CERT_KEY",
			Value: path.Join("/tls/", "test_tls.key"),
		},
	}
	assert.ElementsMatch(t, envVars, expectedEnvVars, "EnvVars generated for TLS config are not as expected")
}

func TestGenerateSentinelTLSEnvironmentVariables(t *testing.T) {
	tests := []struct {
		name      string
		tlsConfig *common.TLSConfig
		want      []corev1.EnvVar
	}{
		{
			name:      "explicit keys",
			tlsConfig: &common.TLSConfig{CaCertFile: "test_ca.crt", CertKeyFile: "test_tls.crt", KeyFile: "test_tls.key"},
			want: []corev1.EnvVar{
				{Name: "TLS_MODE", Value: "true"},
				{Name: "REDIS_TLS_CA_KEY", Value: "/tls/test_ca.crt"},
				{Name: "REDIS_TLS_CA_CERT", Value: "/tls/test_ca.crt"},
				{Name: "REDIS_TLS_CERT", Value: "/tls/test_tls.crt"},
				{Name: "REDIS_TLS_CERT_KEY", Value: "/tls/test_tls.key"},
			},
		},
		{
			// Unlike the Redis pods, Sentinel always gets a CA path: the
			// entrypoint writes it to tls-ca-cert-file unconditionally.
			name:      "default keys still set the CA",
			tlsConfig: &common.TLSConfig{},
			want: []corev1.EnvVar{
				{Name: "TLS_MODE", Value: "true"},
				{Name: "REDIS_TLS_CA_KEY", Value: "/tls/ca.crt"},
				{Name: "REDIS_TLS_CA_CERT", Value: "/tls/ca.crt"},
				{Name: "REDIS_TLS_CERT", Value: "/tls/tls.crt"},
				{Name: "REDIS_TLS_CERT_KEY", Value: "/tls/tls.key"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, GenerateSentinelTLSEnvironmentVariables(tt.tlsConfig))
		})
	}
}

func TestGenerateTLSEnvironmentVariables_NoExplicitCA(t *testing.T) {
	tlsConfig := &common.TLSConfig{
		CertKeyFile: "test_tls.crt",
		KeyFile:     "test_tls.key",
	}

	envVars := GenerateTLSEnvironmentVariables(tlsConfig)

	expectedEnvVars := []corev1.EnvVar{
		{
			Name:  "TLS_MODE",
			Value: "true",
		},
		{
			Name:  "REDIS_TLS_CERT",
			Value: path.Join("/tls/", "test_tls.crt"),
		},
		{
			Name:  "REDIS_TLS_CERT_KEY",
			Value: path.Join("/tls/", "test_tls.key"),
		},
	}
	assert.ElementsMatch(t, envVars, expectedEnvVars, "EnvVars generated for TLS config without explicit CA are not as expected")
}

func TestGetEnvironmentVariables(t *testing.T) {
	for _, tt := range []struct {
		role        string
		persistence *bool
		address     string
	}{
		{"redis", nil, "redis://localhost:6379"},
		{"sentinel", ptr.To(false), "redis://localhost:26379"},
		{"cluster", nil, "redis://localhost:6379"},
	} {
		t.Run(tt.role, func(t *testing.T) {
			params := containerParameters{Role: tt.role, PersistenceEnabled: tt.persistence}
			assert.ElementsMatch(t, []corev1.EnvVar{
				{Name: "REDIS_ADDR", Value: tt.address},
				{Name: "SERVER_MODE", Value: tt.role},
				{Name: "SETUP_MODE", Value: tt.role},
			}, getEnvironmentVariables(params, nil, nil))
		})
	}
}

func TestGetEnvironmentVariablesWithAuthAndACL(t *testing.T) {
	acl := &common.ACLConfig{Secret: &corev1.SecretVolumeSource{SecretName: "acl-secret"}}
	extra := []corev1.EnvVar{{Name: "TEST_ENV", Value: "test-value"}}
	t.Run("sentinel with TLS", func(t *testing.T) {
		params := containerParameters{
			Role: "sentinel", ACLConfig: acl,
			TLSConfig: &common.TLSConfig{
				CaCertFile: "test_ca.crt", CertKeyFile: "test_tls.crt", KeyFile: "test_tls.key",
				Secret: corev1.SecretVolumeSource{SecretName: "tls-secret"},
			},
		}
		want := []corev1.EnvVar{
			{Name: "TEST_ENV", Value: "test-value"},
			{Name: "REDIS_MAJOR_VERSION", Value: "v6"},
			{Name: "TLS_MODE", Value: "true"},
			{Name: "REDIS_TLS_CA_CERT", Value: "/tls/test_ca.crt"},
			{Name: "REDIS_TLS_CERT", Value: "/tls/test_tls.crt"},
			{Name: "REDIS_TLS_CERT_KEY", Value: "/tls/test_tls.key"},
		}
		checkAuthenticatedEnv(t, params, ptr.To("v6"), extra, "redis://localhost:26379", "/etc/redis/user.acl", want)
	})
	t.Run("cluster with ACL secret", func(t *testing.T) {
		params := containerParameters{Role: "cluster", ACLConfig: acl, Port: ptr.To(6380)}
		want := []corev1.EnvVar{{Name: "REDIS_PORT", Value: "6380"}, {Name: "TEST_ENV", Value: "test-value"}}
		checkAuthenticatedEnv(t, params, nil, extra, "redis://localhost:6379", "/etc/redis/user.acl", want)
	})
	t.Run("cluster with ACL PVC", func(t *testing.T) {
		params := containerParameters{
			Role: "cluster", ACLConfig: &common.ACLConfig{PersistentVolumeClaim: ptr.To("acl-pvc")}, Port: ptr.To(6381),
		}
		want := []corev1.EnvVar{{Name: "REDIS_PORT", Value: "6381"}}
		checkAuthenticatedEnv(t, params, nil, nil, "redis://localhost:6379", "/data/redis/user.acl", want)
	})
}

func checkAuthenticatedEnv(t *testing.T, params containerParameters, version *string, extra []corev1.EnvVar, address, aclPath string, wantExtra []corev1.EnvVar) {
	t.Helper()
	params.EnabledPassword = ptr.To(true)
	params.SecretName = ptr.To("test-secret")
	params.SecretKey = ptr.To("test-key")
	params.PersistenceEnabled = ptr.To(true)
	source := &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "test-secret"}, Key: "test-key",
	}}
	want := []corev1.EnvVar{
		{Name: "ACL_FILE_PATH", Value: aclPath},
		{Name: "ACL_MODE", Value: "true"},
		{Name: "PERSISTENCE_ENABLED", Value: "true"},
		{Name: "REDIS_ADDR", Value: address},
		{Name: "REDIS_PASSWORD", ValueFrom: source},
		{Name: "REDISCLI_AUTH", ValueFrom: source},
		{Name: "SERVER_MODE", Value: params.Role},
		{Name: "SETUP_MODE", Value: params.Role},
	}
	assert.ElementsMatch(t, append(want, wantExtra...), getEnvironmentVariables(params, version, extra))
}

func Test_getExporterEnvironmentVariables(t *testing.T) {
	tests := []struct {
		name                string
		params              containerParameters
		tlsConfig           *common.TLSConfig
		envVar              *[]corev1.EnvVar
		expectedEnvironment []corev1.EnvVar
	}{
		{
			name: "Test with tls enabled and env var",
			params: containerParameters{
				TLSConfig: &common.TLSConfig{
					CaCertFile:  "test_ca.crt",
					CertKeyFile: "test_tls.crt",
					KeyFile:     "test_tls.key",
					Secret: corev1.SecretVolumeSource{
						SecretName: "tls-secret",
					},
				},
				RedisExporterEnv: &[]corev1.EnvVar{
					{Name: "TEST_ENV", Value: "test-value"},
				},
			},
			expectedEnvironment: []corev1.EnvVar{
				{Name: "REDIS_EXPORTER_TLS_CLIENT_KEY_FILE", Value: "/tls/test_tls.key"},
				{Name: "REDIS_EXPORTER_TLS_CLIENT_CERT_FILE", Value: "/tls/test_tls.crt"},
				{Name: "REDIS_EXPORTER_TLS_CA_CERT_FILE", Value: "/tls/test_ca.crt"},
				{Name: "REDIS_EXPORTER_SKIP_TLS_VERIFICATION", Value: "true"},
				{Name: "TEST_ENV", Value: "test-value"},
			},
		},
		{
			name: "Test with tls enabled and no explicit CA",
			params: containerParameters{
				TLSConfig: &common.TLSConfig{
					CertKeyFile: "test_tls.crt",
					KeyFile:     "test_tls.key",
					Secret: corev1.SecretVolumeSource{
						SecretName: "tls-secret",
					},
				},
			},
			expectedEnvironment: []corev1.EnvVar{
				{Name: "REDIS_EXPORTER_TLS_CLIENT_KEY_FILE", Value: "/tls/test_tls.key"},
				{Name: "REDIS_EXPORTER_TLS_CLIENT_CERT_FILE", Value: "/tls/test_tls.crt"},
				{Name: "REDIS_EXPORTER_SKIP_TLS_VERIFICATION", Value: "true"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actualEnvironment := getExporterEnvironmentVariables(tt.params)

			assert.ElementsMatch(t, tt.expectedEnvironment, actualEnvironment)
		})
	}
}

func statefulSetTestMetadata() (metav1.ObjectMeta, metav1.OwnerReference) {
	meta := metav1.ObjectMeta{
		Name: "test-sts", Namespace: "test-sts",
		Annotations: map[string]string{"redis.opstreelabs.in": "true", "redis.opstreelabs.instance": "test-sts"},
	}
	owner := metav1.OwnerReference{Kind: "StatefulSet", APIVersion: "apps/v1", Name: "test-sts"}
	return meta, owner
}

func expectedStatefulSet(pod corev1.PodSpec) *appsv1.StatefulSet {
	meta, owner := statefulSetTestMetadata()
	meta.OwnerReferences = []metav1.OwnerReference{owner}
	return &appsv1.StatefulSet{
		TypeMeta:   metav1.TypeMeta{Kind: "StatefulSet", APIVersion: "apps/v1"},
		ObjectMeta: meta,
		Spec: appsv1.StatefulSetSpec{
			ServiceName: "test-sts-headless", Replicas: ptr.To[int32](3),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Annotations: meta.Annotations},
				Spec:       pod,
			},
		},
	}
}

func TestGenerateStatefulSetsDefWithExternalConfigAndTLS(t *testing.T) {
	meta, owner := statefulSetTestMetadata()
	tolerations := []corev1.Toleration{{
		Key: "node.kubernetes.io/unreachable", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute,
	}}
	params := statefulSetParameters{
		Replicas: ptr.To[int32](3), ClusterMode: true, NodeConfVolume: true, ExternalConfig: ptr.To(""),
		Tolerations: &tolerations, ServiceAccountName: ptr.To("redis"),
	}
	container := containerParameters{
		Image: "redis:latest", EnvVars: &[]corev1.EnvVar{{Name: "REDIS_MAJOR_VERSION", Value: "1.0"}},
		TLSConfig: &common.TLSConfig{Secret: corev1.SecretVolumeSource{SecretName: "sts-secret"}},
		ACLConfig: &common.ACLConfig{Secret: &corev1.SecretVolumeSource{SecretName: "sts-acl"}},
	}
	got := generateStatefulSetsDef(meta, params, owner, initContainerParameters{}, container, nil)
	want := expectedStatefulSet(corev1.PodSpec{
		Tolerations: tolerations, ServiceAccountName: "redis", InitContainers: []corev1.Container{},
		Containers: []corev1.Container{expectedTLSRedisContainer()},
		Volumes: []corev1.Volume{
			{Name: "config", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			{Name: "external-config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{}}},
			{Name: "tls-certs", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "sts-secret"}}},
			{Name: "acl-secret", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "sts-acl"}}},
		},
	})
	assert.Equal(t, want, got)
}

func expectedTLSRedisContainer() corev1.Container {
	probe := expectedRedisProbe(" --tls --cert ${REDIS_TLS_CERT} --key ${REDIS_TLS_CERT_KEY} ${REDIS_TLS_CA_CERT:+--cacert} ${REDIS_TLS_CA_CERT}")
	return corev1.Container{
		Name: "test-sts", Image: "redis:latest",
		Env: []corev1.EnvVar{
			{Name: "ACL_FILE_PATH", Value: "/etc/redis/user.acl"},
			{Name: "ACL_MODE", Value: "true"},
			{Name: "REDIS_ADDR", Value: "redis://localhost:6379"},
			{Name: "REDIS_MAJOR_VERSION", Value: "1.0"},
			{Name: "REDIS_TLS_CERT", Value: "/tls/tls.crt"},
			{Name: "REDIS_TLS_CERT_KEY", Value: "/tls/tls.key"},
			{Name: "SERVER_MODE"},
			{Name: "SETUP_MODE"},
			{Name: "TLS_MODE", Value: "true"},
		},
		ReadinessProbe: probe, LivenessProbe: probe,
		VolumeMounts: []corev1.VolumeMount{
			{Name: "tls-certs", MountPath: "/tls", ReadOnly: true},
			{Name: "acl-secret", MountPath: "/etc/redis/user.acl", SubPath: "user.acl"},
			{Name: "external-config", MountPath: "/etc/redis/external.conf.d"},
		},
	}
}

func TestGenerateStatefulSetsDefWithPersistentCluster(t *testing.T) {
	meta, owner := statefulSetTestMetadata()
	pullSecrets := []corev1.LocalObjectReference{{Name: "redis-secret"}}
	params := statefulSetParameters{
		Replicas: ptr.To[int32](3), EnableMetrics: true, ClusterMode: true, NodeConfVolume: true,
		ImagePullSecrets: &pullSecrets,
	}
	init := initContainerParameters{Enabled: ptr.To(true), Image: "redis-init:latest"}
	container := containerParameters{
		Image: "redis:latest", PersistenceEnabled: ptr.To(true),
		AdditionalVolume: []corev1.Volume{{Name: "additional-vol"}},
	}
	sidecars := []common.Sidecar{{Name: "redis-sidecare", Image: "redis-sidecar:latest", ImagePullPolicy: corev1.PullAlways}}
	got := generateStatefulSetsDef(meta, params, owner, init, container, sidecars)
	probe := expectedRedisProbe("")
	want := expectedStatefulSet(corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: "inittest-sts", Image: "redis-init:latest", Env: []corev1.EnvVar{}}},
		Containers: []corev1.Container{
			{
				Name: "test-sts", Image: "redis:latest",
				Env: []corev1.EnvVar{
					{Name: "PERSISTENCE_ENABLED", Value: "true"},
					{Name: "REDIS_ADDR", Value: "redis://localhost:6379"},
					{Name: "SERVER_MODE"},
					{Name: "SETUP_MODE"},
				},
				ReadinessProbe: probe, LivenessProbe: probe,
				VolumeMounts: []corev1.VolumeMount{{Name: "node-conf", MountPath: "/node-conf"}, {Name: "test-sts", MountPath: "/data"}},
			},
			expectedExporterContainer(),
			{Name: "redis-sidecare", Image: "redis-sidecar:latest", ImagePullPolicy: corev1.PullAlways},
		},
		Volumes: []corev1.Volume{
			{Name: "config", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			{Name: "additional-vol"},
		},
		ImagePullSecrets: pullSecrets,
	})
	for _, name := range []string{"node-conf", "test-sts"} {
		want.Spec.VolumeClaimTemplates = append(want.Spec.VolumeClaimTemplates, corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: want.Annotations},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				VolumeMode:  ptr.To(corev1.PersistentVolumeFilesystem),
			},
		})
	}
	assert.Equal(t, want, got)
}

func TestGenerateStatefulSetsDefPodManagementPolicy(t *testing.T) {
	tests := []struct {
		name           string
		policy         *string
		expectedPolicy appsv1.PodManagementPolicyType
	}{
		{
			name:           "nil policy leaves the field empty so the API server defaults it to OrderedReady",
			policy:         nil,
			expectedPolicy: "",
		},
		{
			name:           "OrderedReady policy is set on the statefulset",
			policy:         ptr.To(string(appsv1.OrderedReadyPodManagement)),
			expectedPolicy: appsv1.OrderedReadyPodManagement,
		},
		{
			name:           "Parallel policy is set on the statefulset",
			policy:         ptr.To(string(appsv1.ParallelPodManagement)),
			expectedPolicy: appsv1.ParallelPodManagement,
		},
	}

	for i := range tests {
		test := tests[i]
		t.Run(test.name, func(t *testing.T) {
			stsDef := generateStatefulSetsDef(
				metav1.ObjectMeta{Name: "test-sts", Namespace: "test-ns"},
				statefulSetParameters{Replicas: ptr.To(int32(3)), PodManagementPolicy: test.policy},
				metav1.OwnerReference{},
				initContainerParameters{},
				containerParameters{Image: "redis:latest"},
				nil,
			)
			assert.Equal(t, test.expectedPolicy, stsDef.Spec.PodManagementPolicy, "StatefulSet PodManagementPolicy")
		})
	}
}

func TestPodManagementPolicyImmutableOnExistingStatefulSet(t *testing.T) {
	objMeta := metav1.ObjectMeta{Name: "test-sts", Namespace: "test-ns"}
	ownerDef := metav1.OwnerReference{
		Name:       "test-sts",
		Kind:       "StatefulSet",
		APIVersion: "apps/v1",
		UID:        "12345",
	}
	initContainerParams := initContainerParameters{Image: "redis-init:latest"}
	containerParams := containerParameters{Image: "redis:latest"}

	newParams := func(policy string, recreate bool) statefulSetParameters {
		return statefulSetParameters{
			Replicas:            ptr.To(int32(3)),
			PodManagementPolicy: ptr.To(policy),
			RecreateStatefulSet: recreate,
		}
	}

	t.Run("policy change is ignored when recreate is disabled", func(t *testing.T) {
		client := k8sClientFake.NewSimpleClientset()
		err := CreateOrUpdateStateFul(context.TODO(), client, objMeta.Namespace, objMeta,
			newParams(string(appsv1.OrderedReadyPodManagement), false), ownerDef, initContainerParams, containerParams, nil)
		assert.NoError(t, err)

		err = CreateOrUpdateStateFul(context.TODO(), client, objMeta.Namespace, objMeta,
			newParams(string(appsv1.ParallelPodManagement), false), ownerDef, initContainerParams, containerParams, nil)
		assert.NoError(t, err)

		sts, err := client.AppsV1().StatefulSets(objMeta.Namespace).Get(context.TODO(), objMeta.Name, metav1.GetOptions{})
		assert.NoError(t, err)
		assert.Equal(t, appsv1.OrderedReadyPodManagement, sts.Spec.PodManagementPolicy, "PodManagementPolicy must keep the stored value when recreate is disabled")
	})

	t.Run("policy change is applied when recreate is enabled", func(t *testing.T) {
		client := k8sClientFake.NewSimpleClientset()
		err := CreateOrUpdateStateFul(context.TODO(), client, objMeta.Namespace, objMeta,
			newParams(string(appsv1.OrderedReadyPodManagement), true), ownerDef, initContainerParams, containerParams, nil)
		assert.NoError(t, err)

		err = CreateOrUpdateStateFul(context.TODO(), client, objMeta.Namespace, objMeta,
			newParams(string(appsv1.ParallelPodManagement), true), ownerDef, initContainerParams, containerParams, nil)
		assert.NoError(t, err)

		sts, err := client.AppsV1().StatefulSets(objMeta.Namespace).Get(context.TODO(), objMeta.Name, metav1.GetOptions{})
		assert.NoError(t, err)
		assert.Equal(t, appsv1.ParallelPodManagement, sts.Spec.PodManagementPolicy, "PodManagementPolicy must be propagated when recreate is enabled")
	})
}

func TestGetSidecars(t *testing.T) {
	tests := []struct {
		name            string
		sideCars        *[]common.Sidecar
		expectedSidecar []common.Sidecar
	}{
		{
			name: "TEST1_Present",
			sideCars: &[]common.Sidecar{
				{
					Command: []string{"sh", "-c", "redis-cli -h $(hostname) -p ${REDIS_PORT} ping"},
				},
			},
			expectedSidecar: []common.Sidecar{
				{
					Command: []string{"sh", "-c", "redis-cli -h $(hostname) -p ${REDIS_PORT} ping"},
				},
			},
		},
		{
			name:            "TEST2_Not_Present",
			sideCars:        &[]common.Sidecar{},
			expectedSidecar: []common.Sidecar{},
		},
		{
			name:            "TEST2_Nil",
			sideCars:        nil,
			expectedSidecar: []common.Sidecar{},
		},
	}
	for i := range tests {
		test := tests[i]
		t.Run(test.name, func(t *testing.T) {
			result := getSidecars(test.sideCars)
			assert.Equal(t, test.expectedSidecar, result)
		})
	}
}

func TestStatefulSetSelectorLabels(t *testing.T) {
	tests := []struct {
		name                   string
		inputLabels            map[string]string
		expectedSelectorLabels map[string]string
	}{
		{
			name: "helm-labels-filtered-out",
			inputLabels: map[string]string{
				"app":                        "redis-replication",
				"redis_setup_type":           "replication",
				"role":                       "replication",
				"helm.sh/chart":              "redis-replication-4.5.6",
				"app.kubernetes.io/version":  "v7.0.12",
				"app.kubernetes.io/instance": "my-redis",
			},
			expectedSelectorLabels: map[string]string{
				"app":              "redis-replication",
				"redis_setup_type": "replication",
				"role":             "replication",
			},
		},
		{
			name: "only-stable-labels-present",
			inputLabels: map[string]string{
				"app":              "redis-cluster",
				"redis_setup_type": "cluster",
				"role":             "leader",
			},
			expectedSelectorLabels: map[string]string{
				"app":              "redis-cluster",
				"redis_setup_type": "cluster",
				"role":             "leader",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create test StatefulSet metadata
			stsMeta := metav1.ObjectMeta{
				Name:      "test-sts",
				Namespace: "test-ns",
				Labels:    tt.inputLabels,
			}

			// Call our StatefulSet generation function
			selectorLabels := extractStatefulSetSelectorLabels(stsMeta.GetLabels())

			// Verify that the generated selector labels are correct
			assert.Equal(t, tt.expectedSelectorLabels, selectorLabels, "StatefulSet selector labels should be filtered correctly")
		})
	}
}

func TestGenerateInitContainerDefMountsDataDirWhenPersistent(t *testing.T) {
	originalEnabled := features.Enabled(features.GenerateConfigInInitContainer)
	require.NoError(t, features.MutableFeatureGate.Set("GenerateConfigInInitContainer=true"))
	t.Cleanup(func() {
		require.NoError(t, features.MutableFeatureGate.Set(fmt.Sprintf("GenerateConfigInInitContainer=%t", originalEnabled)))
	})

	for _, tt := range []struct {
		name        string
		persistence *bool
	}{
		{name: "persistent with ACL PVC", persistence: ptr.To(true)},
		{name: "persistence disabled", persistence: ptr.To(false)},
		{name: "persistence unspecified"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			params := containerParameters{
				PersistenceEnabled: tt.persistence,
				ACLConfig:          &common.ACLConfig{PersistentVolumeClaim: ptr.To("acl-pvc")},
			}
			containers := generateInitContainerDef("", "redis", initContainerParameters{}, nil, nil, params, ptr.To("v7"))
			require.Len(t, containers, 1)
			var dataMounts []corev1.VolumeMount
			for _, mount := range containers[0].VolumeMounts {
				if mount.Name == "redis" {
					dataMounts = append(dataMounts, mount)
				}
				if mount.ReadOnly {
					assert.False(t, strings.HasPrefix("/data/redis", mount.MountPath+"/"), "read-only parent blocks the ACL mountpoint")
				}
			}
			assert.Contains(t, containers[0].VolumeMounts, corev1.VolumeMount{Name: "acl-pvc", MountPath: "/data/redis", ReadOnly: true})
			rootEnv := corev1.EnvVar{Name: consts.ENV_KEY_AOF_DATA_ROOT, Value: "/aof-data"}
			if ptr.Deref(tt.persistence, false) {
				assert.Equal(t, []corev1.VolumeMount{{Name: "redis", MountPath: "/aof-data/data", ReadOnly: true}}, dataMounts)
				assert.Contains(t, containers[0].Env, rootEnv)
			} else {
				assert.Empty(t, dataMounts)
				assert.NotContains(t, containers[0].Env, rootEnv)
			}
		})
	}
}

func TestGenerateInitContainerDefMountsACLFile(t *testing.T) {
	originalEnabled := features.Enabled(features.GenerateConfigInInitContainer)
	require.NoError(t, features.MutableFeatureGate.Set("GenerateConfigInInitContainer=true"))
	t.Cleanup(func() {
		require.NoError(t, features.MutableFeatureGate.Set(fmt.Sprintf("GenerateConfigInInitContainer=%t", originalEnabled)))
	})

	tests := []struct {
		name      string
		aclConfig *common.ACLConfig
		wantMount corev1.VolumeMount
	}{
		{
			name: "acl from secret is mounted read-only at the aclfile path",
			aclConfig: &common.ACLConfig{
				Secret: &corev1.SecretVolumeSource{SecretName: "acl-secret"},
			},
			wantMount: corev1.VolumeMount{Name: "acl-secret", MountPath: "/etc/redis/user.acl", SubPath: "user.acl", ReadOnly: true},
		},
		{
			name: "acl from pvc is mounted read-only at the aclfile directory",
			aclConfig: &common.ACLConfig{
				PersistentVolumeClaim: ptr.To("acl-pvc"),
			},
			wantMount: corev1.VolumeMount{Name: "acl-pvc", MountPath: "/data/redis", ReadOnly: true},
		},
		{
			name: "secret wins over pvc to match the volume definition",
			aclConfig: &common.ACLConfig{
				Secret:                &corev1.SecretVolumeSource{SecretName: "acl-secret"},
				PersistentVolumeClaim: ptr.To("acl-pvc"),
			},
			wantMount: corev1.VolumeMount{Name: "acl-secret", MountPath: "/etc/redis/user.acl", SubPath: "user.acl", ReadOnly: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			containers := generateInitContainerDef("", "redis", initContainerParameters{}, nil, nil, containerParameters{ACLConfig: tt.aclConfig}, ptr.To("v7"))
			require.Len(t, containers, 1)
			initConfig := containers[0]
			assert.Equal(t, "init-config", initConfig.Name)

			var aclMounts []corev1.VolumeMount
			for _, m := range initConfig.VolumeMounts {
				if m.Name == "acl-secret" || m.Name == "acl-pvc" {
					aclMounts = append(aclMounts, m)
				}
			}
			require.Len(t, aclMounts, 1)
			assert.Equal(t, tt.wantMount, aclMounts[0])
		})
	}
}

func TestComputeConfigMapChecksum(t *testing.T) {
	// nil ConfigMap yields an empty checksum.
	assert.Empty(t, computeConfigMapChecksum(nil))

	base := &corev1.ConfigMap{Data: map[string]string{"redis.conf": "maxmemory 100mb", "extra.conf": "appendonly yes"}}
	// Reordered keys must produce an identical checksum (map iteration order
	// must not affect the digest).
	reordered := &corev1.ConfigMap{Data: map[string]string{"extra.conf": "appendonly yes", "redis.conf": "maxmemory 100mb"}}
	assert.Equal(t, computeConfigMapChecksum(base), computeConfigMapChecksum(reordered))
	assert.NotEmpty(t, computeConfigMapChecksum(base))

	// Changing a value changes the checksum.
	changed := &corev1.ConfigMap{Data: map[string]string{"redis.conf": "maxmemory 200mb", "extra.conf": "appendonly yes"}}
	assert.NotEqual(t, computeConfigMapChecksum(base), computeConfigMapChecksum(changed))

	// BinaryData is included in the checksum.
	withBinary := &corev1.ConfigMap{
		Data:       map[string]string{"redis.conf": "maxmemory 100mb", "extra.conf": "appendonly yes"},
		BinaryData: map[string][]byte{"blob": []byte("payload")},
	}
	assert.NotEqual(t, computeConfigMapChecksum(base), computeConfigMapChecksum(withBinary))
}

func TestCreateOrUpdateStateFulKeepsTemplateWhenConfigIsUnavailable(t *testing.T) {
	ctx := context.Background()
	meta := metav1.ObjectMeta{Name: "redis", Namespace: "default"}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config", Namespace: meta.Namespace}}
	cl := k8sClientFake.NewSimpleClientset(cm)
	params := statefulSetParameters{Replicas: ptr.To(int32(1)), ExternalConfig: &cm.Name}
	container := containerParameters{Image: "redis:7"}
	apply := func() error {
		return CreateOrUpdateStateFul(ctx, cl, meta.Namespace, meta, params, metav1.OwnerReference{Name: meta.Name, UID: "redis"}, initContainerParameters{}, container, nil)
	}
	template := func() corev1.PodTemplateSpec {
		t.Helper()
		sts, err := cl.AppsV1().StatefulSets(meta.Namespace).Get(ctx, meta.Name, metav1.GetOptions{})
		require.NoError(t, err)
		return sts.Spec.Template
	}

	require.NoError(t, apply())
	before := template()
	require.NotEmpty(t, before.Annotations[externalConfigChecksumAnnotation])
	require.NoError(t, cl.CoreV1().ConfigMaps(meta.Namespace).Delete(ctx, cm.Name, metav1.DeleteOptions{}))
	container.Image = "redis:8"
	require.NoError(t, apply())
	assert.Equal(t, before, template())

	cl.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, kerrors.NewServiceUnavailable("temporary failure")
	})
	require.True(t, kerrors.IsServiceUnavailable(apply()))
	assert.Equal(t, before, template())
}

// externalConfigChecksumAnnotation mirrors common.AnnotationKeyExternalConfigChecksum.
// It is duplicated as a literal here on purpose so the test fails if the wire value
// of the annotation key ever changes unintentionally.
const externalConfigChecksumAnnotation = "redis.opstreelabs.in/external-config-checksum"

func TestCreateOrUpdateStateFulExternalConfigChecksum(t *testing.T) {
	ns := "test-ns"
	cmName := "redis-external-config"
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: cmName, Namespace: ns},
		Data:       map[string]string{"redis.conf": "maxmemory 100mb"},
	}
	client := k8sClientFake.NewSimpleClientset(cm)

	stsMeta := metav1.ObjectMeta{Name: "test-sts", Namespace: ns}
	params := statefulSetParameters{
		Replicas:       ptr.To(int32(1)),
		ExternalConfig: ptr.To(cmName),
	}
	ownerDef := metav1.OwnerReference{Name: "test-sts", UID: "test-uid"}
	containerParams := containerParameters{Image: "redis:latest"}

	// First reconcile creates the StatefulSet with a checksum annotation on the pod template.
	require.NoError(t, CreateOrUpdateStateFul(context.TODO(), client, ns, stsMeta, params, ownerDef, initContainerParameters{}, containerParams, nil))

	sts, err := client.AppsV1().StatefulSets(ns).Get(context.TODO(), "test-sts", metav1.GetOptions{})
	require.NoError(t, err)
	firstChecksum := sts.Spec.Template.Annotations[externalConfigChecksumAnnotation]
	assert.NotEmpty(t, firstChecksum, "expected external config checksum annotation on pod template")

	// Editing the ConfigMap must change the checksum and roll the StatefulSet.
	cm.Data["redis.conf"] = "maxmemory 200mb"
	_, err = client.CoreV1().ConfigMaps(ns).Update(context.TODO(), cm, metav1.UpdateOptions{})
	require.NoError(t, err)

	require.NoError(t, CreateOrUpdateStateFul(context.TODO(), client, ns, stsMeta, params, ownerDef, initContainerParameters{}, containerParams, nil))

	sts, err = client.AppsV1().StatefulSets(ns).Get(context.TODO(), "test-sts", metav1.GetOptions{})
	require.NoError(t, err)
	secondChecksum := sts.Spec.Template.Annotations[externalConfigChecksumAnnotation]
	assert.NotEmpty(t, secondChecksum)
	assert.NotEqual(t, firstChecksum, secondChecksum, "checksum annotation must change when the ConfigMap content changes")
}

func TestCreateOrUpdateStateFulNoExternalConfigChecksum(t *testing.T) {
	ns := "test-ns"
	client := k8sClientFake.NewSimpleClientset()

	stsMeta := metav1.ObjectMeta{Name: "test-sts", Namespace: ns}
	params := statefulSetParameters{Replicas: ptr.To(int32(1))} // ExternalConfig nil
	containerParams := containerParameters{Image: "redis:latest"}

	require.NoError(t, CreateOrUpdateStateFul(context.TODO(), client, ns, stsMeta, params, metav1.OwnerReference{Name: "test-sts"}, initContainerParameters{}, containerParams, nil))

	sts, err := client.AppsV1().StatefulSets(ns).Get(context.TODO(), "test-sts", metav1.GetOptions{})
	require.NoError(t, err)
	_, ok := sts.Spec.Template.Annotations[externalConfigChecksumAnnotation]
	assert.False(t, ok, "no checksum annotation should be set when ExternalConfig is nil")
}

// TestCreateOrUpdateStateFulClusterPerStatefulSetChecksum mirrors the cluster path,
// where leader and follower are generated as separate StatefulSets each with their
// own external config ConfigMap, and asserts they get independent checksums.
func TestCreateOrUpdateStateFulClusterPerStatefulSetChecksum(t *testing.T) {
	ns := "test-ns"
	leaderCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "leader-config", Namespace: ns},
		Data:       map[string]string{"redis.conf": "maxmemory 100mb"},
	}
	followerCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "follower-config", Namespace: ns},
		Data:       map[string]string{"redis.conf": "maxmemory 200mb"},
	}
	client := k8sClientFake.NewSimpleClientset(leaderCM, followerCM)
	containerParams := containerParameters{Image: "redis:latest"}

	create := func(name, cmName string) *appsv1.StatefulSet {
		meta := metav1.ObjectMeta{Name: name, Namespace: ns}
		params := statefulSetParameters{Replicas: ptr.To(int32(1)), ExternalConfig: ptr.To(cmName)}
		require.NoError(t, CreateOrUpdateStateFul(context.TODO(), client, ns, meta, params, metav1.OwnerReference{Name: name, UID: apimachinerytypes.UID("uid-" + name)}, initContainerParameters{}, containerParams, nil))
		sts, err := client.AppsV1().StatefulSets(ns).Get(context.TODO(), name, metav1.GetOptions{})
		require.NoError(t, err)
		return sts
	}

	leaderSts := create("test-leader", "leader-config")
	followerSts := create("test-follower", "follower-config")

	leaderChecksum := leaderSts.Spec.Template.Annotations[externalConfigChecksumAnnotation]
	followerChecksum := followerSts.Spec.Template.Annotations[externalConfigChecksumAnnotation]
	assert.NotEmpty(t, leaderChecksum)
	assert.NotEmpty(t, followerChecksum)
	assert.NotEqual(t, leaderChecksum, followerChecksum, "leader and follower reference different ConfigMaps and must get different checksums")
}

func TestCreateOrUpdateStateFulSecretVersions(t *testing.T) {
	ctx := context.Background()
	const ns = "test-ns"
	tls := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "tls", Namespace: ns, ResourceVersion: "11"}}
	auth := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "auth", Namespace: ns, ResourceVersion: "12"}}
	cl := k8sClientFake.NewSimpleClientset(tls, auth)
	meta := metav1.ObjectMeta{Name: "redis", Namespace: ns}
	params := statefulSetParameters{Replicas: ptr.To(int32(1))}
	container := containerParameters{
		Image: "redis:7", TLSConfig: &common.TLSConfig{Secret: corev1.SecretVolumeSource{SecretName: tls.Name}},
		EnabledPassword: ptr.To(true), SecretName: &auth.Name, SecretKey: ptr.To("password"),
	}
	apply := func() error {
		return CreateOrUpdateStateFul(ctx, cl, ns, meta, params, metav1.OwnerReference{Name: meta.Name, UID: "redis"}, initContainerParameters{}, container, nil)
	}
	template := func() corev1.PodTemplateSpec {
		t.Helper()
		sts, err := cl.AppsV1().StatefulSets(ns).Get(ctx, meta.Name, metav1.GetOptions{})
		require.NoError(t, err)
		return sts.Spec.Template
	}
	require.NoError(t, apply())
	before := template()
	assert.JSONEq(t, `{"tls":"11","auth":"12"}`, before.Annotations["redis.opstreelabs.in/secret-versions"])
	require.NoError(t, cl.CoreV1().Secrets(ns).Delete(ctx, auth.Name, metav1.DeleteOptions{}))
	require.NoError(t, apply())
	assert.Equal(t, before, template())
}

// TestCreateOrUpdateStateFulRequeuesOnTransientChecksumError verifies that a transient
// source-lookup failure still applies the StatefulSet but surfaces an error, so the
// controller requeues and converges (important for the standalone controller, which
// has no periodic requeue).
func TestCreateOrUpdateStateFulRequeuesOnTransientChecksumError(t *testing.T) {
	ns := "test-ns"
	client := k8sClientFake.NewSimpleClientset()
	client.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, kerrors.NewServiceUnavailable("apiserver is having a moment")
	})

	meta := metav1.ObjectMeta{Name: "test-sts", Namespace: ns}
	params := statefulSetParameters{Replicas: ptr.To(int32(1)), ExternalConfig: ptr.To("redis-external-config")}
	containerParams := containerParameters{Image: "redis:latest"}

	err := CreateOrUpdateStateFul(context.TODO(), client, ns, meta, params, metav1.OwnerReference{Name: "test-sts", UID: "test-uid"}, initContainerParameters{}, containerParams, nil)
	require.Error(t, err, "a transient checksum lookup error must be surfaced so the reconcile requeues")

	// The StatefulSet is still applied (without the checksum, which will be stamped on retry).
	sts, getErr := client.AppsV1().StatefulSets(ns).Get(context.TODO(), "test-sts", metav1.GetOptions{})
	require.NoError(t, getErr)
	_, ok := sts.Spec.Template.Annotations[externalConfigChecksumAnnotation]
	assert.False(t, ok, "no checksum should be stamped when the source could not be read")
}

func TestIsStatefulSetReadyHandlesUpdateStrategies(t *testing.T) {
	onDelete := appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType}
	rolling := appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType}
	partitioned := appsv1.StatefulSetUpdateStrategy{
		Type:          appsv1.RollingUpdateStatefulSetStrategyType,
		RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To[int32](1)},
	}
	for _, tt := range []struct {
		name                           string
		strategy                       appsv1.StatefulSetUpdateStrategy
		desired, total, ready, updated int32
		want                           bool
	}{
		{"OnDelete passes once every pod runs the update revision", onDelete, 3, 3, 3, 3, true},
		{"OnDelete stays unready until every pod runs the update revision", onDelete, 3, 3, 3, 2, false},
		{"OnDelete waits for surplus pods to be deleted", onDelete, 1, 2, 1, 1, false},
		{"RollingUpdate still waits for CurrentRevision to catch up", rolling, 3, 3, 3, 3, false},
		{"RollingUpdate has updated all pods above the partition", partitioned, 3, 3, 3, 2, true},
		{"RollingUpdate waits for remaining pods above the partition", partitioned, 3, 3, 3, 1, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "redis-leader", Namespace: "default", Generation: 2},
				Spec:       appsv1.StatefulSetSpec{Replicas: &tt.desired, UpdateStrategy: tt.strategy},
				Status: appsv1.StatefulSetStatus{
					ObservedGeneration: 2,
					Replicas:           tt.total,
					ReadyReplicas:      tt.ready,
					UpdatedReplicas:    tt.updated,
					CurrentRevision:    "old",
					UpdateRevision:     "new",
				},
			}
			svc := NewStatefulSetService(k8sClientFake.NewSimpleClientset(sts))
			assert.Equal(t, tt.want, svc.IsStatefulSetReady(t.Context(), sts.Namespace, sts.Name))
		})
	}
}

func validatingStatefulSetClient(t *testing.T) *k8sClientFake.Clientset {
	t.Helper()
	cl := k8sClientFake.NewSimpleClientset()
	cl.PrependReactor("update", "statefulsets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		updated := action.(k8stesting.UpdateAction).GetObject().(*appsv1.StatefulSet)
		stored, err := cl.Tracker().Get(action.GetResource(), action.GetNamespace(), updated.Name)
		require.NoError(t, err)
		err = testutil.ValidateStatefulSetUpdate(stored.(*appsv1.StatefulSet), updated)
		return err != nil, nil, err
	})
	return cl
}

func standaloneRedisForUpdate() *rvb2.Redis {
	return &rvb2.Redis{
		ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "test-ns", UID: "12345", Labels: map[string]string{"env": "prod", "app.kubernetes.io/managed-by": "Helm"}},
		Spec:       rvb2.RedisSpec{KubernetesConfig: common.KubernetesConfig{Image: "redis:7"}},
	}
}

func TestLegacyStatefulSetSelector(t *testing.T) {
	for _, breaking := range []bool{false, true} {
		t.Run(fmt.Sprintf("breaking=%t", breaking), func(t *testing.T) {
			cr := standaloneRedisForUpdate()
			cl := validatingStatefulSetClient(t)
			reconcile := func() error { return CreateStandaloneRedis(t.Context(), cr, cl) }
			require.NoError(t, reconcile())
			live := getLive(t, cl, statefulSetResource, cr.Name).(*appsv1.StatefulSet)
			stableLabels := maps.Clone(live.Spec.Selector.MatchLabels)
			live.Spec.Selector.MatchLabels = maps.Clone(live.Spec.Template.Labels)
			require.NoError(t, patch.DefaultAnnotator.SetLastAppliedAnnotation(live))
			require.NoError(t, cl.Tracker().Update(statefulSetResource, live, cr.Namespace))
			cr.Spec.KubernetesConfig.Image = "redis:8"
			if !breaking {
				require.Equal(t, []string{cr.Name}, updatesDuring(t, cl, reconcile))
				updated := getLive(t, cl, statefulSetResource, cr.Name).(*appsv1.StatefulSet)
				require.Equal(t, live.Spec.Selector, updated.Spec.Selector)
				require.Equal(t, "redis:8", updated.Spec.Template.Spec.Containers[0].Image)
				require.Empty(t, updatesDuring(t, cl, reconcile))
				return
			}
			cr.Labels["env"] = "staging"
			cl.ClearActions()
			err := reconcile()
			require.True(t, kerrors.IsInvalid(err), "%v", err)
			for _, action := range cl.Actions() {
				require.NotEqual(t, "delete", action.GetVerb())
			}
			cr.Annotations = map[string]string{controllercommon.AnnotationKeyRecreateStatefulset: "true", controllercommon.AnnotationKeyRecreateStatefulsetStrategy: "orphan"}
			require.NoError(t, reconcile())
			_, err = cl.Tracker().Get(statefulSetResource, cr.Namespace, cr.Name)
			require.True(t, kerrors.IsNotFound(err))
			actions := cl.Actions()
			deletion := actions[len(actions)-1].(k8stesting.DeleteAction)
			require.Equal(t, ptr.To(metav1.DeletePropagationOrphan), deletion.GetDeleteOptions().PropagationPolicy)
			require.NoError(t, reconcile())
			created := getLive(t, cl, statefulSetResource, cr.Name).(*appsv1.StatefulSet)
			require.Len(t, stableLabels, 3)
			require.Equal(t, stableLabels, created.Spec.Selector.MatchLabels)
			require.Equal(t, "staging", created.Spec.Template.Labels["env"])
		})
	}
}

func TestStatefulSetPreservesRevisionHistoryLimit(t *testing.T) {
	for _, recreate := range []bool{false, true} {
		t.Run(fmt.Sprintf("recreate=%t", recreate), func(t *testing.T) {
			cr := standaloneRedisForUpdate()
			cr.Annotations = map[string]string{controllercommon.AnnotationKeyRecreateStatefulset: strconv.FormatBool(recreate)}
			cl := validatingStatefulSetClient(t)
			reconcile := func() error { return CreateStandaloneRedis(t.Context(), cr, cl) }
			require.NoError(t, reconcile())
			live := getLive(t, cl, statefulSetResource, cr.Name).(*appsv1.StatefulSet)
			live.Spec.RevisionHistoryLimit = ptr.To[int32](5)
			if !recreate {
				live.Spec.ServiceName = "legacy-headless"
			}
			require.NoError(t, cl.Tracker().Update(statefulSetResource, live, cr.Namespace))
			cr.Spec.KubernetesConfig.Image = "redis:8"
			require.Equal(t, []string{cr.Name}, updatesDuring(t, cl, reconcile))
			updated := getLive(t, cl, statefulSetResource, cr.Name).(*appsv1.StatefulSet)
			require.Equal(t, live.Spec.RevisionHistoryLimit, updated.Spec.RevisionHistoryLimit)
			require.Equal(t, live.Spec.ServiceName, updated.Spec.ServiceName)
			require.Empty(t, updatesDuring(t, cl, reconcile))
		})
	}
}

func TestStatefulSetPreservesClaimTemplateMetadata(t *testing.T) {
	cr := standaloneRedisForUpdate()
	cr.Annotations = map[string]string{"team": "storage", controllercommon.AnnotationKeyRecreateStatefulset: "false", controllercommon.AnnotationKeyRecreateStatefulsetStrategy: "foreground"}
	cr.Spec.Storage = &common.Storage{VolumeClaimTemplate: resizeTestClaim("data", "2Gi")}
	cl := validatingStatefulSetClient(t)
	reconcile := func() error { return CreateStandaloneRedis(t.Context(), cr, cl) }
	require.NoError(t, reconcile())
	templates := getLive(t, cl, statefulSetResource, cr.Name).(*appsv1.StatefulSet).Spec.VolumeClaimTemplates
	require.Len(t, templates, 1)
	require.NotContains(t, templates[0].Annotations, controllercommon.AnnotationKeyRecreateStatefulset)
	require.NotContains(t, templates[0].Annotations, controllercommon.AnnotationKeyRecreateStatefulsetStrategy)
	cr.Labels["env"] = "staging"
	cr.Labels["tier"] = "cache"
	cr.Annotations["team"] = "platform"
	cr.Annotations[controllercommon.AnnotationKeyRecreateStatefulset] = "true"
	cr.Annotations[controllercommon.AnnotationKeyRecreateStatefulsetStrategy] = "orphan"
	require.Equal(t, []string{cr.Name}, updatesDuring(t, cl, reconcile))
	updated := getLive(t, cl, statefulSetResource, cr.Name).(*appsv1.StatefulSet)
	require.Equal(t, templates, updated.Spec.VolumeClaimTemplates)
	require.Equal(t, "staging", updated.Spec.Template.Labels["env"])
	require.Equal(t, "platform", updated.Spec.Template.Annotations["team"])
	require.Empty(t, updatesDuring(t, cl, reconcile))
}

// Helm changes helm.sh/chart and app.kubernetes.io/version on every chart release, so they must not
// reach the pod template or a chart upgrade would restart every Redis pod.
func TestGenerateStatefulSetsDefPodTemplateLabels(t *testing.T) {
	meta, owner := statefulSetTestMetadata()
	meta.Labels = getRedisLabels(meta.Name, replication, "replication", map[string]string{
		"team":                      "payments",
		"helm.sh/chart":             "redis-replication-0.17.1",
		"app.kubernetes.io/version": "0.17.1",
	})

	sts := generateStatefulSetsDef(meta, statefulSetParameters{}, owner, initContainerParameters{}, containerParameters{Image: "redis:latest"}, nil)

	assert.Equal(t, map[string]string{
		"app":              meta.Name,
		"redis_setup_type": "replication",
		"role":             "replication",
		"team":             "payments",
	}, sts.Spec.Template.Labels)
	assert.Contains(t, sts.Labels, "helm.sh/chart", "the StatefulSet metadata keeps the chart labels")
}
