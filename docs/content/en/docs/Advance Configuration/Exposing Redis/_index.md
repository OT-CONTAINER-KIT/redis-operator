---
title: "Exposing Redis Service"
linkTitle: "Exposing Redis Service"
weight: 10
date: 2022-11-02T00:19:19Z
description: >
  Instructions for exposing redis outside Kubernetes cluster
---

Redis Services use `ClusterIP` by default. To connect from outside Kubernetes, you can expose an additional Service as a `NodePort` or a `LoadBalancer`.

The examples below expose standalone Redis through a private AWS load balancer. Before using either example, create a Secret named `redis-auth` with a `password` key in the `ot-operators` namespace, or substitute your existing Redis password Secret. For an existing instance, verify password authentication is active before exposing its Service. Restrict access to trusted client networks. On another cloud, replace the AWS annotation with your provider's private load balancer settings before applying the example.

## Exposing Service

### Helm values

Save the following values in `custom-values.yaml` for the `redis` chart.

```yaml
redisStandalone:
  redisSecret:
    secretName: redis-auth
    secretKey: password
externalService:
  enabled: true
  annotations:
    service.beta.kubernetes.io/aws-load-balancer-scheme: internal
  serviceType: LoadBalancer
  port: 6379
```

```shell
helm upgrade --install redis ot-helm/redis -n ot-operators --reuse-values -f custom-values.yaml
kubectl get service redis-external-service -n ot-operators
```

For the `redis-cluster` chart, put the password reference under `redisCluster.redisSecret` and keep the same `externalService` values. Install or upgrade the cluster release with that values file.

```shell
helm upgrade --install redis-cluster ot-helm/redis-cluster -n ot-operators --reuse-values -f custom-values.yaml
```

### Redis custom resource

With the operator installed, this manifest creates a standalone Redis instance and an additional Service. For an existing instance, edit the corresponding fields in its existing manifest and retain its other settings.

```yaml
apiVersion: redis.redis.opstreelabs.in/v1beta2
kind: Redis
metadata:
  name: redis
  namespace: ot-operators
spec:
  kubernetesConfig:
    image: quay.io/opstree/redis:v7.0.15
    redisSecret:
      name: redis-auth
      key: password
    service:
      serviceType: LoadBalancer
      annotations:
        service.beta.kubernetes.io/aws-load-balancer-scheme: internal
      additional:
        enabled: true
```

After applying the manifest, check the `EXTERNAL-IP` column for the assigned address or hostname.

```shell
kubectl get service redis-additional -n ot-operators
```

### Redis Cluster clients

The operator creates separate leader and follower Services for a `RedisCluster`. A cluster client connects to an initial endpoint and follows `MOVED` redirects to the node that owns each key. Before exposing a cluster, verify that clients can resolve and reach every advertised node address. A shared load balancer alone does not provide that routing.
