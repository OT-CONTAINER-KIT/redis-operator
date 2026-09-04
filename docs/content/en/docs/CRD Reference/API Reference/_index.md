---
title: "API Reference Documentation"
linkTitle: "API Docs"
weight: 10
date: 2025-01-27
description: >
  Complete API reference documentation for Redis Operator CRDs
---

# API Reference

## Packages
- [redis.redis.opstreelabs.in/v1alpha1](#redisredisopstreelabsinv1alpha1)
- [redis.redis.opstreelabs.in/v1beta2](#redisredisopstreelabsinv1beta2)


## redis.redis.opstreelabs.in/v1alpha1

Package v1alpha1 contains API Schema definitions for the redis v1alpha1 API group.

### Resource Types
- [RedisBackup](#redisbackup)
- [RedisRestore](#redisrestore)





#### CleanupPolicy

_Underlying type:_ _string_

CleanupPolicy controls whether stored backup objects outlive the resource.

_Validation:_
- Enum: [Retain Delete]

_Appears in:_
- [RedisBackupSpec](#redisbackupspec)



#### RedisBackup



RedisBackup defines a backup operation for a Redis cluster.
When created, the operator will snapshot the target Redis cluster
and upload the backup file to the configured storage backend.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `redis.redis.opstreelabs.in/v1alpha1` | | |
| `kind` _string_ | `RedisBackup` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[RedisBackupSpec](#redisbackupspec)_ |  |  |  |


#### RedisBackupSpec



RedisBackupSpec defines what the user wants — the desired state



_Appears in:_
- [RedisBackup](#redisbackup)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `redisClusterName` _string_ | RedisClusterName is the name of the Redis resource in the same namespace<br />that this backup targets. Must match an existing Redis, RedisReplication<br />or RedisCluster resource. |  | MinLength: 1 <br />Required: \{\} <br /> |
| `targetKind` _string_ | TargetKind is the kind of the referenced Redis resource. Each kind lays<br />its StatefulSets and containers out differently, so the controller has to<br />know which one it is looking at. Leave it empty to discover the kind by<br />looking the resource up. |  | Enum: [Redis RedisReplication RedisCluster] <br /> |
| `storageType` _[StorageType](#storagetype)_ | StorageType is the backend storage provider. Currently supported: s3 |  | Enum: [s3] <br />Required: \{\} <br /> |
| `s3` _[S3StorageConfig](#s3storageconfig)_ | S3 holds configuration specific to AWS S3 storage.<br />Required when storageType is "s3". |  |  |
| `schedule` _string_ | Schedule is reserved for recurring backups and is NOT implemented yet.<br />Setting it is rejected rather than ignored, so a backup can never appear<br />to be scheduled when nothing will run it. Use a CronJob that creates<br />RedisBackup resources until this is supported. |  |  |
| `retentionDays` _integer_ | RetentionDays is how many days after completion the controller deletes<br />this backup's objects from storage. Zero (the default) keeps them<br />indefinitely. Expiry is recorded on the resource's status and conditions<br />when it happens. |  | Minimum: 0 <br /> |
| `cleanupPolicy` _[CleanupPolicy](#cleanuppolicy)_ | CleanupPolicy decides what happens to the stored objects when this<br />resource is deleted. "Retain" keeps them, which is the safe default;<br />"Delete" removes this backup's own prefix from storage. | Retain | Enum: [Retain Delete] <br /> |


#### RedisRestore



RedisRestore defines a restore operation for a Redis cluster from a backup.
When created, the operator downloads the backup from storage, scales down the
target Redis, restores dump.rdb and node.conf, and scales it back up.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `redis.redis.opstreelabs.in/v1alpha1` | | |
| `kind` _string_ | `RedisRestore` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[RedisRestoreSpec](#redisrestorespec)_ |  |  |  |


#### RedisRestoreSpec



RedisRestoreSpec defines the desired state of a Redis restore operation



_Appears in:_
- [RedisRestore](#redisrestore)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `redisClusterName` _string_ | RedisClusterName is the name of the target Redis resource to restore to |  | MinLength: 1 <br />Required: \{\} <br /> |
| `targetKind` _string_ | TargetKind is the kind of the referenced Redis resource. Leave it empty<br />to discover the kind by looking the resource up. |  | Enum: [Redis RedisReplication RedisCluster] <br /> |
| `storageType` _[StorageType](#storagetype)_ | StorageType is the backend storage provider where the backup is stored |  | Enum: [s3] <br />Required: \{\} <br /> |
| `s3` _[S3StorageConfig](#s3storageconfig)_ | S3 holds configuration specific to AWS S3 storage |  |  |
| `backupLocation` _string_ | BackupLocation is the full path to the backup directory in storage<br />Example: s3://my-bucket/backups/redis-cluster/2026-06-01T02-00-00Z |  | Required: \{\} <br /> |






#### S3StorageConfig



S3StorageConfig holds all configuration needed to upload a backup to AWS S3



_Appears in:_
- [RedisBackupSpec](#redisbackupspec)
- [RedisRestoreSpec](#redisrestorespec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `bucket` _string_ | Bucket is the name of the S3 bucket where backups will be stored |  | MinLength: 3 <br />Required: \{\} <br /> |
| `region` _string_ | Region is the AWS region where the S3 bucket lives (e.g. ap-south-1) |  | Required: \{\} <br /> |
| `endpoint` _string_ | Endpoint is an optional custom S3-compatible endpoint URL (e.g. for MinIO) |  |  |
| `secretName` _string_ | SecretName is the name of the Kubernetes Secret in the same namespace<br />that contains AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY keys |  | Required: \{\} <br /> |


#### StorageType

_Underlying type:_ _string_

StorageType defines the backend storage provider for backups

_Validation:_
- Enum: [s3]

_Appears in:_
- [RedisBackupSpec](#redisbackupspec)
- [RedisRestoreSpec](#redisrestorespec)




## redis.redis.opstreelabs.in/v1beta2

Package v1beta2 contains common types used by Redis Operator APIs.
These types are shared across different Redis resource types.


### Resource Types
- [Redis](#redis)
- [RedisCluster](#rediscluster)
- [RedisReplication](#redisreplication)
- [RedisSentinel](#redissentinel)



#### ACLConfig







_Appears in:_
- [RedisClusterSpec](#redisclusterspec)
- [RedisReplicationSpec](#redisreplicationspec)
- [RedisSpec](#redisspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `secret` _[SecretVolumeSource](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#secretvolumesource-v1-core)_ | Secret-based ACL configuration.<br />Adapts a Secret into a volume containing ACL rules.<br />The contents of the target Secret's Data field will be presented in a volume<br />as files using the keys in the Data field as the file names.<br />Secret volumes support ownership management and SELinux relabeling. |  |  |
| `persistentVolumeClaim` _string_ | PersistentVolumeClaim-based ACL configuration<br />Specify the PVC name to mount ACL file from persistent storage<br />The operator mounts the PVC at /data/redis so Redis can read and update /data/redis/user.acl<br />This feature requires the GenerateConfigInInitContainer feature gate to be enabled. |  |  |


#### AdditionalVolume



Additional Volume is provided by user that is mounted on the pods



_Appears in:_
- [ClusterStorage](#clusterstorage)
- [RedisSentinelSpec](#redissentinelspec)
- [Storage](#storage)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `volume` _[Volume](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#volume-v1-core) array_ |  |  |  |
| `mountPath` _[VolumeMount](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#volumemount-v1-core) array_ |  |  |  |


#### ClusterStorage



Node-conf needs to be added only in redis cluster



_Appears in:_
- [RedisClusterSpec](#redisclusterspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `nodeConfVolume` _boolean_ |  | false |  |
| `nodeConfVolumeClaimTemplate` _[PersistentVolumeClaim](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#persistentvolumeclaim-v1-core)_ |  |  |  |
| `keepAfterDelete` _boolean_ |  |  |  |
| `volumeClaimTemplate` _[PersistentVolumeClaim](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#persistentvolumeclaim-v1-core)_ |  |  |  |
| `volumeMount` _[AdditionalVolume](#additionalvolume)_ |  |  |  |




#### ExistingPasswordSecret



ExistingPasswordSecret is the struct to access the existing secret



_Appears in:_
- [KubernetesConfig](#kubernetesconfig)
- [Sentinel](#sentinel)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ |  |  |  |
| `key` _string_ |  |  |  |


#### InitContainer



InitContainer for each Redis pods



_Appears in:_
- [RedisClusterSpec](#redisclusterspec)
- [RedisReplicationSpec](#redisreplicationspec)
- [RedisSentinelSpec](#redissentinelspec)
- [RedisSpec](#redisspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `enabled` _boolean_ |  |  |  |
| `image` _string_ |  |  |  |
| `imagePullPolicy` _[PullPolicy](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#pullpolicy-v1-core)_ |  |  |  |
| `resources` _[ResourceRequirements](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#resourcerequirements-v1-core)_ |  |  |  |
| `env` _[EnvVar](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#envvar-v1-core)_ |  |  |  |
| `command` _string array_ |  |  |  |
| `args` _string array_ |  |  |  |
| `securityContext` _[SecurityContext](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#securitycontext-v1-core)_ |  |  |  |


#### KubernetesConfig



KubernetesConfig will be the JSON struct for Basic Redis Config



_Appears in:_
- [RedisClusterSpec](#redisclusterspec)
- [RedisReplicationSpec](#redisreplicationspec)
- [RedisSentinelSpec](#redissentinelspec)
- [RedisSpec](#redisspec)
- [Sentinel](#sentinel)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `image` _string_ |  |  |  |
| `imagePullPolicy` _[PullPolicy](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#pullpolicy-v1-core)_ |  |  |  |
| `resources` _[ResourceRequirements](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#resourcerequirements-v1-core)_ |  |  |  |
| `redisSecret` _[ExistingPasswordSecret](#existingpasswordsecret)_ |  |  |  |
| `imagePullSecrets` _[LocalObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#localobjectreference-v1-core)_ |  |  |  |
| `updateStrategy` _[StatefulSetUpdateStrategy](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#statefulsetupdatestrategy-v1-apps)_ |  |  |  |
| `persistentVolumeClaimRetentionPolicy` _[StatefulSetPersistentVolumeClaimRetentionPolicy](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#statefulsetpersistentvolumeclaimretentionpolicy-v1-apps)_ |  |  |  |
| `service` _[ServiceConfig](#serviceconfig)_ |  |  |  |
| `ignoreAnnotations` _string array_ |  |  |  |
| `minReadySeconds` _integer_ |  |  |  |


#### Redis



Redis is the Schema for the redis API





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `redis.redis.opstreelabs.in/v1beta2` | | |
| `kind` _string_ | `Redis` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[RedisSpec](#redisspec)_ |  |  |  |


#### RedisCluster



RedisCluster is the Schema for the redisclusters API





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `redis.redis.opstreelabs.in/v1beta2` | | |
| `kind` _string_ | `RedisCluster` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[RedisClusterSpec](#redisclusterspec)_ |  |  |  |


#### RedisClusterSpec



RedisClusterSpec defines the desired state of RedisCluster



_Appears in:_
- [RedisCluster](#rediscluster)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `clusterSize` _integer_ | ClusterSize defines the default number of replicas for both leader and follower when not explicitly set |  |  |
| `kubernetesConfig` _[KubernetesConfig](#kubernetesconfig)_ |  |  |  |
| `hostNetwork` _boolean_ |  |  |  |
| `port` _integer_ |  | 6379 |  |
| `clusterVersion` _string_ | ClusterVersion is the major version of the Redis image in use, written as<br />`v6`, `v7`, `v8` and so on. It must match the major version of the image<br />configured for the cluster: Redis 7+ features such as hostname based<br />cluster announcements and CLUSTER ADDSLOTSRANGE are enabled for `v7` and<br />every later major version, and disabled for `v6` and older. | v7 |  |
| `redisConfig` _[RedisConfig](#redisconfig)_ |  |  |  |
| `redisLeader` _[RedisLeader](#redisleader)_ |  |  |  |
| `redisFollower` _[RedisFollower](#redisfollower)_ |  |  |  |
| `redisExporter` _[RedisExporter](#redisexporter)_ |  |  |  |
| `storage` _[ClusterStorage](#clusterstorage)_ |  |  |  |
| `podSecurityContext` _[PodSecurityContext](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#podsecuritycontext-v1-core)_ |  |  |  |
| `priorityClassName` _string_ |  |  |  |
| `resources` _[ResourceRequirements](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#resourcerequirements-v1-core)_ |  |  |  |
| `TLS` _[TLSConfig](#tlsconfig)_ |  |  |  |
| `acl` _[ACLConfig](#aclconfig)_ |  |  |  |
| `initContainer` _[InitContainer](#initcontainer)_ |  |  |  |
| `sidecars` _[Sidecar](#sidecar)_ |  |  |  |
| `serviceAccountName` _string_ |  |  |  |
| `persistenceEnabled` _boolean_ |  |  |  |
| `env` _[EnvVar](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#envvar-v1-core)_ |  |  |  |
| `hostPort` _integer_ |  |  |  |
| `podManagementPolicy` _string_ | PodManagementPolicy controls how pods are created during initial scale up,<br />when replacing pods on nodes, or when scaling down. This field is immutable<br />on an existing StatefulSet; changing it for a running cluster requires<br />recreating the StatefulSet (e.g. via the<br />redis.opstreelabs.in/recreate-statefulset annotation), otherwise the change<br />is ignored. |  | Enum: [OrderedReady Parallel] <br /> |




#### RedisConfig



RedisConfig defines the external configuration of Redis



_Appears in:_
- [RedisClusterSpec](#redisclusterspec)
- [RedisFollower](#redisfollower)
- [RedisFollower](#redisfollower)
- [RedisLeader](#redisleader)
- [RedisLeader](#redisleader)
- [RedisReplicationSpec](#redisreplicationspec)
- [RedisSpec](#redisspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `maxMemoryPercentOfLimit` _integer_ | MaxMemoryPercentOfLimit is the percentage of the Redis container memory limit to be used as maxmemory.<br />When set with a memory limit, the operator also exports the computed value via the REDIS_MAX_MEMORY environment variable.<br />This feature requires the GenerateConfigInInitContainer feature gate to be enabled on the operator;<br />without it the REDIS_MAX_MEMORY value is exported but never applied to the Redis configuration. |  | Maximum: 100 <br />Minimum: 1 <br /> |
| `dynamicConfig` _string array_ |  |  |  |
| `additionalRedisConfig` _string_ |  |  |  |


#### RedisExporter



RedisExporter interface will have the information for redis exporter related stuff



_Appears in:_
- [RedisClusterSpec](#redisclusterspec)
- [RedisReplicationSpec](#redisreplicationspec)
- [RedisSentinelSpec](#redissentinelspec)
- [RedisSpec](#redisspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `enabled` _boolean_ |  |  |  |
| `port` _integer_ |  | 9121 |  |
| `image` _string_ |  |  |  |
| `resources` _[ResourceRequirements](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#resourcerequirements-v1-core)_ |  |  |  |
| `imagePullPolicy` _[PullPolicy](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#pullpolicy-v1-core)_ |  |  |  |
| `env` _[EnvVar](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#envvar-v1-core)_ |  |  |  |
| `securityContext` _[SecurityContext](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#securitycontext-v1-core)_ |  |  |  |


#### RedisFollower



RedisFollower interface will have the redis follower configuration



_Appears in:_
- [RedisClusterSpec](#redisclusterspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `replicas` _integer_ | Replicas overrides clusterSize for follower nodes count. If not set, uses clusterSize value |  |  |
| `redisConfig` _[RedisConfig](#redisconfig)_ |  |  |  |
| `affinity` _[Affinity](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#affinity-v1-core)_ |  |  |  |
| `pdb` _[RedisPodDisruptionBudget](#redispoddisruptionbudget)_ |  |  |  |
| `readinessProbe` _[Probe](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#probe-v1-core)_ |  |  |  |
| `livenessProbe` _[Probe](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#probe-v1-core)_ |  |  |  |
| `tolerations` _[Toleration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#toleration-v1-core)_ |  |  |  |
| `nodeSelector` _object (keys:string, values:string)_ |  |  |  |
| `topologySpreadConstraints` _[TopologySpreadConstraint](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#topologyspreadconstraint-v1-core) array_ |  |  |  |
| `securityContext` _[SecurityContext](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#securitycontext-v1-core)_ |  |  |  |
| `terminationGracePeriodSeconds` _integer_ |  |  |  |
| `resources` _[ResourceRequirements](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#resourcerequirements-v1-core)_ |  |  |  |


#### RedisLeader



RedisLeader interface will have the redis leader configuration



_Appears in:_
- [RedisClusterSpec](#redisclusterspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `replicas` _integer_ | Replicas overrides clusterSize for leader nodes count. If not set, uses clusterSize value |  |  |
| `redisConfig` _[RedisConfig](#redisconfig)_ |  |  |  |
| `affinity` _[Affinity](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#affinity-v1-core)_ |  |  |  |
| `pdb` _[RedisPodDisruptionBudget](#redispoddisruptionbudget)_ |  |  |  |
| `readinessProbe` _[Probe](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#probe-v1-core)_ |  |  |  |
| `livenessProbe` _[Probe](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#probe-v1-core)_ |  |  |  |
| `tolerations` _[Toleration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#toleration-v1-core)_ |  |  |  |
| `nodeSelector` _object (keys:string, values:string)_ |  |  |  |
| `topologySpreadConstraints` _[TopologySpreadConstraint](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#topologyspreadconstraint-v1-core) array_ |  |  |  |
| `securityContext` _[SecurityContext](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#securitycontext-v1-core)_ |  |  |  |
| `terminationGracePeriodSeconds` _integer_ |  |  |  |
| `resources` _[ResourceRequirements](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#resourcerequirements-v1-core)_ |  |  |  |


#### RedisPodDisruptionBudget



RedisPodDisruptionBudget configure a PodDisruptionBudget on the resource (leader/follower)



_Appears in:_
- [RedisFollower](#redisfollower)
- [RedisFollower](#redisfollower)
- [RedisLeader](#redisleader)
- [RedisLeader](#redisleader)
- [RedisReplicationSpec](#redisreplicationspec)
- [RedisSentinelSpec](#redissentinelspec)
- [Sentinel](#sentinel)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `enabled` _boolean_ |  |  |  |
| `minAvailable` _integer_ |  |  |  |
| `maxUnavailable` _integer_ |  |  |  |


#### RedisReplication



Redis is the Schema for the redis API





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `redis.redis.opstreelabs.in/v1beta2` | | |
| `kind` _string_ | `RedisReplication` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[RedisReplicationSpec](#redisreplicationspec)_ |  |  |  |


#### RedisReplicationSpec







_Appears in:_
- [RedisReplication](#redisreplication)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `clusterSize` _integer_ |  |  |  |
| `kubernetesConfig` _[KubernetesConfig](#kubernetesconfig)_ |  |  |  |
| `redisExporter` _[RedisExporter](#redisexporter)_ |  |  |  |
| `redisConfig` _[RedisConfig](#redisconfig)_ |  |  |  |
| `storage` _[Storage](#storage)_ |  |  |  |
| `nodeSelector` _object (keys:string, values:string)_ |  |  |  |
| `podSecurityContext` _[PodSecurityContext](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#podsecuritycontext-v1-core)_ |  |  |  |
| `securityContext` _[SecurityContext](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#securitycontext-v1-core)_ |  |  |  |
| `priorityClassName` _string_ |  |  |  |
| `affinity` _[Affinity](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#affinity-v1-core)_ |  |  |  |
| `tolerations` _[Toleration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#toleration-v1-core)_ |  |  |  |
| `TLS` _[TLSConfig](#tlsconfig)_ |  |  |  |
| `pdb` _[RedisPodDisruptionBudget](#redispoddisruptionbudget)_ |  |  |  |
| `acl` _[ACLConfig](#aclconfig)_ |  |  |  |
| `readinessProbe` _[Probe](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#probe-v1-core)_ |  |  |  |
| `livenessProbe` _[Probe](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#probe-v1-core)_ |  |  |  |
| `initContainer` _[InitContainer](#initcontainer)_ |  |  |  |
| `sidecars` _[Sidecar](#sidecar)_ |  |  |  |
| `serviceAccountName` _string_ |  |  |  |
| `terminationGracePeriodSeconds` _integer_ |  |  |  |
| `env` _[EnvVar](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#envvar-v1-core)_ |  |  |  |
| `topologySpreadConstraints` _[TopologySpreadConstraint](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#topologyspreadconstraint-v1-core) array_ |  |  |  |
| `hostPort` _integer_ |  |  |  |
| `sentinel` _[Sentinel](#sentinel)_ |  |  |  |
| `podManagementPolicy` _string_ | PodManagementPolicy controls how pods are created during initial scale up,<br />when replacing pods on nodes, or when scaling down. This field is immutable<br />on an existing StatefulSet; changing it for a running cluster requires<br />recreating the StatefulSet (e.g. via the<br />redis.opstreelabs.in/recreate-statefulset annotation), otherwise the change<br />is ignored. |  | Enum: [OrderedReady Parallel] <br /> |


#### RedisSentinel



Redis is the Schema for the redis API





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `redis.redis.opstreelabs.in/v1beta2` | | |
| `kind` _string_ | `RedisSentinel` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[RedisSentinelSpec](#redissentinelspec)_ |  |  |  |


#### RedisSentinelConfig







_Appears in:_
- [RedisSentinelSpec](#redissentinelspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `additionalSentinelConfig` _string_ |  |  |  |
| `quorum` _string_ |  | 2 |  |
| `parallelSyncs` _string_ |  | 1 |  |
| `failoverTimeout` _string_ |  | 10000 |  |
| `downAfterMilliseconds` _string_ |  | 5000 |  |
| `resolveHostnames` _string_ |  | no |  |
| `announceHostnames` _string_ |  | no |  |
| `redisPort` _string_ |  | 6379 |  |
| `masterGroupName` _string_ |  | myMaster |  |
| `redisReplicationName` _string_ |  |  |  |
| `redisReplicationPassword` _[EnvVarSource](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#envvarsource-v1-core)_ |  |  |  |


#### RedisSentinelSpec







_Appears in:_
- [RedisSentinel](#redissentinel)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `clusterSize` _integer_ |  | 3 | Minimum: 1 <br /> |
| `kubernetesConfig` _[KubernetesConfig](#kubernetesconfig)_ |  |  |  |
| `redisExporter` _[RedisExporter](#redisexporter)_ |  |  |  |
| `redisSentinelConfig` _[RedisSentinelConfig](#redissentinelconfig)_ |  |  |  |
| `nodeSelector` _object (keys:string, values:string)_ |  |  |  |
| `podSecurityContext` _[PodSecurityContext](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#podsecuritycontext-v1-core)_ |  |  |  |
| `securityContext` _[SecurityContext](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#securitycontext-v1-core)_ |  |  |  |
| `priorityClassName` _string_ |  |  |  |
| `affinity` _[Affinity](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#affinity-v1-core)_ |  |  |  |
| `tolerations` _[Toleration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#toleration-v1-core)_ |  |  |  |
| `TLS` _[TLSConfig](#tlsconfig)_ |  |  |  |
| `pdb` _[RedisPodDisruptionBudget](#redispoddisruptionbudget)_ |  |  |  |
| `readinessProbe` _[Probe](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#probe-v1-core)_ |  |  |  |
| `livenessProbe` _[Probe](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#probe-v1-core)_ |  |  |  |
| `initContainer` _[InitContainer](#initcontainer)_ |  |  |  |
| `sidecars` _[Sidecar](#sidecar)_ |  |  |  |
| `serviceAccountName` _string_ |  |  |  |
| `terminationGracePeriodSeconds` _integer_ |  |  |  |
| `env` _[EnvVar](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#envvar-v1-core)_ |  |  |  |
| `volumeMount` _[AdditionalVolume](#additionalvolume)_ |  |  |  |
| `topologySpreadConstraints` _[TopologySpreadConstraint](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#topologyspreadconstraint-v1-core) array_ |  |  |  |
| `hostPort` _integer_ |  |  |  |
| `podManagementPolicy` _string_ | PodManagementPolicy controls how pods are created during initial scale up,<br />when replacing pods on nodes, or when scaling down. This field is immutable<br />on an existing StatefulSet; changing it for a running cluster requires<br />recreating the StatefulSet (e.g. via the<br />redis.opstreelabs.in/recreate-statefulset annotation), otherwise the change<br />is ignored. |  | Enum: [OrderedReady Parallel] <br /> |


#### RedisSpec



RedisSpec defines the desired state of Redis



_Appears in:_
- [Redis](#redis)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `kubernetesConfig` _[KubernetesConfig](#kubernetesconfig)_ |  |  |  |
| `redisExporter` _[RedisExporter](#redisexporter)_ |  |  |  |
| `redisConfig` _[RedisConfig](#redisconfig)_ |  |  |  |
| `storage` _[Storage](#storage)_ |  |  |  |
| `nodeSelector` _object (keys:string, values:string)_ |  |  |  |
| `podSecurityContext` _[PodSecurityContext](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#podsecuritycontext-v1-core)_ |  |  |  |
| `securityContext` _[SecurityContext](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#securitycontext-v1-core)_ |  |  |  |
| `priorityClassName` _string_ |  |  |  |
| `affinity` _[Affinity](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#affinity-v1-core)_ |  |  |  |
| `tolerations` _[Toleration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#toleration-v1-core)_ |  |  |  |
| `TLS` _[TLSConfig](#tlsconfig)_ |  |  |  |
| `acl` _[ACLConfig](#aclconfig)_ |  |  |  |
| `readinessProbe` _[Probe](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#probe-v1-core)_ |  |  |  |
| `livenessProbe` _[Probe](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#probe-v1-core)_ |  |  |  |
| `initContainer` _[InitContainer](#initcontainer)_ |  |  |  |
| `sidecars` _[Sidecar](#sidecar)_ |  |  |  |
| `serviceAccountName` _string_ |  |  |  |
| `terminationGracePeriodSeconds` _integer_ |  |  |  |
| `env` _[EnvVar](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#envvar-v1-core)_ |  |  |  |
| `hostPort` _integer_ |  |  |  |


#### Sentinel







_Appears in:_
- [RedisReplicationSpec](#redisreplicationspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `image` _string_ |  |  |  |
| `imagePullPolicy` _[PullPolicy](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#pullpolicy-v1-core)_ |  |  |  |
| `resources` _[ResourceRequirements](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#resourcerequirements-v1-core)_ |  |  |  |
| `redisSecret` _[ExistingPasswordSecret](#existingpasswordsecret)_ |  |  |  |
| `imagePullSecrets` _[LocalObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#localobjectreference-v1-core)_ |  |  |  |
| `updateStrategy` _[StatefulSetUpdateStrategy](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#statefulsetupdatestrategy-v1-apps)_ |  |  |  |
| `persistentVolumeClaimRetentionPolicy` _[StatefulSetPersistentVolumeClaimRetentionPolicy](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#statefulsetpersistentvolumeclaimretentionpolicy-v1-apps)_ |  |  |  |
| `service` _[ServiceConfig](#serviceconfig)_ |  |  |  |
| `ignoreAnnotations` _string array_ |  |  |  |
| `minReadySeconds` _integer_ |  |  |  |
| `additionalSentinelConfig` _string_ |  |  |  |
| `quorum` _string_ |  | 2 |  |
| `parallelSyncs` _string_ |  | 1 |  |
| `failoverTimeout` _string_ |  | 10000 |  |
| `downAfterMilliseconds` _string_ |  | 5000 |  |
| `resolveHostnames` _string_ |  | no |  |
| `announceHostnames` _string_ |  | no |  |
| `size` _integer_ |  |  |  |
| `affinity` _[Affinity](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#affinity-v1-core)_ |  |  |  |
| `tolerations` _[Toleration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#toleration-v1-core)_ |  |  |  |
| `nodeSelector` _object (keys:string, values:string)_ |  |  |  |
| `topologySpreadConstraints` _[TopologySpreadConstraint](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#topologyspreadconstraint-v1-core) array_ |  |  |  |
| `podSecurityContext` _[PodSecurityContext](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#podsecuritycontext-v1-core)_ |  |  |  |
| `securityContext` _[SecurityContext](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#securitycontext-v1-core)_ |  |  |  |
| `priorityClassName` _string_ |  |  |  |
| `terminationGracePeriodSeconds` _integer_ |  |  |  |
| `serviceAccountName` _string_ |  |  |  |
| `pdb` _[RedisPodDisruptionBudget](#redispoddisruptionbudget)_ | PodDisruptionBudget configures a PodDisruptionBudget for the Sentinel pods.<br />The top-level spec.pdb covers only the Redis pods. |  |  |


#### SentinelConfig







_Appears in:_
- [RedisSentinelConfig](#redissentinelconfig)
- [RedisSentinelConfig](#redissentinelconfig)
- [Sentinel](#sentinel)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `additionalSentinelConfig` _string_ |  |  |  |
| `quorum` _string_ |  | 2 |  |
| `parallelSyncs` _string_ |  | 1 |  |
| `failoverTimeout` _string_ |  | 10000 |  |
| `downAfterMilliseconds` _string_ |  | 5000 |  |
| `resolveHostnames` _string_ |  | no |  |
| `announceHostnames` _string_ |  | no |  |


#### Service



Service is the struct to define the service type and its annotations



_Appears in:_
- [ServiceConfig](#serviceconfig)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `type` _string_ |  | ClusterIP | Enum: [LoadBalancer NodePort ClusterIP] <br /> |
| `additionalAnnotations` _object (keys:string, values:string)_ |  |  |  |
| `includeBusPort` _boolean_ | IncludeBusPort when set to true, it will add bus port to the service, such as 16379.<br />This field is only used for Redis cluster mode. |  |  |
| `enabled` _boolean_ |  | true |  |


#### ServiceConfig



ServiceConfig define the type of service to be created and its annotations



_Appears in:_
- [KubernetesConfig](#kubernetesconfig)
- [Sentinel](#sentinel)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `serviceType` _string_ |  |  | Enum: [LoadBalancer NodePort ClusterIP] <br /> |
| `annotations` _object (keys:string, values:string)_ |  |  |  |
| `includeBusPort` _boolean_ | IncludeBusPort when set to true, it will add bus port to the service, such as 16379.<br />This field is only used for Redis cluster mode. |  |  |
| `headless` _[Service](#service)_ | Headless config for which suffix is -headless service |  |  |
| `additional` _[Service](#service)_ | Additional config for which suffix is -additional service |  |  |


#### Sidecar



Sidecar for each Redis pods



_Appears in:_
- [RedisClusterSpec](#redisclusterspec)
- [RedisReplicationSpec](#redisreplicationspec)
- [RedisSentinelSpec](#redissentinelspec)
- [RedisSpec](#redisspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ |  |  |  |
| `image` _string_ |  |  |  |
| `imagePullPolicy` _[PullPolicy](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#pullpolicy-v1-core)_ |  |  |  |
| `resources` _[ResourceRequirements](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#resourcerequirements-v1-core)_ |  |  |  |
| `env` _[EnvVar](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#envvar-v1-core)_ |  |  |  |
| `mountPath` _[VolumeMount](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#volumemount-v1-core)_ |  |  |  |
| `command` _string array_ |  |  |  |
| `ports` _[ContainerPort](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#containerport-v1-core)_ |  |  |  |
| `securityContext` _[SecurityContext](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#securitycontext-v1-core)_ |  |  |  |


#### Storage



Storage is the interface to add pvc and pv support in redis



_Appears in:_
- [ClusterStorage](#clusterstorage)
- [RedisReplicationSpec](#redisreplicationspec)
- [RedisSpec](#redisspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `keepAfterDelete` _boolean_ |  |  |  |
| `volumeClaimTemplate` _[PersistentVolumeClaim](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#persistentvolumeclaim-v1-core)_ |  |  |  |
| `volumeMount` _[AdditionalVolume](#additionalvolume)_ |  |  |  |


#### TLSConfig



TLS Configuration for redis instances



_Appears in:_
- [RedisClusterSpec](#redisclusterspec)
- [RedisReplicationSpec](#redisreplicationspec)
- [RedisSentinelSpec](#redissentinelspec)
- [RedisSpec](#redisspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `ca` _string_ |  |  |  |
| `cert` _string_ |  |  |  |
| `key` _string_ |  |  |  |
| `secret` _[SecretVolumeSource](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.31/#secretvolumesource-v1-core)_ | Reference to secret which contains the certificates |  |  |


