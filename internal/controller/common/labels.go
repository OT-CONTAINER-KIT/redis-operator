package common

import "github.com/OT-CONTAINER-KIT/redis-operator/internal/util/maps"

type SetupType string

const (
	SetupTypeStandalone  SetupType = "standalone"
	SetupTypeReplication SetupType = "replication"
	SetupTypeCluster     SetupType = "cluster"
	SetupTypeSentinel    SetupType = "sentinel"
)

func GetRedisLabels(name string, st SetupType, role string, labels map[string]string) map[string]string {
	return maps.Merge(labels, GetRedisStableLabels(name, st, role))
}

// GetRedisStableLabels returns the operator-owned labels used to select Redis pods.
func GetRedisStableLabels(name string, st SetupType, role string) map[string]string {
	return map[string]string{
		"app":              name,
		"redis_setup_type": string(st),
		"role":             role,
	}
}
