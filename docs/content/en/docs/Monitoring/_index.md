---
title: "Monitoring"
linkTitle: "Monitoring"
weight: 8
date: 2022-11-02T00:19:19Z
description: >
  Monitoring of Redis standalone and cluster setup using Prometheus
---

# Collecting Redis Instance Metrics (redis-exporter)

The redis-operator uses [redis-exporter](https://github.com/oliver006/redis_exporter) to expose metrics of redis setup in Prometheus format. This exporter captures metrics for both redis standalone and cluster setup.

The monitoring architecture is illustrated in the diagram:

![redis_operator_architecture](../../../images/redis-operator-architecture.png)

## Enable the Redis exporter

### Helm values

For the `redis` or `redis-cluster` chart, save these values in `monitoring-values.yaml`. The chart combines `image` and `tag` into the exporter image reference.

```yaml
redisExporter:
  enabled: true
  image: quay.io/opstree/redis-exporter
  tag: v1.44.0
```

Pass the values file to the chart for your deployment.

Enabling monitoring for standalone setup:

```shell
$ helm upgrade redis ot-helm/redis -f monitoring-values.yaml \
  --install --reuse-values --namespace ot-operators
```

Enabling monitoring for cluster setup:

```shell
$ helm upgrade redis-cluster ot-helm/redis-cluster -f monitoring-values.yaml \
  --install --reuse-values --namespace ot-operators
```

### Redis custom resource

This manifest creates a `RedisCluster` with the exporter enabled. To enable monitoring for an existing `Redis` or `RedisCluster`, add the `spec.redisExporter` block to its existing manifest.

```yaml
apiVersion: redis.redis.opstreelabs.in/v1beta2
kind: RedisCluster
metadata:
  name: redis-cluster
  namespace: ot-operators
spec:
  clusterSize: 3
  kubernetesConfig:
    image: quay.io/opstree/redis:v7.0.15
    imagePullPolicy: Always
  redisExporter:
    enabled: true
    image: quay.io/opstree/redis-exporter:v1.44.0
    imagePullPolicy: Always
```

## ServiceMonitor

With [Prometheus Operator](https://github.com/prometheus-operator/prometheus-operator) installed, create a `ServiceMonitor` to scrape the exporter. These examples put the monitor in `monitoring` and the Redis Services in `ot-operators`. Use a monitor namespace and labels selected by your Prometheus deployment.

### Helm values

Add these values to the exporter values above and run the same Helm command.

```yaml
serviceMonitor:
  enabled: true
  interval: 30s
  scrapeTimeout: 10s
  namespace: monitoring
```

### ServiceMonitor manifests

Set `spec.namespaceSelector.matchNames` to the namespace containing the Redis Services.

When the exporter is enabled, the operator creates a dedicated `<name>-metrics` service labelled with `app.kubernetes.io/component: metrics`. For standalone, replication and sentinel setups the regular Redis service exposes the exporter port as well, so a selector that only matches `redis_setup_type` selects both services and Prometheus scrapes the exporter twice. Match on `app.kubernetes.io/component: metrics` as well to select only the metrics service. When the exporter is disabled again, the operator deletes the dedicated metrics service on the next reconcile so it does not remain orphaned without a backing exporter.

ServiceMonitor for Redis cluster setup:

```yaml
---
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: redis-cluster
  namespace: monitoring
spec:
  selector:
    matchLabels:
      redis_setup_type: cluster
      app.kubernetes.io/component: metrics
  endpoints:
  - port: redis-exporter
    interval: 30s
    scrapeTimeout: 10s
  namespaceSelector:
    matchNames:
    - ot-operators
```

ServiceMonitor for Redis standalone setup:

```yaml
---
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: redis-standalone
  namespace: monitoring
spec:
  selector:
    matchLabels:
      redis_setup_type: standalone
      app.kubernetes.io/component: metrics
  endpoints:
  - port: redis-exporter
    interval: 30s
    scrapeTimeout: 10s
  namespaceSelector:
    matchNames:
    - ot-operators
```

### One ServiceMonitor for the whole fleet

The `serviceMonitor` option of the `redis-cluster` chart creates two ServiceMonitors (leader and follower) for every RedisCluster release. With many clusters that means many ServiceMonitor objects and many Prometheus scrape jobs. Because every cluster's metrics services carry the same labels, a single ServiceMonitor can scrape all of them instead. The `redis-operator` chart can create it:

```yaml
fleetServiceMonitor:
  enabled: true
  setupTypes: [cluster]          # also: standalone, replication, sentinel
  targetNamespaces: [redis-prod] # empty = the ServiceMonitor's namespace; or allNamespaces: true
  extraLabels:
    release: kube-prometheus-stack
```

Then disable the per-release ServiceMonitors (`serviceMonitor.enabled=false`) in the `redis-cluster` chart and keep `redisExporter.enabled=true`. New clusters are scraped as soon as the operator creates their metrics services. The `job` and `service` labels on the scraped series still name each cluster's service (for example `my-cluster-leader-metrics`), the same as with per-release ServiceMonitors.

## Grafana Dashboards

There is detailed dashboard created for Redis cluster monitoring setup. Refer to that dashboard once the metrics are available inside Prometheus setup.

[Redis Operator Cluster Dashboard for Prometheus](https://github.com/OT-CONTAINER-KIT/redis-operator/blob/main/dashboards/redis-operator-cluster.json)

![redis_grafana_dashboard](../../../images/grafana1.3b7d307c.png)

# Collecting Redis Operator Controller Metrics

The Redis Operator exposes its own **controller metrics** (for both RedisCluster and RedisReplication reconciliations) at the `/metrics` endpoint served on port `8080` directly by the operator container (plain HTTP, no kube-rbac-proxy involved).

These metrics answer questions such as:
* Is the controller healthy?
* Were any reconciliations skipped?
* How many reshard / rebalance operations have been executed?
* Do all replications have a master?

### PodMonitor

If you deploy Prometheus with the **Prometheus Operator**, scrape the controller metrics by creating the following `PodMonitor` (adjust the namespace if you deploy the operator elsewhere):

```yaml
apiVersion: monitoring.coreos.com/v1
kind: PodMonitor
metadata:
  name: redis-operator
  namespace: ot-operators
spec:
  namespaceSelector:
    any: true
  selector:
    matchLabels:
      name: redis-operator
  podTargetLabels:
    - name
  podMetricsEndpoints:
    - port: metrics
      path: /metrics
      scheme: http
      interval: 30s
      scrapeTimeout: 10s
```

If you run a self-managed Prometheus, configure a scrape-config targeting pods with `name=redis-operator` label on port `8080`.

### Grafana Dashboard

An example dashboard that visualises controller health, replica counts and operation rates is available at:

`dashboards/redis-operator.json`

Import this JSON file into Grafana and select your Prometheus datasource.
