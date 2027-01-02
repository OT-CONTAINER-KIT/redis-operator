package v1beta2

import "fmt"

func (cr *RedisReplication) EnableSentinel() bool {
	return cr != nil && cr.Spec.Sentinel != nil && cr.Spec.Sentinel.Size > 0
}

func (cr *RedisReplication) SentinelStatefulSet() string {
	return cr.Name + "-s"
}

func (cr *RedisReplication) RedisStatefulSet() string {
	return cr.Name
}

func (cr *RedisReplication) SentinelHLService() string {
	return cr.Name + "-s-hl"
}

// DefaultSentinelMasterName is the master group name the embedded Sentinel
// monitors unless spec.sentinel.masterGroupName sets another one.
const DefaultSentinelMasterName = "mymaster"

// SentinelMasterName returns the master group name monitored by the embedded
// Sentinel.
func (cr *RedisReplication) SentinelMasterName() string {
	if cr.Spec.Sentinel != nil && cr.Spec.Sentinel.MasterGroupName != "" {
		return cr.Spec.Sentinel.MasterGroupName
	}
	return DefaultSentinelMasterName
}

func (cr *RedisReplication) MasterService() string {
	return cr.Name + "-master"
}

// GetConnectionInfo returns connection info for clients based on the mode.
// The dnsDomain parameter should be the cluster DNS domain (e.g., "cluster.local").
func (cr *RedisReplication) GetConnectionInfo(dnsDomain string) *ConnectionInfo {
	if cr.EnableSentinel() {
		return &ConnectionInfo{
			Host:       fmt.Sprintf("%s.%s.svc.%s", cr.SentinelHLService(), cr.Namespace, dnsDomain),
			Port:       26379,
			MasterName: cr.SentinelMasterName(),
		}
	}
	return &ConnectionInfo{
		Host: fmt.Sprintf("%s.%s.svc.%s", cr.MasterService(), cr.Namespace, dnsDomain),
		Port: 6379,
	}
}
