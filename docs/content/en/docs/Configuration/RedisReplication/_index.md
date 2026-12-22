---
title: "RedisReplication"
linkTitle: "RedisReplication"
weight: 10
date: 2023-04-05T19:00:00Z
description: >
  Configurations and parameters for Redis replication
---

Redis replication configuration can be customized by [values.yaml](https://github.com/OT-CONTAINER-KIT/redis-operator/blob/main/charts/redis-replication/values.yaml). The recommended way of managing the setup is using `helm` but if the setup is not maintained by it, `YAML` CRD parameters can be modified in the manifest.

## Helm Configuration Parameters

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| redisReplication.name | string | `""` | Name override for the RedisReplication resource |
| redisReplication.clusterSize | int | `3` | Number of Redis nodes in the replication setup |
| redisReplication.image | string | `"quay.io/opstree/redis"` | Redis container image |
| redisReplication.tag | string | `"v7.0.15"` | Redis image version tag |
| redisReplication.imagePullPolicy | string | `"IfNotPresent"` | Image pull policy for the Redis image |
| redisReplication.imagePullSecrets | list | `[]` | Image pull secrets for private registries |
| redisReplication.redisSecret.secretName | string | `""` | Secret containing Redis password |
| redisReplication.redisSecret.secretKey | string | `""` | Key in the secret containing Redis password |
| redisReplication.serviceType | string | `"ClusterIP"` | Kubernetes service type used by Redis |
| redisReplication.resources | object | `{}` | Resource requests and limits for Redis pods |
| redisReplication.ignoreAnnotations | list | `[]` | List of annotations ignored by the operator |
| redisReplication.minReadySeconds | int | `0` | Minimum number of seconds for a pod to be ready before it is considered available |
| redisReplication.recreateStatefulSetOnUpdateInvalid | bool | `false` | Recreates the StatefulSet when immutable fields need to be updated |
| redisReplication.maxMemoryPercentOfLimit | int | `0` | Sets Redis maxmemory as a percentage of container memory limit. Requires the `GenerateConfigInInitContainer` feature gate on the operator; otherwise maxmemory stays 0 |
| externalConfig.enabled | bool | `false` | Enables custom Redis configuration from ConfigMap data |
| externalConfig.data | string | multiline config | Additional Redis configuration parameters |
| externalService.enabled | bool | `false` | Enables external access to Redis |
| externalService.serviceType | string | `"NodePort"` | Service type for external Redis access |
| externalService.port | int | `6379` | Port used for external Redis access |
| serviceMonitor.enabled | bool | `false` | Enables Prometheus ServiceMonitor |
| serviceMonitor.interval | string | `"30s"` | Prometheus scrape interval |
| serviceMonitor.scrapeTimeout | string | `"10s"` | Prometheus scrape timeout |
| serviceMonitor.namespace | string | `""` | Namespace where the ServiceMonitor is created |
| redisExporter.enabled | bool | `false` | Enables Redis exporter |
| redisExporter.image | string | `"quay.io/opstree/redis-exporter"` | Redis exporter image |
| redisExporter.tag | string | `"v1.44.0"` | Redis exporter image tag |
| redisExporter.imagePullPolicy | string | `"IfNotPresent"` | Image pull policy for the exporter |
| redisExporter.resources | object | `{}` | Resource requests and limits for the exporter |
| initContainer.enabled | bool | `false` | Enables init container for Redis pods |
| initContainer.image | string | `""` | Init container image |
| initContainer.imagePullPolicy | string | `"IfNotPresent"` | Image pull policy for the init container |
| sidecars | list | `[]` | Additional sidecar containers for Redis pods |
| priorityClassName | string | `""` | Priority class for Redis pods |
| nodeSelector | object | `{}` | Node selector for Redis pods |
| storageSpec.volumeClaimTemplate.spec.accessModes[0] | string | `"ReadWriteOnce"` | Access mode for persistent storage |
| storageSpec.volumeClaimTemplate.spec.resources.requests.storage | string | `"1Gi"` | Requested persistent storage size |
| podSecurityContext.runAsUser | int | `1000` | User ID used to run Redis containers |
| podSecurityContext.fsGroup | int | `1000` | Group ID used for mounted volumes |
| securityContext | object | `{}` | Pod/container security context settings |
| affinity | object | `{}` | Affinity rules for pod scheduling |
| tolerations | list | `[]` | Tolerations for pod scheduling |
| topologySpreadConstraints | list | `[]` | Topology spread constraints for Redis pods |
| serviceAccountName | string | `""` | Service account used by Redis pods |
| TLS.ca | string | `"ca.key"` | Name of the TLS CA file |
| TLS.cert | string | `"tls.crt"` | Name of the TLS certificate file |
| TLS.key | string | `"tls.key"` | Name of the TLS private key file |
| TLS.secret.secretName | string | `""` | Secret containing TLS materials |
| acl.secret.secretName | string | `""` | Secret containing ACL configuration |
| env | list | `[]` | Additional environment variables for Redis pods |
| pdb.enabled | bool | `false` | Enables PodDisruptionBudget |
| pdb.minAvailable | int | `1` | Minimum number of pods that must remain available |
| pdb.maxUnavailable | null | `null` | Maximum number of pods that can be unavailable |
| sentinel.enabled | bool | `false` | Enables Redis Sentinel for automatic failover |
| sentinel.image | string | `"quay.io/opstree/redis-sentinel"` | Redis Sentinel image |
| sentinel.tag | string | `"v7.0.15"` | Redis Sentinel image tag |
| sentinel.imagePullPolicy | string | `"IfNotPresent"` | Image pull policy for Sentinel |
| sentinel.size | int | `3` | Number of Sentinel instances |
| sentinel.resources | object | `{}` | Resource requests and limits for Sentinel |
| sentinel.ignoreAnnotations | list | `[]` | Annotations of the RedisReplication not copied to the Sentinel StatefulSet and pods |
| sentinel.minReadySeconds | int | `0` | Minimum number of seconds for a Sentinel pod to be ready |
| sentinel.parallelSyncs | string | `"1"` | Number of replicas reconfigured in parallel during failover |
| sentinel.failoverTimeout | string | `"10000"` | Sentinel failover timeout in milliseconds |
| sentinel.downAfterMilliseconds | string | `"5000"` | Time before Sentinel considers the master down |
| sentinel.resolveHostnames | string | `"no"` | Whether Sentinel resolves hostnames instead of IPs |
| sentinel.announceHostnames | string | `"no"` | Whether Sentinel announces hostnames to clients |
| sentinel.tlsAuthClients | string | `""` | Whether Sentinel requires a client certificate when TLS is enabled: `"yes"` (the default when empty), `"optional"` or `"no"`. Quote the value. See [Sentinel clients without a client certificate](#sentinel-clients-without-a-client-certificate) |
| sentinel.redisSecret.secretName | string | `""` | Secret containing the Sentinel password (`requirepass` on port 26379) |
| sentinel.redisSecret.secretKey | string | `""` | Key in the secret containing the Sentinel password |
| sentinel.pdb.enabled | bool | `false` | Creates a PodDisruptionBudget for the Sentinel pods, named after the Sentinel StatefulSet. The top-level `pdb` covers only the Redis pods |
| sentinel.pdb.minAvailable | int | `null` | Minimum number of Sentinel pods that must stay available. With neither this nor `maxUnavailable` set, a majority of the Sentinels |
| sentinel.pdb.maxUnavailable | int | `null` | Maximum number of Sentinel pods that can be unavailable. Takes precedence over `minAvailable` |

## RedisReplication Instance Configuration

### Dynamic Configuration

Redis Operator supports dynamic configuration for Redis instances in a replication setup through the top-level `redisConfig` field. You can set Redis configuration parameters that can be modified at runtime without requiring a restart.

#### Example Configuration

```yaml
apiVersion: redis.redis.opstreelabs.in/v1beta2
kind: RedisReplication
metadata:
  name: redis-replication
spec:
  redisConfig:
    dynamicConfig:
      - "maxmemory-policy allkeys-lru"
      - "slowlog-log-slower-than 5000"
```

#### Configuration Application

- Dynamic configurations are applied to all Redis instances in the replication setup
- The operator ensures all accessible instances receive the configuration
- If an instance is not ready or accessible, it will be skipped and retried in the next reconciliation
- Configuration changes are applied only when the replication setup is in a ready state

#### Important Notes

1. **Configuration Validation**
   - Ensure the configuration parameters are supported by your Redis version
   - Use proper format: "parameter value" (e.g., "maxmemory-policy allkeys-lru")
   - Invalid configurations will be logged and skipped

2. **Monitoring**
   - Configuration changes are logged at the pod level
   - Check pod logs for configuration status and any errors
   - Use `kubectl exec` to verify configurations:

   ```bash
   kubectl exec -it <pod-name> -- redis-cli CONFIG GET <parameter>
   ```

3. **Best Practices**
   - Use dynamic configuration for parameters that need to be consistent across the replication setup
   - Test configuration changes in non-production environments first

4. **Limitations**
   - Only supports parameters that can be modified at runtime
   - `CONFIG SET` is not persisted to disk, so values supplied through `dynamicConfig` are **not retained across pod restarts** unless they are also provided through `externalConfig` (`additionalRedisConfig`). `dynamicConfig` is applied at runtime only and intentionally does not rewrite the ConfigMap, so that runtime-tunable parameters do not trigger a StatefulSet rolling restart.

## Embedded Sentinel Authentication

When `spec.sentinel` is set, two secrets control authentication:

- `spec.kubernetesConfig.redisSecret` is the Redis password. The embedded Sentinel uses it as `auth-pass` towards the monitored master; it is passed to the Sentinel pod as `MASTER_PASSWORD`, and the operator sets it again with `SENTINEL SET mymaster auth-pass` whenever it points Sentinel at a new master address.
- `spec.sentinel.redisSecret` is the Sentinel's own password (`requirepass` on port 26379), the same role `kubernetesConfig.redisSecret` plays on a standalone `RedisSentinel`. It is passed to the Sentinel pod as `REDIS_PASSWORD`; the operator authenticates to Sentinel with it, and Sentinel-aware clients must send it as well. When it is omitted, the Sentinel port accepts unauthenticated connections.
- The preStop hook of the Redis pods runs `SENTINEL FAILOVER` when the master is terminated. It authenticates to Sentinel with `spec.sentinel.redisSecret`, which is passed to the Redis pods as `SENTINEL_REDISCLI_AUTH`, and sends no password when it is omitted. The two secrets may hold different passwords.

Previously `spec.sentinel.redisSecret` only changed the boot-time `MASTER_PASSWORD` and the Sentinel port was always unauthenticated. If you already set it, upgrading enables `requirepass` on the Sentinel pods, so clients that discover the master through Sentinel must start sending that password.

```yaml
apiVersion: redis.redis.opstreelabs.in/v1beta2
kind: RedisReplication
metadata:
  name: redis-replication
spec:
  clusterSize: 3
  kubernetesConfig:
    image: quay.io/opstree/redis:latest
    redisSecret:
      name: redis-secret
      key: password
  sentinel:
    size: 3
    image: quay.io/opstree/redis-sentinel:latest
    redisSecret:
      name: redis-sentinel-secret
      key: password
```

## Embedded Sentinel Probes

The Sentinel container has readiness and liveness probes that run `redis-cli PING` against port 26379 and expect `PONG`, authenticating with `spec.sentinel.redisSecret` when it is set and using TLS when `spec.TLS` is set. A Sentinel pod is ready only once it answers. The operator waits for all Sentinel pods to be ready before configuring replication and asks only ready Sentinels which master they monitor.

## Embedded Sentinel with a Read-Only Root Filesystem

Sentinel rewrites `sentinel.conf` while it runs and exits at startup when it cannot write to that file. By default the sentinel image's entrypoint renders the file in the image's `/etc/redis`, so with `spec.sentinel.securityContext.readOnlyRootFilesystem: true` the Sentinel container exits with `Sentinel config file /etc/redis/sentinel.conf is not writable: Read-only file system`.

To run the embedded Sentinel with a read-only root filesystem, enable the [`GenerateConfigInInitContainer`](../../advance-configuration/feature-gates/#generateconfigininitcontainer) feature gate on the operator. The gate applies to the whole operator, not to one resource: turning it on changes the pod templates of every kind the operator manages and replaces their pods once. The Sentinel pods are then built like the pods of a `RedisSentinel`:

- An `init-config` init container, running the operator image, renders `sentinel.conf` into an `emptyDir` volume mounted at `/etc/redis`. It uses `spec.sentinel.securityContext` and `spec.sentinel.resources`.
- The Sentinel container starts `redis-sentinel /etc/redis/sentinel.conf` instead of the image entrypoint and rewrites the file in that volume, so nothing is written to the root filesystem. The image must have `redis-sentinel` on its `PATH`.
- The rendered file has no `sentinel monitor` line. As before, the operator registers the master with `SENTINEL MONITOR` once the Sentinel answers.
- The file survives a restart of the Sentinel container, which therefore comes back with the same Sentinel ID and the master, replicas and Sentinels it knew. The file is rendered when the pod starts, not at a container restart, so settings that come from the environment are not rendered again then. A replaced pod starts from a newly rendered file.
- With `spec.TLS`, the `<name>-s-tls` ConfigMap is still included after the rendered TLS settings, so the TLS behaviour described below does not change.

```yaml
spec:
  sentinel:
    size: 3
    image: quay.io/opstree/redis-sentinel:latest
    securityContext:
      readOnlyRootFilesystem: true
      allowPrivilegeEscalation: false
      capabilities:
        drop: ["ALL"]
```

Sentinel can rewrite the file whichever users the two containers run as, so no `runAsUser` is required. At startup Sentinel logs `Failed to write PID file: Read-only file system`; nothing uses that file and the message can be ignored.

Two things to know when the gate is on, with or without a read-only root:

- **Pods that are already crash looping.** The StatefulSet creates and updates the Sentinel pods in order and waits for each to be ready, so it does not replace a pod that is crash looping when its template changes. Delete such a pod once after correcting the cause. This includes a Sentinel pod that was crash looping on a read-only root before the gate was enabled.
- **Hostnames.** With `resolveHostnames: "yes"` the file holds the hostnames Sentinel was given. A Sentinel container that restarts while the hostname of its master does not resolve exits with `Can't resolve instance hostname` on Redis 6.2.5; Redis 6.2.14 and newer start and keep retrying.

The feature gate changes the Sentinel pod template whether or not the root filesystem is read-only. If the operator already runs with the gate enabled, upgrading to a version with this behaviour replaces the Sentinel pods of every `RedisReplication` once, following the StatefulSet's update strategy. Without the gate the Sentinel pods are unchanged and need a writable root filesystem.

## Embedded Sentinel TLS

When `spec.TLS` is set, the embedded Sentinel uses the same TLS secret as the Redis pods:

- The secret is mounted at `/tls` in the Sentinel pods, which listen only on TLS (port 26379) and, by default, require a client certificate.
- Sentinel connects to Redis and to the other Sentinels over TLS, presenting the same certificate.
- The operator connects to Sentinel over TLS with that certificate as well. It verifies the certificate chain against the CA in the secret but not the hostname, as it does for the Redis pods.

Because one certificate is used as both server and client certificate, it must be valid for both: either it has no extended key usage, or it lists both `server auth` and `client auth`. The secret must contain the CA certificate (`ca.crt`, or the key named in `spec.TLS.ca`). Sentinel needs it to verify Redis and its peers, and the operator verifies Sentinel against it, so unlike the Redis connections neither falls back to the system trust store. While the CA is missing from the secret, for example during a rotation, the operator does not connect to Sentinel and retries on the next reconcile.

The sentinel image only configures the TLS listener, so the operator adds `tls-replication yes` and `tls-auth-clients yes` (or the value of `spec.sentinel.tlsAuthClients`, see below) through an owned ConfigMap named `<name>-s-tls`. The image includes that file as the last line of `sentinel.conf`. If a ConfigMap with that name already exists and is not controlled by the RedisReplication, the operator leaves it untouched and reports an error instead of taking it over. `spec.sentinel.additionalSentinelConfig` is not applied to the embedded Sentinel.

Sentinel-aware clients must connect to the Sentinel service over TLS and, unless `spec.sentinel.tlsAuthClients` relaxes it, present a client certificate signed by the same CA.

On certificate renewal, the operator records the TLS Secret's new resource version in both the Redis and embedded Sentinel pod templates. With rolling updates, Kubernetes replaces the pods so the processes load the new certificate. Keep the old and new certificates valid under the same CA during the rollout so pods can still communicate.

Changes to the Redis password or the embedded Sentinel password also update both templates. Sentinel uses the Redis password to monitor the master, and Redis uses the Sentinel password in its preStop hook. An external Secret reloader is unnecessary for these rotations. The operator still copies annotations from the RedisReplication to both StatefulSets and their pod templates, subject to `spec.kubernetesConfig.ignoreAnnotations` for Redis and `spec.sentinel.ignoreAnnotations` for Sentinel.

```yaml
apiVersion: redis.redis.opstreelabs.in/v1beta2
kind: RedisReplication
metadata:
  name: redis-replication
spec:
  clusterSize: 3
  TLS:
    ca: ca.crt
    cert: tls.crt
    key: tls.key
    secret:
      secretName: redis-tls-cert
  kubernetesConfig:
    image: quay.io/opstree/redis:latest
  sentinel:
    size: 3
    image: quay.io/opstree/redis-sentinel:latest
```

### Sentinel clients without a client certificate

By default a client that verifies the Sentinel certificate but presents none of its own is disconnected during the TLS handshake, so it cannot ask Sentinel for the master address. `spec.sentinel.tlsAuthClients` sets the Sentinel `tls-auth-clients` directive for deployments whose clients have no client certificates:

| Value | Sentinel port 26379 |
|-------|---------------------|
| `"yes"` (default) | A client certificate signed by the CA of `spec.TLS` is required. |
| `"optional"` | Clients without a certificate are accepted. A certificate that is presented is still verified. |
| `"no"` | Sentinel does not ask for a client certificate. |

Quote the value: unquoted `yes` and `no` are YAML booleans. The API server rejects them, and so does the Helm chart for `sentinel.tlsAuthClients`. The field has no effect without `spec.TLS`.

**Security:** with `"optional"` or `"no"` the certificate no longer restricts who can talk to Sentinel. Unless a Sentinel password is set, every client that can reach port 26379 can run any Sentinel command, including `SENTINEL FAILOVER`, `SENTINEL SET` and `SENTINEL REMOVE`. Set `spec.sentinel.redisSecret` (see [Embedded Sentinel Authentication](#embedded-sentinel-authentication)) when relaxing this, and consider a NetworkPolicy for the Sentinel pods. With the password set, a client without a certificate must authenticate before Sentinel answers it. The Sentinel password is a single shared credential: every application that is given it to discover the master can also run `SENTINEL FAILOVER`, `SENTINEL SET`, `SENTINEL REMOVE` and `SENTINEL MONITOR`. With a relaxed value any client that can reach the port can attempt `AUTH`, so the password must be strong. The operator does not refuse a relaxed value without a password: restricting access to the port with a NetworkPolicy is a valid setup.

The setting only concerns clients. Connections stay encrypted, Sentinel still presents its certificate and verifies Redis and the other Sentinels against the CA, and the operator, the probes and the preStop hook keep presenting the certificate.

Sentinel reads the directive only when its process starts. When the value changes, the operator rewrites the `<name>-s-tls` ConfigMap at once and updates the Sentinel pod template, so the Sentinel pods are replaced according to `spec.sentinel.updateStrategy`: one at a time with the default `RollingUpdate`, or when you delete them with `OnDelete`. A Sentinel applies the new value the next time it starts. That is normally when its pod is replaced, but all Sentinel pods mount the same ConfigMap, so a container that restarts in a pod that has not been replaced yet, for example after a failed liveness probe or a `SHUTDOWN`, also starts with the new value. `OnDelete` therefore cannot be relied on to hold the change back. The setting is in force on every Sentinel once the last pod has been replaced. Leaving the field unset and setting it to `"yes"` render the same pods, so adding the field with its default restarts nothing, and upgrading the operator does not restart Sentinels that do not set it.

As with every change that replaces the Sentinel pods, master discovery is interrupted during the roll. A replaced Sentinel is ready as soon as it answers `PING`, but it answers `SENTINEL get-master-addr-by-name` with `0.0.0.0` until the operator has registered the master with it again. The operator may do that only once the whole Sentinel StatefulSet is ready again, so towards the end of the roll most or all Sentinels can answer that way at the same time, and `spec.sentinel.minReadySeconds` makes that period longer, because it makes the roll longer. Clients should retry such an answer.

```yaml
apiVersion: redis.redis.opstreelabs.in/v1beta2
kind: RedisReplication
metadata:
  name: redis-replication
spec:
  clusterSize: 3
  TLS:
    ca: ca.crt
    cert: tls.crt
    key: tls.key
    secret:
      secretName: redis-tls-cert
  kubernetesConfig:
    image: quay.io/opstree/redis:latest
  sentinel:
    size: 3
    image: quay.io/opstree/redis-sentinel:latest
    tlsAuthClients: "optional"
    redisSecret:
      name: redis-sentinel-secret
      key: password
```

## ACL Configuration

Enabling `spec.acl` (either `acl.secret` or `acl.persistentVolumeClaim`) makes Redis load users from the ACL file via the `aclfile` directive. Once `aclfile` is set, the ACL file is the sole authority on users: `requirepass` is ignored, and when the file does not define `default`, Redis creates a `default` user without a password.

The operator, the health probes, replicas (`masterauth`) and Sentinel (`auth-pass`) all authenticate as the `default` user with the password from `spec.kubernetesConfig.redisSecret`. When both `redisSecret` and `acl` are configured, the ACL file must therefore define the `default` user with the same password, either in plain text (`>password`) or as a SHA-256 hash (`#<sha256>`):

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: redis-secret
stringData:
  password: Opstree1234
  user.acl: |
    user default on >Opstree1234 ~* &* +@all
    user app on >app-password ~app:* &* +@all
---
apiVersion: redis.redis.opstreelabs.in/v1beta2
kind: RedisReplication
metadata:
  name: redisreplication
spec:
  kubernetesConfig:
    redisSecret:
      name: redis-secret
      key: password
  acl:
    secret:
      secretName: redis-secret
```

With the `GenerateConfigInInitContainer` feature gate enabled, the `init-config` container validates this before writing the configuration. It fails with a descriptive error when the ACL file is missing, does not define `default`, leaves it disabled (no `on`), sets it to `nopass`, or defines it with a different password, instead of letting the pod crash-loop on `NOAUTH`.
