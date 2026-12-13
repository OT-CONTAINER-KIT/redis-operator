# redis

Redis is a key-value based distributed database, this helm chart is for redis cluster setup. This helm chart needs [Redis Operator](../redis-operator) inside Kubernetes cluster. The redis cluster definition can be modified or changed by [values.yaml](./values.yaml).

**Homepage:** <https://github.com/ot-container-kit/redis-operator>

## Maintainers

| Name | Email | Url |
| ---- | ------ | --- |
| iamabhishek-dubey |  |  |
| sandy724 |  |  |
| shubham-cmyk |  |  |

## Pre-Requisities

- Kubernetes 1.15+
- Helm 3.X
- Redis Operator 0.7.0

## Source Code

* <https://github.com/ot-container-kit/redis-operator>

```shell
helm repo add ot-helm https://ot-container-kit.github.io/helm-charts/

helm install <my-release> ot-helm/redis-cluster \
    --set redisCluster.clusterSize=3 --namespace <namespace>
```

Redis setup can be upgraded by using `helm upgrade` command:-

```shell
helm upgrade <my-release> ot-helm/redis-cluster --install \
    --set redisCluster.clusterSize=5 --namespace <namespace>
```

For uninstalling the chart:-

```shell
helm delete <my-release> --namespace <namespace>
```

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| TLS.ca | string | `"ca.crt"` |  |
| TLS.cert | string | `"tls.crt"` |  |
| TLS.key | string | `"tls.key"` |  |
| TLS.secret.defaultMode | int | `288` |  |
| TLS.secret.secretName | string | `""` |  |
| acl.secret.secretName | string | `""` |  |
| annotations | object | `{}` |  |
| env | list | `[]` |  |
| externalConfig.data | string | `"tcp-keepalive 400\nslowlog-max-len 158\nstream-node-max-bytes 2048\n"` |  |
| externalConfig.enabled | bool | `false` |  |
| externalService.enabled | bool | `false` |  |
| externalService.port | int | `6379` |  |
| externalService.serviceType | string | `"LoadBalancer"` |  |
| initContainer.args | list | `[]` |  |
| initContainer.command | list | `[]` |  |
| initContainer.enabled | bool | `false` |  |
| initContainer.env | list | `[]` |  |
| initContainer.image | string | `""` |  |
| initContainer.imagePullPolicy | string | `"IfNotPresent"` |  |
| initContainer.resources | object | `{}` |  |
| labels | object | `{}` |  |
| podManagementPolicy | string | `"OrderedReady"` |  |
| podSecurityContext.fsGroup | int | `1000` |  |
| podSecurityContext.runAsUser | int | `1000` |  |
| priorityClassName | string | `""` |  |
| redisCluster.clusterSize | int | `3` | Default number of replicas for both leader and follower when not explicitly set |
| redisCluster.clusterVersion | string | `"v7"` |  |
| redisCluster.dynamicConfig | list | `[]` | DynamicConfig is a list of "key value" Redis parameters applied at runtime    via CONFIG SET (without triggering a rolling restart). Note: CONFIG SET is    not persisted to disk, so values are not retained across pod restarts unless    they are also provided through externalConfig.    Example:    dynamicConfig:      - "maxmemory-policy allkeys-lru"      - "slowlog-log-slower-than 5000" |
| redisCluster.enableMasterSlaveAntiAffinity | bool | `false` | Enable pod anti-affinity between leader and follower pods by adding the appropriate label.    Notice that this requires the operator to have its mutating webhook enabled,    otherwise it will only add an annotation to the RedisCluster CR.    Default is false. |
| redisCluster.follower.affinity | string | `nil` |  |
| redisCluster.follower.livenessProbe | object | `{}` |  |
| redisCluster.follower.nodeSelector | string | `nil` |  |
| redisCluster.follower.pdb.enabled | bool | `false` | Enable the PodDisruptionBudget. Set either minAvailable or maxUnavailable, including 0. If neither key is specified, maxUnavailable defaults to 1. |
| redisCluster.follower.readinessProbe | object | `{}` |  |
| redisCluster.follower.replicas | string | `redisCluster.clusterSize` | Number of Redis follower (slave) nodes. Left unset it inherits `clusterSize`; set it explicitly to override that for followers only, including `0` for a leader-only cluster. |
| redisCluster.follower.securityContext | object | `{}` |  |
| redisCluster.follower.serviceType | string | `"ClusterIP"` |  |
| redisCluster.follower.tolerations | list | `[]` |  |
| redisCluster.follower.topologySpreadConstraints | list | `[]` |  |
| redisCluster.image | string | `"quay.io/opstree/redis"` |  |
| redisCluster.digest | string | `""` | Optional image digest (e.g. `sha256:abc...`). If set, rendered as `image:tag@digest`. Can be used instead of or together with tag. |
| redisCluster.imagePullPolicy | string | `"IfNotPresent"` |  |
| redisCluster.imagePullSecrets | object | `{}` |  |
| redisCluster.leader.affinity | object | `{}` |  |
| redisCluster.leader.livenessProbe | object | `{}` |  |
| redisCluster.leader.nodeSelector | string | `nil` |  |
| redisCluster.leader.pdb.enabled | bool | `false` | Enable the PodDisruptionBudget. Set either minAvailable or maxUnavailable, including 0. If neither key is specified, maxUnavailable defaults to 1. |
| redisCluster.leader.readinessProbe | object | `{}` |  |
| redisCluster.leader.replicas | string | `redisCluster.clusterSize` | Number of Redis leader (master) nodes. Left unset it inherits `clusterSize`; set it explicitly to override that for leaders only. |
| redisCluster.leader.securityContext | object | `{}` |  |
| redisCluster.leader.serviceType | string | `"ClusterIP"` |  |
| redisCluster.leader.tolerations | list | `[]` |  |
| redisCluster.leader.topologySpreadConstraints | list | `[]` |  |
| redisCluster.masterSlaveAntiAffinityTopologyKey | string | `""` | TopologyKey for the leader/follower anti-affinity term injected by the operator's    mutating webhook. Empty preserves the previous behaviour ("kubernetes.io/hostname",    i.e. separate nodes). Set to "topology.kubernetes.io/zone" to force each follower into    a different zone than its corresponding leader. Only effective when    enableMasterSlaveAntiAffinity is true and the operator's mutating webhook is enabled. |
| redisCluster.maxMemoryPercentOfLimit | int | `0` | MaxMemoryPercentOfLimit is the percentage of the Redis container memory limit to be used as maxmemory.    When a memory limit exists, the operator also exposes the computed value via the REDIS_MAX_MEMORY env var.    Requires the operator to run with the GenerateConfigInInitContainer feature gate enabled    (featureGates.GenerateConfigInInitContainer=true in the redis-operator chart); otherwise maxmemory stays 0.    Default is 0 (disabled). |
| redisCluster.minReadySeconds | int | `0` |  |
| redisCluster.name | string | `""` |  |
| redisCluster.persistenceEnabled | bool | `true` |  |
| redisCluster.persistentVolumeClaimRetentionPolicy | object | `{}` |  |
| redisCluster.recreateStatefulSetOnUpdateInvalid | bool | `false` | Some fields of statefulset are immutable, such as volumeClaimTemplates.    When set to true, the operator will delete the statefulset and recreate it.    Default is false. |
| redisCluster.redisSecret.secretKey | string | `""` |  |
| redisCluster.redisSecret.secretName | string | `""` |  |
| redisCluster.resources | object | `{}` |  |
| redisCluster.serviceType | string | `"ClusterIP"` |  |
| redisCluster.tag | string | `"v7.0.15"` |  |
| redisExporter.enabled | bool | `false` |  |
| redisExporter.env | list | `[]` |  |
| redisExporter.image | string | `"quay.io/opstree/redis-exporter"` |  |
| redisExporter.digest | string | `""` | Optional image digest (e.g. `sha256:abc...`). If set, rendered as `image:tag@digest`. Can be used instead of or together with tag. |
| redisExporter.imagePullPolicy | string | `"IfNotPresent"` |  |
| redisExporter.resources | object | `{}` |  |
| redisExporter.securityContext | object | `{}` |  |
| redisExporter.tag | string | `"v1.44.0"` |  |
| serviceAccountName | string | `""` |  |
| serviceMonitor.enabled | bool | `false` |  |
| serviceMonitor.extraLabels | object | `{}` | extraLabels are added to the servicemonitor when enabled set to true |
| serviceMonitor.interval | string | `"30s"` |  |
| serviceMonitor.namespace | string | `""` | Namespace where servicemonitor resource will be created, if empty it will be created in the same namespace as the redis-cluster |
| serviceMonitor.scrapeTimeout | string | `"10s"` |  |
| sidecars | list | `[]` |  |
| storageSpec.nodeConfVolume | bool | `true` |  |
| storageSpec.nodeConfVolumeClaimTemplate.spec.accessModes[0] | string | `"ReadWriteOnce"` |  |
| storageSpec.nodeConfVolumeClaimTemplate.spec.resources.requests.storage | string | `"1Gi"` |  |
| storageSpec.volumeClaimTemplate.spec.accessModes[0] | string | `"ReadWriteOnce"` |  |
| storageSpec.volumeClaimTemplate.spec.resources.requests.storage | string | `"1Gi"` |  |
