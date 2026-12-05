---
title: "Configuration"
linkTitle: "Configuration"
weight: 5
date: 2022-11-02T00:19:19Z
description: >
  Instructions for configuration of Redis standalone and cluster setup.
---

## ConfigMap and Secret updates

The operator watches external configuration ConfigMaps and the TLS, ACL, and password Secrets referenced by each workload. The StatefulSet pod template records a checksum of ConfigMap content and the Kubernetes resource versions of its Secrets. A metadata-only edit to a Secret also changes its resource version and can start a rollout. With an `OnDelete` update strategy, pods pick up the new template when they are replaced.

If a required source is deleted, the operator leaves the existing StatefulSet unchanged until the source is restored or the reference is removed. A new StatefulSet can still be created while a required source is missing. Its pods need that source to start.
