# redis

Redis is a key-value based distributed database, this helm chart is for redis cluster setup. This helm chart needs [Redis Operator](../redis-operator) inside Kubernetes cluster. The redis cluster definition can be modified or changed by [values.yaml](./values.yaml).

> **Note:** For new deployments, prefer the [`redis-replication`](../redis-replication) chart with `sentinel.enabled=true` (`RedisReplication.spec.sentinel`), where a single controller coordinates both Redis and Sentinel. This chart remains supported for existing standalone `RedisSentinel` deployments.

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

helm install <my-release> ot-helm/redis-sentinel --namespace <namespace>
```

Redis setup can be upgraded by using `helm upgrade` command:-

```shell
helm upgrade <my-release> ot-helm/redis-sentinel --install --namespace <namespace>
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
| affinity | object | `{}` |  |
| annotations | object | `{}` |  |
| env | list | `[]` |  |
| externalConfig.data | string | `"tcp-keepalive 400\nslowlog-max-len 158\nstream-node-max-bytes 2048\n"` |  |
| externalConfig.enabled | bool | `false` |  |
| externalService.enabled | bool | `false` |  |
| externalService.port | int | `26379` |  |
| externalService.serviceType | string | `"NodePort"` |  |
| initContainer.args | list | `[]` |  |
| initContainer.command | list | `[]` |  |
| initContainer.enabled | bool | `false` |  |
| initContainer.env | list | `[]` |  |
| initContainer.image | string | `""` |  |
| initContainer.imagePullPolicy | string | `"IfNotPresent"` |  |
| initContainer.resources | object | `{}` |  |
| labels | object | `{}` |  |
| livenessProbe.failureThreshold | int | `3` |  |
| livenessProbe.initialDelaySeconds | int | `1` |  |
| livenessProbe.periodSeconds | int | `10` |  |
| livenessProbe.successThreshold | int | `1` |  |
| livenessProbe.timeoutSeconds | int | `1` |  |
| nodeSelector | object | `{}` |  |
| pdb.enabled | bool | `false` | Enable the PodDisruptionBudget. Set either minAvailable or maxUnavailable, including 0. If neither key is specified, minAvailable defaults to 1. |
| podManagementPolicy | string | `"OrderedReady"` |  |
| podSecurityContext.fsGroup | int | `1000` |  |
| podSecurityContext.runAsUser | int | `1000` |  |
| priorityClassName | string | `""` |  |
| readinessProbe.failureThreshold | int | `3` |  |
| readinessProbe.initialDelaySeconds | int | `1` |  |
| readinessProbe.periodSeconds | int | `10` |  |
| readinessProbe.successThreshold | int | `1` |  |
| readinessProbe.timeoutSeconds | int | `1` |  |
| redisExporter.enabled | bool | `false` |  |
| redisExporter.env | list | `[]` |  |
| redisExporter.image | string | `"quay.io/opstree/redis-exporter"` |  |
| redisExporter.digest | string | `""` | Optional image digest (e.g. `sha256:abc...`). If set, rendered as `image:tag@digest`. Can be used instead of or together with tag. |
| redisExporter.imagePullPolicy | string | `"IfNotPresent"` |  |
| redisExporter.resources | object | `{}` |  |
| redisExporter.securityContext | object | `{}` |  |
| redisExporter.tag | string | `"v1.44.0"` |  |
| redisSentinel.clusterSize | int | `3` |  |
| redisSentinel.ignoreAnnotations | list | `[]` |  |
| redisSentinel.image | string | `"quay.io/opstree/redis-sentinel"` |  |
| redisSentinel.digest | string | `""` | Optional image digest (e.g. `sha256:abc...`). If set, rendered as `image:tag@digest`. Can be used instead of or together with tag. |
| redisSentinel.imagePullPolicy | string | `"IfNotPresent"` |  |
| redisSentinel.imagePullSecrets | list | `[]` |  |
| redisSentinel.minReadySeconds | int | `0` |  |
| redisSentinel.name | string | `""` |  |
| redisSentinel.persistentVolumeClaimRetentionPolicy | object | `{}` |  |
| redisSentinel.recreateStatefulSetOnUpdateInvalid | bool | `false` | Some fields of statefulset are immutable, such as volumeClaimTemplates. When set to true, the operator will delete the statefulset and recreate it. Default is false. |
| redisSentinel.redisSecret.secretKey | string | `""` |  |
| redisSentinel.redisSecret.secretName | string | `""` |  |
| redisSentinel.resources | object | `{}` |  |
| redisSentinel.serviceType | string | `"ClusterIP"` |  |
| redisSentinel.tag | string | `"v7.0.15"` |  |
| redisSentinelConfig.announceHostnames | string | `""` |  |
| redisSentinelConfig.downAfterMilliseconds | string | `""` |  |
| redisSentinelConfig.failoverTimeout | string | `""` |  |
| redisSentinelConfig.masterGroupName | string | `""` |  |
| redisSentinelConfig.parallelSyncs | string | `""` |  |
| redisSentinelConfig.quorum | string | `""` |  |
| redisSentinelConfig.redisPort | string | `""` |  |
| redisSentinelConfig.redisReplicationName | string | `"redis-replication"` |  |
| redisSentinelConfig.redisReplicationPassword.secretKey | string | `""` |  |
| redisSentinelConfig.redisReplicationPassword.secretName | string | `""` |  |
| redisSentinelConfig.resolveHostnames | string | `""` |  |
| securityContext | object | `{}` |  |
| serviceAccountName | string | `""` |  |
| serviceMonitor.enabled | bool | `false` |  |
| serviceMonitor.extraLabels | object | `{}` | extraLabels are added to the servicemonitor when enabled set to true |
| serviceMonitor.interval | string | `"30s"` |  |
| serviceMonitor.namespace | string | `""` | Namespace where servicemonitor resource will be created, if empty it will be created in the same namespace as the redis-sentinel |
| serviceMonitor.scrapeTimeout | string | `"10s"` |  |
| sidecars | list | `[]` |  |
| tolerations | list | `[]` |  |
| topologySpreadConstraints | list | `[]` |  |
