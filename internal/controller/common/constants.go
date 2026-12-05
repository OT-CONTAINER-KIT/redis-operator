package common

const (
	AnnotationKeyRecreateStatefulset         = "redis.opstreelabs.in/recreate-statefulset"
	AnnotationKeyRecreateStatefulsetStrategy = "redis.opstreelabs.in/recreate-statefulset-strategy"
	AnnotationKeyPasswordSecretChecksum      = "redis.opstreelabs.in/password-secret-checksum"
	// AnnotationKeyExternalConfigChecksum is set on the pod template and holds a
	// checksum of the mounted external/additional config ConfigMap. Because
	// Kubernetes does not restart pods when a mounted ConfigMap changes, encoding
	// the content into the pod template makes the StatefulSet spec change whenever
	// the config changes, which triggers a rolling update.
	AnnotationKeyExternalConfigChecksum = "redis.opstreelabs.in/external-config-checksum"
	AnnotationKeySecretVersions         = "redis.opstreelabs.in/secret-versions"
)

const (
	EnvOperatorSTSPVCTemplateName = "OPERATOR_STS_PVC_TEMPLATE_NAME"
)

const (
	RedisRoleLabelKey    = "redis-role"
	RedisRoleLabelMaster = "master"
	RedisRoleLabelSlave  = "slave"
)

const (
	VolumeNameConfig = "config"
)

const (
	RedisPort             = 6379
	SentinelPort          = 26379
	RedisExporterPort     = 9121
	RedisExporterPortName = "redis-exporter"
)
