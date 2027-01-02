package common

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGetRedisLabelsPreservesStableKeys(t *testing.T) {
	input := map[string]string{
		"custom-label":     "custom-value",
		"app":              "other",
		"role":             "other",
		"redis_setup_type": "other",
	}

	got := GetRedisLabels("test-redis", SetupTypeCluster, "master", input)
	want := map[string]string{
		"app":              "test-redis",
		"redis_setup_type": "cluster",
		"role":             "master",
		"custom-label":     "custom-value",
	}
	assert.Equal(t, want, got)
	assert.Equal(t, map[string]string{
		"app":              "test-redis",
		"redis_setup_type": "cluster",
		"role":             "master",
	}, GetRedisStableLabels("test-redis", SetupTypeCluster, "master"))
}

func TestPodTemplateLabels(t *testing.T) {
	input := map[string]string{
		"app":                        "test-redis",
		"team":                       "payments",
		"helm.sh/chart":              "redis-replication-0.17.1",
		"app.kubernetes.io/version":  "0.17.1",
		"app.kubernetes.io/instance": "my-redis",
	}

	got := PodTemplateLabels(input)

	assert.Equal(t, map[string]string{
		"app":                        "test-redis",
		"team":                       "payments",
		"app.kubernetes.io/instance": "my-redis",
	}, got)
	assert.Contains(t, input, "helm.sh/chart", "the input must not be modified")
	assert.Empty(t, PodTemplateLabels(nil))
}
