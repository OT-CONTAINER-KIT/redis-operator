package k8sutils

import (
	"fmt"
	"testing"

	"github.com/OT-CONTAINER-KIT/redis-operator/internal/consts"
	"github.com/OT-CONTAINER-KIT/redis-operator/internal/features"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

func TestGenerateInitContainerDefPropagatesExpandEnvVars(t *testing.T) {
	originalEnabled := features.Enabled(features.GenerateConfigInInitContainer)
	require.NoError(t, features.MutableFeatureGate.Set("GenerateConfigInInitContainer=true"))
	t.Cleanup(func() {
		require.NoError(t, features.MutableFeatureGate.Set(fmt.Sprintf("GenerateConfigInInitContainer=%t", originalEnabled)))
	})

	for _, tc := range []struct {
		name     string
		role     string
		envVars  []corev1.EnvVar
		wantArgs []string
	}{
		{
			name: "redis standalone",
			role: "standalone",
			envVars: []corev1.EnvVar{
				{Name: consts.ENV_KEY_EXPAND_EXTERNAL_CONFIG, Value: "true"},
				{Name: "MAXMEMORY_POLICY", Value: "allkeys-lru"},
			},
			wantArgs: []string{"bootstrap"},
		},
		{
			name: "sentinel",
			role: "sentinel",
			envVars: []corev1.EnvVar{
				{Name: consts.ENV_KEY_EXPAND_EXTERNAL_CONFIG, Value: "true"},
				{Name: "SENTINEL_LOGLEVEL", Value: "verbose"},
			},
			wantArgs: []string{"bootstrap", "--sentinel"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := containerParameters{
				Role:    tc.role,
				EnvVars: &tc.envVars,
			}
			containers := generateInitContainerDef(tc.role, "redis", initContainerParameters{}, ptr.To("ext-cfg"), nil, params, ptr.To("v7"))
			require.Len(t, containers, 1)
			initConfig := containers[0]
			assert.Equal(t, tc.wantArgs, initConfig.Args)
			for _, want := range tc.envVars {
				assert.Contains(t, initConfig.Env, want)
			}
		})
	}
}
