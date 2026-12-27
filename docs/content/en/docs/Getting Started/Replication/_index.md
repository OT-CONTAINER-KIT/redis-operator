---
title: "Replication"
linkTitle: "Replication"
weight: 10
date: 2023-04-05T19:00:00Z
description: >
  Instructions for setting up Redis Replication
---

> **Note:** It is recommended to enable Sentinel mode for the Replication cluster for enhanced high availability and automatic failover. See [Sentinel Mode](#sentinel-mode) section for configuration details.

## Architecture

Redis is an in-memory key-value store that can be used as a database, cache, and message broker. Redis replication is the process of synchronizing data from a Redis leader node to one or more Redis follower nodes.

In Redis replication, the leader node is responsible for receiving write requests and propagating the changes to one or more follower nodes. The follower nodes receive the data changes from the leader and apply them locally, thereby creating a replica of the leader's dataset.

Redis replication uses asynchronous replication, which means that the leader node does not wait for the follower nodes to apply the changes before sending new updates. Instead, the follower nodes catch up with the leader node as soon as they can, based on the available network bandwidth and the capacity of the hardware.

Redis replication is a powerful feature that enhances the durability and scalability of Redis applications. By using Redis replication, you can distribute the workload across multiple nodes, improve the read performance, and ensure data availability in case of a node failure.

<div align="center" class="mb-0">
    <img src="../../../images/replication-redis.png">
</div>

## Helm Installation

For redis replication setup we can use `helm` command with the reference of replication helm chart and additional properties:

```shell
$ helm install redis-replication ot-helm/redis-replication \
  --set redisreplication.clusterSize=3 --namespace ot-operators
...
NAME: redis-replication
LAST DEPLOYED: Tue Mar 21 22:47:44 2023
NAMESPACE: ot-operators
STATUS: deployed
REVISION: 1
TEST SUITE: None
```

Verify the replication-cluster by checking the pod status of pods.

```shell
$ kubectl get pods -n ot-operators
...
NAME                  READY   STATUS    RESTARTS   AGE
redis-replication-0   1/1     Running   0          2m23s
redis-replication-1   1/1     Running   0          99s
redis-replication-2   1/1     Running   0          59s
```

If all the pods are in the running, then we can check the health of the redis replication-cluster by using redis-cli. Here by default the 0th index redis pod is promoted to master.

## YAML Installation

[Examples](https://github.com/OT-CONTAINER-KIT/redis-operator/tree/main/example/v1beta2) folder has different types of manifests for different scenarios and features. There are these YAML examples present in this directory:

- [additional_config](https://github.com/OT-CONTAINER-KIT/redis-operator/tree/main/example/v1beta2/additional_config)
- [advance_config](https://github.com/OT-CONTAINER-KIT/redis-operator/tree/main/example/v1beta2/advance_config)
- [affinity](https://github.com/OT-CONTAINER-KIT/redis-operator/tree/main/example/v1beta2/affinity)
- [disruption_budget](https://github.com/OT-CONTAINER-KIT/redis-operator/tree/main/example/v1beta2/disruption_budget)
- [external_service](https://github.com/OT-CONTAINER-KIT/redis-operator/tree/main/example/v1beta2/external_service)
- [password_protected](https://github.com/OT-CONTAINER-KIT/redis-operator/tree/main/example/v1beta2/password_protected)
- [private_registry](https://github.com/OT-CONTAINER-KIT/redis-operator/tree/main/example/v1beta2/private_registry)
- [probes](https://github.com/OT-CONTAINER-KIT/redis-operator/tree/main/example/v1beta2/probes)
- [redis_monitoring](https://github.com/OT-CONTAINER-KIT/redis-operator/tree/main/example/v1beta2/redis_monitoring)
- [tls_enabled](https://github.com/OT-CONTAINER-KIT/redis-operator/tree/main/example/v1beta2/tls_enabled)
- [upgrade_strategy](https://github.com/OT-CONTAINER-KIT/redis-operator/tree/main/example/v1beta2/upgrade-strategy)

A sample manifest for deploying redis replication-cluster:

```yaml
---
apiVersion: redis.redis.opstreelabs.in/v1beta2
kind: RedisReplication
metadata:
  name:  redis-replication
spec:
  clusterSize: 3
  podSecurityContext:
    runAsUser: 1000
    fsGroup: 1000
  kubernetesConfig:
    image: quay.io/opstree/redis:v7.0.15
    imagePullPolicy: IfNotPresent
    resources:
      requests:
        cpu: 101m
        memory: 128Mi
      limits:
        cpu: 101m
        memory: 128Mi
  storage:
    volumeClaimTemplate:
      spec:
        # storageClassName: standard
        accessModes: ["ReadWriteOnce"]
        resources:
          requests:
            storage: 1Gi
```

The yaml manifest can easily get applied by using `kubectl`.

```shell
kubectl apply -f replication.yaml
```

## Sentinel Mode

Embedded Sentinel (`RedisReplication.spec.sentinel`) is the recommended way to run Sentinel-backed high availability. When Sentinel mode is enabled, a single controller manages both the Redis replication StatefulSet and the Sentinel StatefulSet alongside it, avoiding coordination races with a standalone `RedisSentinel` controller.

### Enabling Sentinel Mode

Via Helm, enable embedded Sentinel on the `redis-replication` chart:

```shell
helm install redis-replication ot-helm/redis-replication \
  --set redisReplication.clusterSize=3 \
  --set sentinel.enabled=true \
  --set sentinel.size=3 \
  --namespace ot-operators
```

Or add the `sentinel` section to your `RedisReplication` YAML spec:

```yaml
---
apiVersion: redis.redis.opstreelabs.in/v1beta2
kind: RedisReplication
metadata:
  name: redis-replication
spec:
  clusterSize: 3
  sentinel:
    size: 3
    image: quay.io/opstree/redis-sentinel:v7.0.15
    imagePullPolicy: IfNotPresent
  kubernetesConfig:
    image: quay.io/opstree/redis:v7.0.15
    imagePullPolicy: IfNotPresent
  storage:
    volumeClaimTemplate:
      spec:
        accessModes: ["ReadWriteOnce"]
        resources:
          requests:
            storage: 1Gi
```

### Sentinel Configuration Options

| Field | Default | Description |
|-------|---------|-------------|
| `size` | - | Number of Sentinel instances (recommended: 3) |
| `quorum` | "2" | Number of Sentinels required to agree on master failure |
| `parallelSyncs` | "1" | Number of replicas that can sync with master in parallel during failover |
| `failoverTimeout` | "10000" | Failover timeout in milliseconds |
| `downAfterMilliseconds` | "5000" | Time in ms before a master is considered down |
| `tlsAuthClients` | "yes" | With `spec.TLS`, whether Sentinel requires a client certificate: "yes", "optional" or "no". Set a Sentinel password (`redisSecret`) when relaxing it. See [Embedded Sentinel TLS]({{< relref "../../Configuration/RedisReplication/_index.md#embedded-sentinel-tls" >}}) |

Running the Sentinel pods with `readOnlyRootFilesystem: true` needs the `GenerateConfigInInitContainer` feature gate on the operator; see [Embedded Sentinel with a Read-Only Root Filesystem](../../configuration/redisreplication/#embedded-sentinel-with-a-read-only-root-filesystem).
