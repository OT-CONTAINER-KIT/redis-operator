package k8sutils

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	common "github.com/OT-CONTAINER-KIT/redis-operator/api/common/v1beta2"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/consts"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/features"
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

	// Failover targets the injected service, port and master group rather than
	// values derived in shell, so they stay correct across names/topologies.
	assert.Contains(t, script, `sentinel_cli -h "my-replication-s-hl" -p 26379 SENTINEL FAILOVER customMaster`)
	// The demotion wait is bounded by WaitSeconds, not a hardcoded 30, and by a
	// wall-clock deadline rather than an iteration count.
	assert.Contains(t, script, "DEADLINE=$(( $(date +%s) + 20 ))")
	// Sentinel declining the failover (-NOGOODSLAVE, -INPROGRESS) must skip the
	// wait instead of burning the whole grace budget on a demotion that is
	// never coming.
	assert.Contains(t, script, "FAILOVER_RESULT=$(")
	assert.Contains(t, script, "OK*) ;;")
	assert.Less(t, strings.Index(script, "FAILOVER_RESULT"), strings.Index(script, "DEADLINE="),
		"the failover result must be checked before the demotion wait is entered")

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

func TestGenerateReplicationPreStopTLS(t *testing.T) {
	tests := []struct {
		name         string
		enableTLS    bool
		wantFailover string
		wantTLSCalls int
	}{
		{
			name:         "without TLS",
			enableTLS:    false,
			wantFailover: `FAILOVER_RESULT=$(sentinel_cli -h "my-replication-s-hl" -p 26379 SENTINEL FAILOVER mymaster 2>&1)`,
		},
		{
			// The embedded Sentinel only listens on TLS and requires a client
			// certificate, so the failover call needs the same flags as the
			// local calls or the hook never fails over.
			name:         "with TLS",
			enableTLS:    true,
			wantFailover: `FAILOVER_RESULT=$(sentinel_cli -h "my-replication-s-hl" -p 26379` + GenerateTLSArgs(true) + ` SENTINEL FAILOVER mymaster 2>&1)`,
			wantTLSCalls: 3,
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

			assert.Contains(t, script, tt.wantFailover)
			// The local ROLE check, the failover and the demotion wait.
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
	tests := []struct {
		name               string
		persistenceEnabled *bool
		clusterMode        bool
		nodeConfVolume     bool
		externalConfig     *string
		mountpath          []corev1.VolumeMount
		tlsConfig          *common.TLSConfig
		aclConfig          *common.ACLConfig
		expectedMounts     []corev1.VolumeMount
	}{
		{
			name:               "1. All false or nil",
			persistenceEnabled: nil,
			clusterMode:        false,
			nodeConfVolume:     false,
			externalConfig:     nil,
			mountpath:          []corev1.VolumeMount{},
			tlsConfig:          nil,
			aclConfig:          nil,
			expectedMounts:     []corev1.VolumeMount{},
		},
		{
			name:               "2. Persistence enabled with cluster mode and node conf",
			persistenceEnabled: ptr.To(true),
			clusterMode:        true,
			nodeConfVolume:     true,
			externalConfig:     nil,
			mountpath:          []corev1.VolumeMount{},
			tlsConfig:          nil,
			aclConfig:          nil,
			expectedMounts: []corev1.VolumeMount{
				{
					Name:      "persistent-volume",
					MountPath: "/data",
				},
				{
					Name:      "node-conf",
					MountPath: "/node-conf",
				},
			},
		},
		{
			name:               "3. Persistence enabled with cluster mode and external config",
			persistenceEnabled: ptr.To(true),
			clusterMode:        true,
			nodeConfVolume:     false,
			externalConfig:     ptr.To("some-config"),
			mountpath:          []corev1.VolumeMount{},
			tlsConfig:          nil,
			aclConfig:          nil,
			expectedMounts: []corev1.VolumeMount{
				{
					Name:      "persistent-volume",
					MountPath: "/data",
				},
				{
					Name:      "external-config",
					MountPath: "/etc/redis/external.conf.d",
				},
			},
		},
		{
			name:               "4. Persistence enabled, cluster mode false, node conf true, no tls/acl, with mountpath",
			persistenceEnabled: ptr.To(true),
			clusterMode:        false,
			nodeConfVolume:     true,
			externalConfig:     nil,
			mountpath: []corev1.VolumeMount{
				{
					Name:      "additional-mount",
					MountPath: "/additional",
				},
			},
			tlsConfig:      nil,
			aclConfig:      nil,
			expectedMounts: []corev1.VolumeMount{{Name: "persistent-volume", MountPath: "/data"}, {Name: "additional-mount", MountPath: "/additional"}},
		},
		{
			name:               "5. Only tls enabled",
			persistenceEnabled: nil,
			clusterMode:        false,
			nodeConfVolume:     false,
			externalConfig:     nil,
			mountpath:          []corev1.VolumeMount{},
			tlsConfig:          &common.TLSConfig{},
			aclConfig:          nil,
			expectedMounts:     []corev1.VolumeMount{{Name: "tls-certs", MountPath: "/tls", ReadOnly: true}},
		},
		{
			name:               "6. Only acl enabled (secret)",
			persistenceEnabled: nil,
			clusterMode:        false,
			nodeConfVolume:     false,
			externalConfig:     nil,
			mountpath:          []corev1.VolumeMount{},
			tlsConfig:          nil,
			aclConfig: &common.ACLConfig{
				Secret: &corev1.SecretVolumeSource{SecretName: "acl-secret"},
			},
			expectedMounts: []corev1.VolumeMount{
				{Name: "acl-secret", MountPath: "/etc/redis/user.acl", SubPath: "user.acl"},
			},
		},
		{
			name:               "6b. Only acl enabled (PVC)",
			persistenceEnabled: nil,
			clusterMode:        false,
			nodeConfVolume:     false,
			externalConfig:     nil,
			mountpath:          []corev1.VolumeMount{},
			tlsConfig:          nil,
			aclConfig: &common.ACLConfig{
				PersistentVolumeClaim: ptr.To("acl-pvc"),
			},
			expectedMounts: []corev1.VolumeMount{
				{Name: "acl-pvc", MountPath: "/data/redis"},
			},
		},
		{
			name:               "7. Everything enabled except externalConfig",
			persistenceEnabled: ptr.To(true),
			clusterMode:        true,
			nodeConfVolume:     true,
			externalConfig:     nil,
			mountpath: []corev1.VolumeMount{
				{
					Name:      "additional-mount",
					MountPath: "/additional",
				},
			},
			tlsConfig: &common.TLSConfig{},
			aclConfig: &common.ACLConfig{
				Secret: &corev1.SecretVolumeSource{SecretName: "acl-secret"},
			},
			expectedMounts: []corev1.VolumeMount{
				{Name: "persistent-volume", MountPath: "/data"},
				{Name: "node-conf", MountPath: "/node-conf"},
				{Name: "tls-certs", MountPath: "/tls", ReadOnly: true},
				{Name: "acl-secret", MountPath: "/etc/redis/user.acl", SubPath: "user.acl"},
				{Name: "additional-mount", MountPath: "/additional"},
			},
		},
		{
			name:               "8. Only externalConfig enabled",
			persistenceEnabled: nil,
			clusterMode:        false,
			nodeConfVolume:     false,
			externalConfig:     ptr.To("some-config"),
			mountpath:          []corev1.VolumeMount{},
			tlsConfig:          nil,
			aclConfig:          nil,
			expectedMounts:     []corev1.VolumeMount{{Name: "external-config", MountPath: "/etc/redis/external.conf.d"}},
		},
		{
			name:               "9. Persistence enabled, cluster mode true, node conf true, only acl enabled",
			persistenceEnabled: ptr.To(true),
			clusterMode:        true,
			nodeConfVolume:     true,
			externalConfig:     nil,
			mountpath:          []corev1.VolumeMount{},
			tlsConfig:          nil,
			aclConfig: &common.ACLConfig{
				Secret: &corev1.SecretVolumeSource{SecretName: "acl-secret"},
			},
			expectedMounts: []corev1.VolumeMount{
				{Name: "persistent-volume", MountPath: "/data"},
				{Name: "node-conf", MountPath: "/node-conf"},
				{Name: "acl-secret", MountPath: "/etc/redis/user.acl", SubPath: "user.acl"},
			},
		},
		{
			name:               "10. Persistence enabled, cluster mode false, node conf false, only tls enabled with mountpath",
			persistenceEnabled: ptr.To(true),
			clusterMode:        false,
			nodeConfVolume:     false,
			externalConfig:     nil,
			mountpath: []corev1.VolumeMount{
				{
					Name:      "additional-mount",
					MountPath: "/additional",
				},
			},
			tlsConfig:      &common.TLSConfig{},
			aclConfig:      nil,
			expectedMounts: []corev1.VolumeMount{{Name: "persistent-volume", MountPath: "/data"}, {Name: "tls-certs", MountPath: "/tls", ReadOnly: true}, {Name: "additional-mount", MountPath: "/additional"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getVolumeMount("persistent-volume", tt.persistenceEnabled, tt.clusterMode, tt.nodeConfVolume, tt.externalConfig, tt.mountpath, tt.tlsConfig, tt.aclConfig)
			assert.ElementsMatch(t, tt.expectedMounts, got)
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
	tests := []struct {
		name              string
		existingStsSpec   appsv1.StatefulSetSpec
		updatedStsSpec    appsv1.StatefulSetSpec
		recreateSts       bool
		deletePropagation metav1.DeletionPropagation
		stsPresent        bool
		expectErr         error
	}{
		{
			name: "Update StatefulSet without recreate in existing Statefulset",
			existingStsSpec: appsv1.StatefulSetSpec{
				Replicas: ptr.To(int32(3)),
			},
			updatedStsSpec: appsv1.StatefulSetSpec{
				Replicas: ptr.To(int32(5)),
			},
			recreateSts: false,
			stsPresent:  true,
		},
		{
			name: "Update StatefulSet with recreate in existing Statefulset",
			existingStsSpec: appsv1.StatefulSetSpec{
				Replicas: ptr.To(int32(2)),
			},
			updatedStsSpec: appsv1.StatefulSetSpec{
				Replicas: ptr.To(int32(4)),
			},
			recreateSts: true,
			stsPresent:  true,
		},
		{
			name: "Update StatefulSet without recreate StatefulSet is not present",
			existingStsSpec: appsv1.StatefulSetSpec{
				Replicas: ptr.To(int32(2)),
			},
			updatedStsSpec: appsv1.StatefulSetSpec{
				Replicas: ptr.To(int32(4)),
			},
			recreateSts: false,
			stsPresent:  false,
			expectErr:   kerrors.NewNotFound(schema.GroupResource{Group: "apps", Resource: "statefulsets"}, "test-sts"),
		},
		{
			name: "Update StatefulSet without recreate StatefulSet",
			existingStsSpec: appsv1.StatefulSetSpec{
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"name": "redis",
						},
					},
				},
			},
			updatedStsSpec: appsv1.StatefulSetSpec{
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							"name": "redis-standalone",
						},
					},
				},
			},
			recreateSts: false,
			stsPresent:  true,
		},
		{
			name: "Update StatefulSet failed with Invalid Reason",
			existingStsSpec: appsv1.StatefulSetSpec{
				Replicas: ptr.To(int32(2)),
			},
			updatedStsSpec: appsv1.StatefulSetSpec{
				Replicas: ptr.To(int32(4)),
			},
			recreateSts: true,
			stsPresent:  false,
			expectErr:   kerrors.NewNotFound(schema.GroupResource{Group: "apps", Resource: "statefulsets"}, "test-sts"),
		},
	}

	assert := assert.New(t)

	for i := range tests {
		test := tests[i]
		t.Run(test.name, func(t *testing.T) {
			existingSts := appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sts",
					Namespace: "test-ns",
				},
				Spec: *test.existingStsSpec.DeepCopy(),
			}
			updatedSts := appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sts",
					Namespace: "test-ns",
				},
				Spec: *test.updatedStsSpec.DeepCopy(),
			}
			var client *k8sClientFake.Clientset
			if test.stsPresent {
				client = k8sClientFake.NewSimpleClientset(existingSts.DeepCopyObject())
			} else {
				client = k8sClientFake.NewSimpleClientset()
			}
			err := updateStatefulSet(context.TODO(), client, updatedSts.GetNamespace(), &updatedSts, test.recreateSts, &test.deletePropagation)
			if test.expectErr != nil {
				assert.Error(err, "Expected Error while updating Statefulset")
				assert.Equal(test.expectErr, err)
			} else {
				assert.NoError(err, "Error while updating Statefulset")
			}
			if err == nil {
				getUpdatedSts, err := client.AppsV1().StatefulSets(updatedSts.GetNamespace()).Get(context.TODO(), updatedSts.GetName(), metav1.GetOptions{})
				assert.NoError(err, "Error getting Updted StatefulSet")
				assert.NotEqual(getUpdatedSts.DeepCopy(), existingSts.DeepCopy(), "StatefulSet not updated")
			}
		})
	}
}

func TestCreateOrUpdateStateFul(t *testing.T) {
	tests := []struct {
		name                string
		stsParams           statefulSetParameters
		stsOwnerDef         metav1.OwnerReference
		initContainerParams initContainerParameters
		containerParams     containerParameters
		sidecar             *[]common.Sidecar
		existingStatefulSet appsv1.StatefulSetSpec
		updatedStatefulSet  appsv1.StatefulSetSpec
		stsPresent          bool
		expectErr           error
	}{
		{
			name: "Test1_Create_Statefulset",
			stsParams: statefulSetParameters{
				Replicas: ptr.To(int32(4)),
			},
			stsOwnerDef: metav1.OwnerReference{
				Name: "test-sts",
			},
			initContainerParams: initContainerParameters{
				Image: "redis-init:latest",
			},
			containerParams: containerParameters{
				Image: "redis:latest",
				ReadinessProbe: &corev1.Probe{
					InitialDelaySeconds: int32(5),
				},
				LivenessProbe: &corev1.Probe{
					InitialDelaySeconds: int32(5),
				},
			},
			sidecar: &[]common.Sidecar{
				{
					Name:    "redis-sidecare",
					Command: []string{"/bin/bash", "-c", "/app/restore.bash"},
				},
			},
			existingStatefulSet: appsv1.StatefulSetSpec{
				Replicas: ptr.To(int32(4)),
			},
			stsPresent: false,
		},
		{
			name: "Test2_udpate_Statefulset",
			stsParams: statefulSetParameters{
				Replicas: ptr.To(int32(4)),
			},
			stsOwnerDef: metav1.OwnerReference{
				Name: "test-sts",
			},
			initContainerParams: initContainerParameters{
				Image: "redis-init:latest",
			},
			containerParams: containerParameters{
				Image: "redis:latest",
				ReadinessProbe: &corev1.Probe{
					InitialDelaySeconds: int32(5),
				},
				LivenessProbe: &corev1.Probe{
					InitialDelaySeconds: int32(5),
				},
			},
			sidecar: &[]common.Sidecar{
				{
					Name:    "redis-sidecare",
					Command: []string{"/bin/bash", "-c", "/app/restore.bash"},
				},
			},
			existingStatefulSet: appsv1.StatefulSetSpec{
				Replicas: ptr.To(int32(4)),
			},
			updatedStatefulSet: appsv1.StatefulSetSpec{
				Replicas: ptr.To(int32(6)),
			},
			stsPresent: true,
		},
		{
			name: "Test3_Create_Statefulset_With_Error",
			stsParams: statefulSetParameters{
				Replicas: ptr.To(int32(4)),
			},
			stsOwnerDef: metav1.OwnerReference{
				Name: "test-sts",
			},
			initContainerParams: initContainerParameters{
				Image: "redis-init:latest",
			},
			containerParams: containerParameters{
				Image: "redis:latest",
				ReadinessProbe: &corev1.Probe{
					InitialDelaySeconds: int32(5),
				},
				LivenessProbe: &corev1.Probe{
					InitialDelaySeconds: int32(5),
				},
			},
			sidecar: &[]common.Sidecar{},
			existingStatefulSet: appsv1.StatefulSetSpec{
				Replicas: ptr.To(int32(4)),
			},
			updatedStatefulSet: appsv1.StatefulSetSpec{
				Replicas: ptr.To(int32(-6)),
			},
			stsPresent: false,
			expectErr:  kerrors.NewBadRequest("Invalid Value of Replicas"),
		},
	}

	assert := assert.New(t)

	for i := range tests {
		test := tests[i]
		t.Run(test.name, func(t *testing.T) {
			var client *k8sClientFake.Clientset

			if test.stsPresent {
				existingSts := appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sts",
						Namespace: "test-ns",
					},
					Spec: *test.existingStatefulSet.DeepCopy(),
				}

				updatedSts := appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sts",
						Namespace: "test-ns",
					},
					Spec: *test.updatedStatefulSet.DeepCopy(),
				}
				if test.stsPresent {
					client = k8sClientFake.NewSimpleClientset(existingSts.DeepCopy())
				} else {
					client = k8sClientFake.NewSimpleClientset()
				}
				err := CreateOrUpdateStateFul(context.TODO(), client, updatedSts.GetNamespace(), updatedSts.ObjectMeta, test.stsParams, test.stsOwnerDef, test.initContainerParams, test.containerParams, test.sidecar)
				if test.expectErr != nil {
					assert.Error(err, "Expected Error while updating Statefulset")
					assert.Equal(test.expectErr, err)
				} else {
					assert.NoError(err, "Error while updating Statefulset")
				}
				if err == nil {
					getUpdatedSts, err := client.AppsV1().StatefulSets(updatedSts.GetNamespace()).Get(context.TODO(), updatedSts.GetName(), metav1.GetOptions{})
					assert.NoError(err)
					assert.NotEqual(getUpdatedSts.DeepCopy(), existingSts.DeepCopy(), "StatefulSet Updated")
				}
			} else {
				updatedSts := appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sts",
						Namespace: "",
					},
					Spec: *test.updatedStatefulSet.DeepCopy(),
				}

				client = k8sClientFake.NewSimpleClientset()

				err := CreateOrUpdateStateFul(context.TODO(), client, updatedSts.GetNamespace(), updatedSts.ObjectMeta, test.stsParams, test.stsOwnerDef, test.initContainerParams, test.containerParams, test.sidecar)
				assert.Nil(err)
			}
		})
	}
}

func TestCreateOrUpdateResizingPVC(t *testing.T) {
	tests := []struct {
		name                     string
		startingPVCSize          string
		newPVCSize               string
		recreateStatefulSet      bool
		expectedVCTUpdate        bool
		expectedAnnotationUpdate bool
		expectErr                error
	}{
		{
			name:                     "NoPVCSizeChangeResultsInNoSTSUpdate",
			startingPVCSize:          "2Gi",
			newPVCSize:               "2Gi",
			recreateStatefulSet:      true,
			expectedVCTUpdate:        false,
			expectedAnnotationUpdate: false,
			expectErr:                nil,
		},
		{
			name:                     "NoPVCSizeChangeResultsInNoSTSUpdate_2",
			startingPVCSize:          "2Gi",
			newPVCSize:               "2Gi",
			recreateStatefulSet:      false,
			expectedVCTUpdate:        false,
			expectedAnnotationUpdate: false,
			expectErr:                nil,
		},
		{
			name:                     "PVCSizeChangeResultsInSTSUpdate",
			startingPVCSize:          "2Gi",
			newPVCSize:               "3Gi",
			recreateStatefulSet:      true,
			expectedVCTUpdate:        true,
			expectedAnnotationUpdate: true,
			expectErr:                nil,
		},
		{
			name:                     "PVCResizeChangesAnnotationOnlyIfRecreateNotEnabled",
			startingPVCSize:          "2Gi",
			newPVCSize:               "3Gi",
			recreateStatefulSet:      false,
			expectedVCTUpdate:        false,
			expectedAnnotationUpdate: true,
			expectErr:                nil,
		},
	}

	stsOwnerDef := metav1.OwnerReference{
		Name:       "test-sts",
		Kind:       "StatefulSet",
		APIVersion: "apps/v1",
		UID:        "12345",
	}
	initContainerParams := initContainerParameters{Image: "redis-init:latest"}
	containerParams := containerParameters{
		PersistenceEnabled: ptr.To(true),
	}
	sidecar := &[]common.Sidecar{}
	objMeta := metav1.ObjectMeta{
		Name:      "test-sts",
		Namespace: "test-ns",
		UID:       "12345",
	}

	for i := range tests {
		test := tests[i]
		t.Run(test.name, func(t *testing.T) {
			stsParams := statefulSetParameters{
				Replicas:            ptr.To(int32(4)),
				RecreateStatefulSet: test.recreateStatefulSet,
				NodeConfVolume:      true,
				NodeConfPersistentVolumeClaim: corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name: "node-conf",
						Annotations: map[string]string{
							"redis.opstreelabs.in":       "true",
							"redis.opstreelabs.instance": "test-sts",
						},
					},
					Spec: corev1.PersistentVolumeClaimSpec{
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceStorage: resource.MustParse("1Gi"),
							},
						},
					},
				},
				PersistentVolumeClaim: corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name: objMeta.Name,
						Annotations: map[string]string{
							"redis.opstreelabs.in":       "true",
							"redis.opstreelabs.instance": "test-sts",
						},
					},
					Spec: corev1.PersistentVolumeClaimSpec{
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceStorage: resource.MustParse(test.startingPVCSize),
							},
						},
					},
				},
			}
			client := k8sClientFake.NewSimpleClientset()
			// create the STS with the initial params and PVC so that we know there shouldn't be any other differences
			err := CreateOrUpdateStateFul(context.Background(), client, objMeta.Namespace, objMeta,
				stsParams, stsOwnerDef, initContainerParams, containerParams, sidecar)
			require.NoError(t, err, "Error while creating Statefulset")
			getCreatedSts, err := client.AppsV1().StatefulSets(objMeta.Namespace).Get(context.Background(), objMeta.Name, metav1.GetOptions{})
			require.NoError(t, err, "Error getting StatefulSet")

			// only change the PVC sizes from the original request to create the STS
			stsParams.PersistentVolumeClaim.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse(test.newPVCSize)

			err = CreateOrUpdateStateFul(context.Background(), client, objMeta.Namespace, objMeta,
				stsParams, stsOwnerDef, initContainerParams, containerParams, sidecar)

			if test.expectErr != nil {
				require.Error(t, err, "Expected Error while updating Statefulset")
				require.Equal(t, test.expectErr, err)
				getUpdatedSts, err := client.AppsV1().StatefulSets(objMeta.Namespace).Get(context.Background(), objMeta.Name, metav1.GetOptions{})
				require.NoError(t, err, "Error getting StatefulSet")
				require.Equal(t, getCreatedSts, getUpdatedSts)
			} else {
				require.NoError(t, err, "Error while updating Statefulset")
				getUpdatedSts, err := client.AppsV1().StatefulSets(objMeta.Namespace).Get(context.Background(), objMeta.Name, metav1.GetOptions{})
				require.NoError(t, err)
				if test.expectedAnnotationUpdate {
					expected := resource.MustParse(test.newPVCSize)
					require.Equal(t, strconv.FormatInt(expected.Value(), 10), getUpdatedSts.Annotations["storageCapacity"])
				}
				if test.expectedVCTUpdate {
					require.Equal(t, resource.MustParse(test.newPVCSize), getUpdatedSts.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[corev1.ResourceStorage])
				} else {
					require.Equal(t, resource.MustParse(test.startingPVCSize), getUpdatedSts.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests[corev1.ResourceStorage])
				}
			}
		})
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

func TestGenerateContainerDef(t *testing.T) {
	probe := corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			Exec: &corev1.ExecAction{
				Command: []string{"sh", "-ec", redisCLIAuthSanitizer + "\nRESP=\"$(redis-cli -h $(hostname) -p ${REDIS_PORT} ping)\"\n[ \"$RESP\" = \"PONG\" ]"},
			},
		},
	}
	tests := []struct {
		name                    string
		containerName           string
		containerDef            containerParameters
		expectedContainerDef    []corev1.Container
		redisClusterMode        bool
		containerNodeConfVolume bool
		containerEnableMetrics  bool
		containerExternalConfig *string
		redisClusterVersion     *string
		containerMountPaths     []corev1.VolumeMount
		sideCareContainer       []common.Sidecar
	}{
		{
			name:          "redis-1",
			containerName: "redis",
			containerDef: containerParameters{
				Image:              "redis:latest",
				ImagePullPolicy:    corev1.PullAlways,
				EnabledPassword:    ptr.To(false),
				PersistenceEnabled: ptr.To(false),
				AdditionalEnvVariable: &[]corev1.EnvVar{
					{
						Name:  "Add_ENV",
						Value: "Add_Value",
					},
				},
			},
			expectedContainerDef: []corev1.Container{
				{
					Name:            "redis",
					Image:           "redis:latest",
					ImagePullPolicy: corev1.PullAlways,
					VolumeMounts:    getVolumeMount("redisVolume", ptr.To(false), false, false, nil, []corev1.VolumeMount{}, nil, nil),
					// Command:         []string{"/bin/bash", "-c", "/app/restore.bash"},
					Env: []corev1.EnvVar{
						{
							Name:  "REDIS_ADDR",
							Value: "redis://localhost:6379",
						},
						{
							Name:  "REDIS_MAJOR_VERSION",
							Value: "1.0",
						},
						{
							Name:  "SERVER_MODE",
							Value: "",
						},
						{
							Name:  "SETUP_MODE",
							Value: "",
						},
						{
							Name:  "Add_ENV",
							Value: "Add_Value",
						},
					},
					ReadinessProbe: &probe,
					LivenessProbe:  &probe,
				},
			},
			redisClusterMode:        false,
			containerNodeConfVolume: false,
			containerEnableMetrics:  false,
			containerExternalConfig: nil,
			redisClusterVersion:     ptr.To("1.0"),
			containerMountPaths:     []corev1.VolumeMount{},
			sideCareContainer:       []common.Sidecar{},
		},
		{
			name:          "redis-2",
			containerName: "redis",
			containerDef: containerParameters{
				Image:              "redis:latest",
				ImagePullPolicy:    corev1.PullAlways,
				EnabledPassword:    ptr.To(false),
				PersistenceEnabled: ptr.To(false),
				Resources: &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("250m"),
						corev1.ResourceMemory: resource.MustParse("64Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					},
				},
			},
			expectedContainerDef: []corev1.Container{
				{
					Name:            "redis",
					Image:           "redis:latest",
					ImagePullPolicy: corev1.PullAlways,
					VolumeMounts: getVolumeMount("redisVolume", ptr.To(false), false, false, nil, []corev1.VolumeMount{
						{
							Name:      "external-config",
							ReadOnly:  false,
							MountPath: "/etc/redis/external.conf.d",
						},
					}, nil, nil),
					// Command:         []string{"/bin/bash", "-c", "/app/restore.bash"},
					Env: []corev1.EnvVar{
						{
							Name:  "REDIS_ADDR",
							Value: "redis://localhost:6379",
						},
						{
							Name:  "REDIS_MAJOR_VERSION",
							Value: "1.0",
						},
						{
							Name:  "SERVER_MODE",
							Value: "",
						},
						{
							Name:  "SETUP_MODE",
							Value: "",
						},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("250m"),
							corev1.ResourceMemory: resource.MustParse("64Mi"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("500m"),
							corev1.ResourceMemory: resource.MustParse("128Mi"),
						},
					},
					ReadinessProbe: &probe,
					LivenessProbe:  &probe,
				},
				{
					Name: "redis-exporter",
					Ports: []corev1.ContainerPort{
						{
							Name:          "redis-exporter",
							ContainerPort: 9121,
							Protocol:      corev1.ProtocolTCP,
						},
					},
				},
				{
					Name:            "redis-sidecare",
					Image:           "redis-sidecar:latest",
					ImagePullPolicy: corev1.PullAlways,
					Env: []corev1.EnvVar{
						{
							Name:  "REDISEXPORTER",
							Value: "ENVVALUE",
						},
					},
					Resources:    corev1.ResourceRequirements{},
					VolumeMounts: []corev1.VolumeMount{},
					Command:      []string{"/bin/bash", "-c", "/app/restore.bash"},
					Ports: []corev1.ContainerPort{
						{
							Name:          "redis-sidecare",
							ContainerPort: 7000,
							Protocol:      corev1.ProtocolTCP,
						},
					},
				},
			},
			redisClusterMode:        false,
			containerNodeConfVolume: false,
			containerEnableMetrics:  true,
			containerExternalConfig: ptr.To("some-config"),
			redisClusterVersion:     ptr.To("1.0"),
			containerMountPaths:     []corev1.VolumeMount{},
			sideCareContainer: []common.Sidecar{
				{
					Name:            "redis-sidecare",
					Image:           "redis-sidecar:latest",
					ImagePullPolicy: corev1.PullAlways,
					EnvVars: &[]corev1.EnvVar{
						{
							Name:  "REDISEXPORTER",
							Value: "ENVVALUE",
						},
					},
					Resources: &corev1.ResourceRequirements{},
					Volumes:   &[]corev1.VolumeMount{},
					Command:   []string{"/bin/bash", "-c", "/app/restore.bash"},
					Ports: &[]corev1.ContainerPort{
						{
							Name:          "redis-sidecare",
							ContainerPort: 7000,
							Protocol:      corev1.ProtocolTCP,
						},
					},
				},
			},
		},
	}

	for i := range tests {
		test := tests[i]
		t.Run(test.name, func(t *testing.T) {
			containerDef := generateContainerDef(test.containerName, test.containerDef, test.redisClusterMode, test.containerNodeConfVolume, test.containerEnableMetrics, test.containerExternalConfig, test.redisClusterVersion, test.containerMountPaths, test.sideCareContainer)
			assert.Equal(t, containerDef, test.expectedContainerDef, "Container Configuration")
		})
	}
}

func TestGenerateInitContainerDef(t *testing.T) {
	tests := []struct {
		name                     string
		initContainerName        string
		initContainerDef         initContainerParameters
		expectedInitContainerDef []corev1.Container
		mountPaths               []corev1.VolumeMount
	}{
		{
			name:              "Test1_With_Resources_AdditionalENV",
			initContainerName: "redis",
			initContainerDef: initContainerParameters{
				Enabled:            ptr.To(true),
				Image:              "redis-init-container:latest",
				ImagePullPolicy:    corev1.PullAlways,
				Command:            []string{"/bin/bash", "-c", "/app/restore.bash"},
				PersistenceEnabled: ptr.To(false),
				Resources: &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("220m"),
						corev1.ResourceMemory: resource.MustParse("500Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("250m"),
						corev1.ResourceMemory: resource.MustParse("500Mi"),
					},
				},
				AdditionalEnvVariable: &[]corev1.EnvVar{
					{
						Name:  "TLS_MODE",
						Value: "true",
					},
				},
			},
			expectedInitContainerDef: []corev1.Container{
				{
					Name:            "initredis",
					Image:           "redis-init-container:latest",
					Command:         []string{"/bin/bash", "-c", "/app/restore.bash"},
					ImagePullPolicy: corev1.PullAlways,
					VolumeMounts:    getVolumeMount("redisVolume", ptr.To(false), false, false, nil, []corev1.VolumeMount{}, nil, nil),
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("220m"),
							corev1.ResourceMemory: resource.MustParse("500Mi"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("250m"),
							corev1.ResourceMemory: resource.MustParse("500Mi"),
						},
					},
					Env: []corev1.EnvVar{
						{
							Name:  "TLS_MODE",
							Value: "true",
						},
					},
				},
			},
			mountPaths: []corev1.VolumeMount{},
		},
		{
			name:              "Test2_With_Volume",
			initContainerName: "redis",
			initContainerDef: initContainerParameters{
				Enabled:            ptr.To(true),
				Image:              "redis-init-container:latest",
				ImagePullPolicy:    corev1.PullAlways,
				Command:            []string{"/bin/bash", "-c", "/app/restore.bash"},
				PersistenceEnabled: ptr.To(true),
			},
			expectedInitContainerDef: []corev1.Container{
				{
					Name:            "initredis",
					Image:           "redis-init-container:latest",
					Command:         []string{"/bin/bash", "-c", "/app/restore.bash"},
					ImagePullPolicy: corev1.PullAlways,
					VolumeMounts: getVolumeMount("redis", ptr.To(true), false, false, nil, []corev1.VolumeMount{
						{
							Name:      "Redis-1",
							MountPath: "/data",
						},
					}, nil, nil),
					Env: []corev1.EnvVar{},
				},
			},
			mountPaths: []corev1.VolumeMount{
				{
					Name:      "Redis-1",
					MountPath: "/data",
				},
			},
		},
	}

	for i := range tests {
		test := tests[i]
		t.Run(test.name, func(t *testing.T) {
			initContainer := generateInitContainerDef("", test.initContainerName, test.initContainerDef, nil, test.mountPaths, containerParameters{}, ptr.To("v6"))
			assert.Equal(t, initContainer, test.expectedInitContainerDef, "Init Container Configuration")
		})
	}
}

func TestGenerateInitContainerDefWithSecurityContext(t *testing.T) {
	// Save original feature gate state
	originalEnabled := features.Enabled(features.GenerateConfigInInitContainer)

	// Test cases for SecurityContext functionality
	tests := []struct {
		name                     string
		initContainerName        string
		initContainerDef         initContainerParameters
		featureEnabled           bool
		expectedInitContainerDef []corev1.Container
		mountPaths               []corev1.VolumeMount
	}{
		{
			name:              "Test with SecurityContext when feature is enabled",
			initContainerName: "redis",
			initContainerDef: initContainerParameters{
				Enabled:            ptr.To(true),
				Image:              "redis-init-container:latest",
				ImagePullPolicy:    corev1.PullAlways,
				Command:            []string{"/bin/bash", "-c", "/app/restore.bash"},
				PersistenceEnabled: ptr.To(false),
				SecurityContext: &corev1.SecurityContext{
					RunAsUser:  ptr.To(int64(1000)),
					RunAsGroup: ptr.To(int64(1000)),
				},
				Resources: &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("100m"),
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					},
				},
			},
			featureEnabled: true,
			expectedInitContainerDef: []corev1.Container{
				{
					Name:            "init-config",
					Image:           "redis-operator:latest", // This will be the operator image
					ImagePullPolicy: corev1.PullIfNotPresent,
					Command:         []string{"/operator", "agent"},
					Args:            []string{"bootstrap"},
					SecurityContext: &corev1.SecurityContext{
						RunAsUser:  ptr.To(int64(1000)),
						RunAsGroup: ptr.To(int64(1000)),
					},
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      "config",
							MountPath: "/etc/redis",
						},
					},
				},
				{
					Name:            "initredis",
					Image:           "redis-init-container:latest",
					Command:         []string{"/bin/bash", "-c", "/app/restore.bash"},
					ImagePullPolicy: corev1.PullAlways,
					VolumeMounts:    getVolumeMount("redis", ptr.To(false), false, false, nil, []corev1.VolumeMount{}, nil, nil),
					SecurityContext: &corev1.SecurityContext{
						RunAsUser:  ptr.To(int64(1000)),
						RunAsGroup: ptr.To(int64(1000)),
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100m"),
							corev1.ResourceMemory: resource.MustParse("128Mi"),
						},
					},
					Env: []corev1.EnvVar{},
				},
			},
			mountPaths: []corev1.VolumeMount{},
		},
		{
			name:              "Test with SecurityContext when feature is disabled",
			initContainerName: "redis",
			initContainerDef: initContainerParameters{
				Enabled:            ptr.To(true),
				Image:              "redis-init-container:latest",
				ImagePullPolicy:    corev1.PullAlways,
				Command:            []string{"/bin/bash", "-c", "/app/restore.bash"},
				PersistenceEnabled: ptr.To(false),
				SecurityContext: &corev1.SecurityContext{
					RunAsUser:  ptr.To(int64(1000)),
					RunAsGroup: ptr.To(int64(1000)),
				},
				Resources: &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("100m"),
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					},
				},
			},
			featureEnabled: false,
			expectedInitContainerDef: []corev1.Container{
				{
					Name:            "initredis",
					Image:           "redis-init-container:latest",
					Command:         []string{"/bin/bash", "-c", "/app/restore.bash"},
					ImagePullPolicy: corev1.PullAlways,
					VolumeMounts:    getVolumeMount("redis", ptr.To(false), false, false, nil, []corev1.VolumeMount{}, nil, nil),
					SecurityContext: &corev1.SecurityContext{
						RunAsUser:  ptr.To(int64(1000)),
						RunAsGroup: ptr.To(int64(1000)),
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100m"),
							corev1.ResourceMemory: resource.MustParse("128Mi"),
						},
					},
					Env: []corev1.EnvVar{},
				},
			},
			mountPaths: []corev1.VolumeMount{},
		},
		{
			name:              "Test without SecurityContext when feature is enabled",
			initContainerName: "redis",
			initContainerDef: initContainerParameters{
				Enabled:            ptr.To(true),
				Image:              "redis-init-container:latest",
				ImagePullPolicy:    corev1.PullAlways,
				Command:            []string{"/bin/bash", "-c", "/app/restore.bash"},
				PersistenceEnabled: ptr.To(false),
				Resources: &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("100m"),
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					},
				},
			},
			featureEnabled: true,
			expectedInitContainerDef: []corev1.Container{
				{
					Name:            "init-config",
					Image:           "redis-operator:latest", // This will be the operator image
					ImagePullPolicy: corev1.PullIfNotPresent,
					Command:         []string{"/operator", "agent"},
					Args:            []string{"bootstrap"},
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      "config",
							MountPath: "/etc/redis",
						},
					},
				},
				{
					Name:            "initredis",
					Image:           "redis-init-container:latest",
					Command:         []string{"/bin/bash", "-c", "/app/restore.bash"},
					ImagePullPolicy: corev1.PullAlways,
					VolumeMounts:    getVolumeMount("redis", ptr.To(false), false, false, nil, []corev1.VolumeMount{}, nil, nil),
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100m"),
							corev1.ResourceMemory: resource.MustParse("128Mi"),
						},
					},
					Env: []corev1.EnvVar{},
				},
			},
			mountPaths: []corev1.VolumeMount{},
		},
		{
			name:              "Test sentinel role with SecurityContext when feature is enabled",
			initContainerName: "sentinel",
			initContainerDef: initContainerParameters{
				Enabled:            ptr.To(true),
				Image:              "redis-sentinel-init:latest",
				ImagePullPolicy:    corev1.PullAlways,
				Command:            []string{"/bin/bash", "-c", "/app/sentinel-init.bash"},
				PersistenceEnabled: ptr.To(false),
				SecurityContext: &corev1.SecurityContext{
					RunAsUser:  ptr.To(int64(999)),
					RunAsGroup: ptr.To(int64(999)),
				},
			},
			featureEnabled: true,
			expectedInitContainerDef: []corev1.Container{
				{
					Name:            "init-config",
					Image:           "redis-operator:latest", // This will be the operator image
					ImagePullPolicy: corev1.PullIfNotPresent,
					Command:         []string{"/operator", "agent"},
					Args:            []string{"bootstrap", "--sentinel"},
					SecurityContext: &corev1.SecurityContext{
						RunAsUser:  ptr.To(int64(999)),
						RunAsGroup: ptr.To(int64(999)),
					},
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      "config",
							MountPath: "/etc/redis",
						},
					},
				},
				{
					Name:            "initsentinel",
					Image:           "redis-sentinel-init:latest",
					Command:         []string{"/bin/bash", "-c", "/app/sentinel-init.bash"},
					ImagePullPolicy: corev1.PullAlways,
					VolumeMounts:    getVolumeMount("sentinel", ptr.To(false), false, false, nil, []corev1.VolumeMount{}, nil, nil),
					SecurityContext: &corev1.SecurityContext{
						RunAsUser:  ptr.To(int64(999)),
						RunAsGroup: ptr.To(int64(999)),
					},
					Resources: corev1.ResourceRequirements{},
					Env:       []corev1.EnvVar{},
				},
			},
			mountPaths: []corev1.VolumeMount{},
		},
	}

	for i := range tests {
		test := tests[i]
		t.Run(test.name, func(t *testing.T) {
			// Set feature gate state for this test
			if test.featureEnabled {
				if err := features.MutableFeatureGate.Set("GenerateConfigInInitContainer=true"); err != nil {
					t.Fatalf("failed to set feature gate: %v", err)
				}
			} else {
				if err := features.MutableFeatureGate.Set("GenerateConfigInInitContainer=false"); err != nil {
					t.Fatalf("failed to set feature gate: %v", err)
				}
			}

			// Note: The operator image will be determined by the actual implementation
			// We'll test the SecurityContext functionality without mocking the image

			initContainer := generateInitContainerDef("", test.initContainerName, test.initContainerDef, nil, test.mountPaths, containerParameters{}, ptr.To("v6"))

			// Verify the SecurityContext is correctly applied
			if test.featureEnabled {
				// When feature is enabled, we should have both init-config and user init container
				assert.Len(t, initContainer, 2, "Should have 2 init containers when feature is enabled")

				// Check init-config container
				initConfigContainer := initContainer[0]
				assert.Equal(t, "init-config", initConfigContainer.Name)
				assert.Equal(t, test.initContainerDef.SecurityContext, initConfigContainer.SecurityContext, "init-config container should have SecurityContext")

				// Check user init container
				userInitContainer := initContainer[1]
				assert.Equal(t, "init"+test.initContainerName, userInitContainer.Name)
				assert.Equal(t, test.initContainerDef.SecurityContext, userInitContainer.SecurityContext, "user init container should have SecurityContext")
			} else {
				// When feature is disabled, we should only have user init container
				assert.Len(t, initContainer, 1, "Should have 1 init container when feature is disabled")

				userInitContainer := initContainer[0]
				assert.Equal(t, "init"+test.initContainerName, userInitContainer.Name)
				assert.Equal(t, test.initContainerDef.SecurityContext, userInitContainer.SecurityContext, "user init container should have SecurityContext")
			}
		})
	}

	// Restore original feature gate state
	if originalEnabled {
		if err := features.MutableFeatureGate.Set("GenerateConfigInInitContainer=true"); err != nil {
			t.Fatalf("failed to restore feature gate: %v", err)
		}
	} else {
		if err := features.MutableFeatureGate.Set("GenerateConfigInInitContainer=false"); err != nil {
			t.Fatalf("failed to restore feature gate: %v", err)
		}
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
	tests := []struct {
		name                string
		role                string
		enabledPassword     *bool
		secretName          *string
		secretKey           *string
		persistenceEnabled  *bool
		tlsConfig           *common.TLSConfig
		aclConfig           *common.ACLConfig
		envVar              *[]corev1.EnvVar
		port                *int
		clusterVersion      *string
		expectedEnvironment []corev1.EnvVar
	}{
		{
			name:               "Test with role sentinel, metrics true, password true, persistence true, exporter env, tls enabled, acl enabled and env var",
			role:               "sentinel",
			enabledPassword:    ptr.To(true),
			secretName:         ptr.To("test-secret"),
			secretKey:          ptr.To("test-key"),
			persistenceEnabled: ptr.To(true),
			tlsConfig: &common.TLSConfig{
				CaCertFile:  "test_ca.crt",
				CertKeyFile: "test_tls.crt",
				KeyFile:     "test_tls.key",
				Secret: corev1.SecretVolumeSource{
					SecretName: "tls-secret",
				},
			},
			aclConfig: &common.ACLConfig{
				Secret: &corev1.SecretVolumeSource{
					SecretName: "acl-secret",
				},
			},
			envVar: &[]corev1.EnvVar{
				{Name: "TEST_ENV", Value: "test-value"},
			},
			clusterVersion: ptr.To("v6"),
			expectedEnvironment: []corev1.EnvVar{
				{Name: "ACL_FILE_PATH", Value: "/etc/redis/user.acl"},
				{Name: "ACL_MODE", Value: "true"},
				{Name: "PERSISTENCE_ENABLED", Value: "true"},
				{Name: "REDIS_ADDR", Value: "redis://localhost:26379"},
				{Name: "TLS_MODE", Value: "true"},
				{Name: "REDIS_TLS_CA_CERT", Value: path.Join("/tls/", "test_ca.crt")},
				{Name: "REDIS_TLS_CERT", Value: path.Join("/tls/", "test_tls.crt")},
				{Name: "REDIS_TLS_CERT_KEY", Value: path.Join("/tls/", "test_tls.key")},
				{Name: "REDIS_PASSWORD", ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "test-secret",
						},
						Key: "test-key",
					},
				}},
				{Name: "REDISCLI_AUTH", ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "test-secret",
						},
						Key: "test-key",
					},
				}},
				{Name: "SERVER_MODE", Value: "sentinel"},
				{Name: "SETUP_MODE", Value: "sentinel"},
				{Name: "TEST_ENV", Value: "test-value"},
				{Name: "REDIS_MAJOR_VERSION", Value: "v6"},
			},
		},
		{
			name:               "Test with role redis, metrics false, password nil, persistence nil, exporter nil, tls nil, acl nil and nil env var",
			role:               "redis",
			enabledPassword:    nil,
			secretName:         nil,
			secretKey:          nil,
			persistenceEnabled: nil,
			tlsConfig:          nil,
			aclConfig:          nil,
			envVar:             nil,
			port:               nil,
			clusterVersion:     nil,
			expectedEnvironment: []corev1.EnvVar{
				{Name: "REDIS_ADDR", Value: "redis://localhost:6379"},
				{Name: "SERVER_MODE", Value: "redis"},
				{Name: "SETUP_MODE", Value: "redis"},
			},
		},
		{
			name:               "Test with role redis, metrics false, password nil, persistence false, exporter nil, tls nil, acl nil and nil env var",
			role:               "sentinel",
			enabledPassword:    nil,
			secretName:         nil,
			secretKey:          nil,
			persistenceEnabled: ptr.To(false),
			tlsConfig:          nil,
			aclConfig:          nil,
			envVar:             nil,
			expectedEnvironment: []corev1.EnvVar{
				{Name: "REDIS_ADDR", Value: "redis://localhost:26379"},
				{Name: "SERVER_MODE", Value: "sentinel"},
				{Name: "SETUP_MODE", Value: "sentinel"},
			},
		},
		{
			name:               "Test with role cluster, metrics true, password true, persistence true, exporter env, tls nil, acl enabled and env var",
			role:               "cluster",
			enabledPassword:    ptr.To(true),
			secretName:         ptr.To("test-secret"),
			secretKey:          ptr.To("test-key"),
			persistenceEnabled: ptr.To(true),
			tlsConfig:          nil,
			aclConfig: &common.ACLConfig{
				Secret: &corev1.SecretVolumeSource{SecretName: "acl-secret"},
			},
			envVar: &[]corev1.EnvVar{
				{Name: "TEST_ENV", Value: "test-value"},
			},
			port: ptr.To(6380),
			expectedEnvironment: []corev1.EnvVar{
				{Name: "ACL_FILE_PATH", Value: "/etc/redis/user.acl"},
				{Name: "ACL_MODE", Value: "true"},
				{Name: "PERSISTENCE_ENABLED", Value: "true"},
				{Name: "REDIS_ADDR", Value: "redis://localhost:6379"},
				{Name: "REDIS_PASSWORD", ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "test-secret",
						},
						Key: "test-key",
					},
				}},
				{Name: "REDISCLI_AUTH", ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "test-secret",
						},
						Key: "test-key",
					},
				}},
				{Name: "SERVER_MODE", Value: "cluster"},
				{Name: "SETUP_MODE", Value: "cluster"},
				{Name: "TEST_ENV", Value: "test-value"},
				{Name: "REDIS_PORT", Value: "6380"},
			},
		},
		{
			name:               "Test with cluster role and acl pvc",
			role:               "cluster",
			enabledPassword:    ptr.To(true),
			secretName:         ptr.To("test-secret"),
			secretKey:          ptr.To("test-key"),
			persistenceEnabled: ptr.To(true),
			tlsConfig:          nil,
			aclConfig: &common.ACLConfig{
				PersistentVolumeClaim: ptr.To("acl-pvc"),
			},
			envVar: nil,
			port:   ptr.To(6381),
			expectedEnvironment: []corev1.EnvVar{
				{Name: "ACL_FILE_PATH", Value: "/data/redis/user.acl"},
				{Name: "ACL_MODE", Value: "true"},
				{Name: "PERSISTENCE_ENABLED", Value: "true"},
				{Name: "REDIS_ADDR", Value: "redis://localhost:6379"},
				{Name: "REDIS_PASSWORD", ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "test-secret",
						},
						Key: "test-key",
					},
				}},
				{Name: "REDISCLI_AUTH", ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "test-secret",
						},
						Key: "test-key",
					},
				}},
				{Name: "REDIS_PORT", Value: "6381"},
				{Name: "SERVER_MODE", Value: "cluster"},
				{Name: "SETUP_MODE", Value: "cluster"},
			},
		},
		{
			name:               "Test with cluster role and only metrics enabled",
			role:               "cluster",
			enabledPassword:    nil,
			secretName:         nil,
			secretKey:          nil,
			persistenceEnabled: nil,
			tlsConfig:          nil,
			aclConfig:          nil,
			envVar:             nil,
			expectedEnvironment: []corev1.EnvVar{
				{Name: "REDIS_ADDR", Value: "redis://localhost:6379"},
				{Name: "SERVER_MODE", Value: "cluster"},
				{Name: "SETUP_MODE", Value: "cluster"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actualEnvironment := getEnvironmentVariables(tt.role, tt.enabledPassword, tt.secretName,
				tt.secretKey, tt.persistenceEnabled, tt.tlsConfig, tt.aclConfig, tt.envVar, tt.port, tt.clusterVersion, nil, nil)

			assert.ElementsMatch(t, tt.expectedEnvironment, actualEnvironment)
		})
	}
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

func TestGenerateStatefulSetsDef(t *testing.T) {
	probe := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			Exec: &corev1.ExecAction{
				Command: []string{"sh", "-ec", redisCLIAuthSanitizer + "\nRESP=\"$(redis-cli -h $(hostname) -p ${REDIS_PORT} ping)\"\n[ \"$RESP\" = \"PONG\" ]"},
			},
		},
	}
	probeWithTLS := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			Exec: &corev1.ExecAction{
				Command: []string{"sh", "-ec", redisCLIAuthSanitizer + "\nRESP=\"$(redis-cli -h $(hostname) -p ${REDIS_PORT} --tls --cert ${REDIS_TLS_CERT} --key ${REDIS_TLS_CERT_KEY} ${REDIS_TLS_CA_CERT:+--cacert} ${REDIS_TLS_CA_CERT} ping)\"\n[ \"$RESP\" = \"PONG\" ]"},
			},
		},
	}
	tests := []struct {
		name                string
		statefulSetMeta     metav1.ObjectMeta
		stsParams           statefulSetParameters
		expectedStsDef      *appsv1.StatefulSet
		stsOwnerDef         metav1.OwnerReference
		initContainerParams initContainerParameters
		containerParams     containerParameters
		sideCareContainer   []common.Sidecar
	}{
		{
			name: "Test1_With_cluster_mode_ExternalConfig_tls",
			statefulSetMeta: metav1.ObjectMeta{
				Name:      "test-sts",
				Namespace: "test-sts",
				Annotations: map[string]string{
					"redis.opstreelabs.in":       "true",
					"redis.opstreelabs.instance": "test-sts",
				},
			},
			stsOwnerDef: metav1.OwnerReference{
				Kind:       "StatefulSet",
				APIVersion: "apps/v1",
				Name:       "test-sts",
			},
			stsParams: statefulSetParameters{
				Replicas:       ptr.To(int32(3)),
				ClusterMode:    true,
				NodeConfVolume: true,
				ExternalConfig: ptr.To(""),
				Tolerations: &[]corev1.Toleration{
					{
						Key:      "node.kubernetes.io/unreachable",
						Operator: corev1.TolerationOpExists,
						Effect:   corev1.TaintEffectNoExecute,
					},
				},
				ServiceAccountName: ptr.To("redis"),
			},
			expectedStsDef: &appsv1.StatefulSet{
				TypeMeta: metav1.TypeMeta{
					Kind:       "StatefulSet",
					APIVersion: "apps/v1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sts",
					Namespace: "test-sts",
					OwnerReferences: []metav1.OwnerReference{
						{
							Kind:       "StatefulSet",
							APIVersion: "apps/v1",
							Name:       "test-sts",
						},
					},
					Annotations: map[string]string{
						"redis.opstreelabs.in":       "true",
						"redis.opstreelabs.instance": "test-sts",
					},
				},
				Spec: appsv1.StatefulSetSpec{
					ServiceName: "test-sts-headless",
					Selector: &metav1.LabelSelector{
						MatchLabels: map[string]string{},
					},
					Replicas: ptr.To(int32(3)),
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								"redis.opstreelabs.in":       "true",
								"redis.opstreelabs.instance": "test-sts",
							},
						},
						Spec: corev1.PodSpec{
							Tolerations: []corev1.Toleration{
								{
									Key:      "node.kubernetes.io/unreachable",
									Operator: corev1.TolerationOpExists,
									Effect:   corev1.TaintEffectNoExecute,
								},
							},
							ServiceAccountName: "redis",
							InitContainers:     []corev1.Container{},
							Containers: []corev1.Container{
								{
									Name:  "test-sts",
									Image: "redis:latest",
									Env: []corev1.EnvVar{
										{
											Name:  "ACL_FILE_PATH",
											Value: "/etc/redis/user.acl",
										},
										{
											Name:  "ACL_MODE",
											Value: "true",
										},
										{
											Name:  "REDIS_ADDR",
											Value: "redis://localhost:6379",
										},
										{
											Name:  "REDIS_MAJOR_VERSION",
											Value: "1.0",
										},
										{
											Name:  "REDIS_TLS_CERT",
											Value: path.Join("/tls/", "tls.crt"),
										},
										{
											Name:  "REDIS_TLS_CERT_KEY",
											Value: path.Join("/tls/", "tls.key"),
										},
										{
											Name:  "SERVER_MODE",
											Value: "",
										},
										{
											Name:  "SETUP_MODE",
											Value: "",
										},
										{
											Name:  "TLS_MODE",
											Value: "true",
										},
									},
									ReadinessProbe: probeWithTLS,
									LivenessProbe:  probeWithTLS,
									VolumeMounts: []corev1.VolumeMount{
										{
											Name:      "tls-certs",
											MountPath: "/tls",
											ReadOnly:  true,
										},
										{
											Name:      "acl-secret",
											MountPath: "/etc/redis/user.acl",
											SubPath:   "user.acl",
										},
										{
											Name:      "external-config",
											MountPath: "/etc/redis/external.conf.d",
										},
									},
								},
							},
							Volumes: []corev1.Volume{
								{
									Name: "config",
									VolumeSource: corev1.VolumeSource{
										EmptyDir: &corev1.EmptyDirVolumeSource{},
									},
								},
								{
									Name: "external-config",
									VolumeSource: corev1.VolumeSource{
										ConfigMap: &corev1.ConfigMapVolumeSource{},
									},
								},
								{
									Name: "tls-certs",
									VolumeSource: corev1.VolumeSource{
										Secret: &corev1.SecretVolumeSource{
											SecretName: "sts-secret",
										},
									},
								},
								{
									Name: "acl-secret",
									VolumeSource: corev1.VolumeSource{
										Secret: &corev1.SecretVolumeSource{
											SecretName: "sts-acl",
										},
									},
								},
							},
						},
					},
				},
			},
			initContainerParams: initContainerParameters{},
			containerParams: containerParameters{
				Image: "redis:latest",
				EnvVars: &[]corev1.EnvVar{
					{
						Name:  "REDIS_MAJOR_VERSION",
						Value: "1.0",
					},
				},
				TLSConfig: &common.TLSConfig{
					Secret: corev1.SecretVolumeSource{
						SecretName: "sts-secret",
					},
				},
				ACLConfig: &common.ACLConfig{
					Secret: &corev1.SecretVolumeSource{
						SecretName: "sts-acl",
					},
				},
			},
			sideCareContainer: []common.Sidecar{},
		},
		{
			name: "Test2_With_initcontainer_sidecare_enabledMetrics_enable_volume_clustermode",
			statefulSetMeta: metav1.ObjectMeta{
				Name:      "test-sts",
				Namespace: "test-sts",
				Annotations: map[string]string{
					"redis.opstreelabs.in":       "true",
					"redis.opstreelabs.instance": "test-sts",
				},
			},
			stsOwnerDef: metav1.OwnerReference{
				Kind:       "StatefulSet",
				APIVersion: "apps/v1",
				Name:       "test-sts",
			},
			stsParams: statefulSetParameters{
				Replicas:       ptr.To(int32(3)),
				EnableMetrics:  true,
				ClusterMode:    true,
				NodeConfVolume: true,
				ImagePullSecrets: &[]corev1.LocalObjectReference{
					{
						Name: "redis-secret",
					},
				},
			},
			expectedStsDef: &appsv1.StatefulSet{
				TypeMeta: metav1.TypeMeta{
					Kind:       "StatefulSet",
					APIVersion: "apps/v1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sts",
					Namespace: "test-sts",
					OwnerReferences: []metav1.OwnerReference{
						{
							Kind:       "StatefulSet",
							APIVersion: "apps/v1",
							Name:       "test-sts",
						},
					},
					Annotations: map[string]string{
						"redis.opstreelabs.in":       "true",
						"redis.opstreelabs.instance": "test-sts",
					},
				},
				Spec: appsv1.StatefulSetSpec{
					ServiceName: "test-sts-headless",
					Selector: &metav1.LabelSelector{
						MatchLabels: map[string]string{},
					},
					Replicas: ptr.To(int32(3)),
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{
								"redis.opstreelabs.in":       "true",
								"redis.opstreelabs.instance": "test-sts",
							},
						},
						Spec: corev1.PodSpec{
							InitContainers: []corev1.Container{
								{
									Env:   []corev1.EnvVar{},
									Name:  "inittest-sts",
									Image: "redis-init:latest",
								},
							},
							Containers: []corev1.Container{
								{
									Name:  "test-sts",
									Image: "redis:latest",
									Env: []corev1.EnvVar{
										{
											Name:  "PERSISTENCE_ENABLED",
											Value: "true",
										},
										{
											Name:  "REDIS_ADDR",
											Value: "redis://localhost:6379",
										},
										{
											Name:  "SERVER_MODE",
											Value: "",
										},
										{
											Name:  "SETUP_MODE",
											Value: "",
										},
									},
									ReadinessProbe: probe,
									LivenessProbe:  probe,
									VolumeMounts: []corev1.VolumeMount{
										{
											Name:      "node-conf",
											MountPath: "/node-conf",
											ReadOnly:  false,
										},
										{
											Name:      "test-sts",
											MountPath: "/data",
											ReadOnly:  false,
										},
									},
								},
								{
									Name: "redis-exporter",
									Ports: []corev1.ContainerPort{
										{
											Name:          "redis-exporter",
											ContainerPort: 9121,
											Protocol:      corev1.ProtocolTCP,
										},
									},
								},
								{
									Name:            "redis-sidecare",
									Image:           "redis-sidecar:latest",
									ImagePullPolicy: corev1.PullAlways,
								},
							},
							Volumes: []corev1.Volume{
								{
									Name: "config",
									VolumeSource: corev1.VolumeSource{
										EmptyDir: &corev1.EmptyDirVolumeSource{},
									},
								},
								{
									Name: "additional-vol",
								},
							},
							ImagePullSecrets: []corev1.LocalObjectReference{
								{
									Name: "redis-secret",
								},
							},
						},
					},
					VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
						{
							ObjectMeta: metav1.ObjectMeta{
								Name: "node-conf",
								Annotations: map[string]string{
									"redis.opstreelabs.in":       "true",
									"redis.opstreelabs.instance": "test-sts",
								},
							},
							Spec: corev1.PersistentVolumeClaimSpec{
								AccessModes: []corev1.PersistentVolumeAccessMode{
									corev1.ReadWriteOnce,
								},
								VolumeMode: ptr.To(corev1.PersistentVolumeFilesystem),
							},
						},
						{
							ObjectMeta: metav1.ObjectMeta{
								Name: "test-sts",
								Annotations: map[string]string{
									"redis.opstreelabs.in":       "true",
									"redis.opstreelabs.instance": "test-sts",
								},
							},
							Spec: corev1.PersistentVolumeClaimSpec{
								AccessModes: []corev1.PersistentVolumeAccessMode{
									corev1.ReadWriteOnce,
								},
								VolumeMode: ptr.To(corev1.PersistentVolumeFilesystem),
							},
						},
					},
				},
			},
			initContainerParams: initContainerParameters{
				Enabled: ptr.To(true),
				Image:   "redis-init:latest",
			},
			containerParams: containerParameters{
				Image:              "redis:latest",
				PersistenceEnabled: ptr.To(true),
				AdditionalVolume: []corev1.Volume{
					{
						Name: "additional-vol",
					},
				},
			},
			sideCareContainer: []common.Sidecar{
				{
					Name:            "redis-sidecare",
					Image:           "redis-sidecar:latest",
					ImagePullPolicy: corev1.PullAlways,
				},
			},
		},
	}

	for i := range tests {
		test := tests[i]
		t.Run(test.name, func(t *testing.T) {
			stsDef := generateStatefulSetsDef(test.statefulSetMeta, test.stsParams, test.stsOwnerDef, test.initContainerParams, test.containerParams, test.sideCareContainer)
			assert.Equal(t, stsDef, test.expectedStsDef, "StatefulSet Configuration")
		})
	}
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

func TestComputeSecretChecksum(t *testing.T) {
	assert.Empty(t, computeSecretChecksum(nil))

	base := &corev1.Secret{Data: map[string][]byte{"password": []byte("s3cr3t")}}
	reordered := &corev1.Secret{Data: map[string][]byte{"password": []byte("s3cr3t")}}
	assert.Equal(t, computeSecretChecksum(base), computeSecretChecksum(reordered))
	assert.NotEmpty(t, computeSecretChecksum(base))

	changed := &corev1.Secret{Data: map[string][]byte{"password": []byte("rotated")}}
	assert.NotEqual(t, computeSecretChecksum(base), computeSecretChecksum(changed))
}

func TestConfigMapChecksum(t *testing.T) {
	t.Run("missing ConfigMap returns empty checksum and no error", func(t *testing.T) {
		client := k8sClientFake.NewSimpleClientset()
		sum, err := configMapChecksum(context.TODO(), client, "test-ns", "does-not-exist")
		require.NoError(t, err)
		assert.Empty(t, sum)
	})

	t.Run("present ConfigMap returns content checksum", func(t *testing.T) {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "redis-external-config", Namespace: "test-ns"},
			Data:       map[string]string{"redis.conf": "maxmemory 100mb"},
		}
		client := k8sClientFake.NewSimpleClientset(cm)
		sum, err := configMapChecksum(context.TODO(), client, "test-ns", "redis-external-config")
		require.NoError(t, err)
		assert.Equal(t, computeConfigMapChecksum(cm), sum)
	})
}

func TestSecretChecksum(t *testing.T) {
	t.Run("missing Secret returns empty checksum and no error", func(t *testing.T) {
		client := k8sClientFake.NewSimpleClientset()
		sum, err := secretChecksum(context.TODO(), client, "test-ns", "does-not-exist")
		require.NoError(t, err)
		assert.Empty(t, sum)
	})

	t.Run("present Secret returns content checksum", func(t *testing.T) {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "redis-password", Namespace: "test-ns"},
			Data:       map[string][]byte{"password": []byte("s3cr3t")},
		}
		client := k8sClientFake.NewSimpleClientset(secret)
		sum, err := secretChecksum(context.TODO(), client, "test-ns", "redis-password")
		require.NoError(t, err)
		assert.Equal(t, computeSecretChecksum(secret), sum)
	})
}

// TestComputeReferencedChecksumsPreservesOnTransientError verifies that a transient
// (non-NotFound) lookup failure keeps the previously stored checksum rather than
// dropping the annotation, which would otherwise roll the pods needlessly.
func TestComputeReferencedChecksumsPreservesOnTransientError(t *testing.T) {
	ns := "test-ns"
	client := k8sClientFake.NewSimpleClientset()
	// Force every ConfigMap GET to fail with a transient (non-NotFound) error.
	client.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, kerrors.NewServiceUnavailable("apiserver is having a moment")
	})

	stored := &appsv1.StatefulSet{
		Spec: appsv1.StatefulSetSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{externalConfigChecksumAnnotation: "previously-stored-checksum"},
				},
			},
		},
	}
	params := statefulSetParameters{ExternalConfig: ptr.To("redis-external-config")}

	got, err := computeReferencedChecksums(context.TODO(), client, ns, params, containerParameters{}, stored)
	require.Error(t, err, "a transient lookup error must be surfaced so the caller can requeue")
	assert.Equal(t, "previously-stored-checksum", got[externalConfigChecksumAnnotation],
		"transient error must preserve the previously stored checksum")

	// With no stored StatefulSet, a transient error simply omits the annotation
	// (it will be stamped on the next successful reconcile) but is still surfaced.
	gotNoStored, err := computeReferencedChecksums(context.TODO(), client, ns, params, containerParameters{}, nil)
	require.Error(t, err)
	_, ok := gotNoStored[externalConfigChecksumAnnotation]
	assert.False(t, ok, "transient error with no stored STS should omit the annotation")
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

// TestCreateOrUpdateStateFulSecretChecksums verifies that referenced TLS/ACL/password
// Secrets are stamped as their own pod-template checksum annotations.
func TestCreateOrUpdateStateFulSecretChecksums(t *testing.T) {
	const (
		tlsSecretChecksumAnnotation      = "redis.opstreelabs.in/tls-secret-checksum"
		passwordSecretChecksumAnnotation = "redis.opstreelabs.in/password-secret-checksum"
	)
	ns := "test-ns"
	tlsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "redis-tls", Namespace: ns},
		Data:       map[string][]byte{"tls.crt": []byte("cert"), "tls.key": []byte("key")},
	}
	passwordSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "redis-password", Namespace: ns},
		Data:       map[string][]byte{"password": []byte("s3cr3t")},
	}
	client := k8sClientFake.NewSimpleClientset(tlsSecret, passwordSecret)

	meta := metav1.ObjectMeta{Name: "test-sts", Namespace: ns}
	params := statefulSetParameters{Replicas: ptr.To(int32(1))}
	containerParams := containerParameters{
		Image:           "redis:latest",
		TLSConfig:       &common.TLSConfig{Secret: corev1.SecretVolumeSource{SecretName: "redis-tls"}},
		EnabledPassword: ptr.To(true),
		SecretName:      ptr.To("redis-password"),
		SecretKey:       ptr.To("password"),
	}

	require.NoError(t, CreateOrUpdateStateFul(context.TODO(), client, ns, meta, params, metav1.OwnerReference{Name: "test-sts", UID: "test-uid"}, initContainerParameters{}, containerParams, nil))

	sts, err := client.AppsV1().StatefulSets(ns).Get(context.TODO(), "test-sts", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, computeSecretChecksum(tlsSecret), sts.Spec.Template.Annotations[tlsSecretChecksumAnnotation])
	assert.Equal(t, computeSecretChecksum(passwordSecret), sts.Spec.Template.Annotations[passwordSecretChecksumAnnotation])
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
