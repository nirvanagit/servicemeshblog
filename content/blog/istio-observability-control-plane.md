---
title: "Istio Observability Series (2/2): Golden Signals for the Control Plane — Monitoring istiod"
date: 2026-03-26
draft: false
tags: ["istio", "istiod", "observability", "prometheus", "grafana", "metrics", "xds"]
categories: ["observability"]
author: "Service Mesh Blog"
description: "Part 2 of our observability series. The golden signals for Istio's control plane — xDS push latency, config convergence, push rejections, certificate health, and istiod scaling thresholds."
ShowToc: true
TocOpen: false
---

> *This is **Part 2 of 2** in the Istio Observability series. This post covers the **control plane** (istiod). [Part 1 covers the **data plane** (HTTP, TLS, gRPC)](/blog/istio-observability-data-plane/).*

---

## Why Monitor the Control Plane Separately?

The control plane — **istiod** — is the brain of the mesh. It compiles Istio configuration (VirtualServices, DestinationRules, etc.) into Envoy xDS configuration and pushes it to every sidecar. It also manages mTLS certificates via its built-in CA.

A healthy data plane depends entirely on a healthy control plane:

- If istiod is **slow**, sidecars receive stale routing rules and traffic shifts are delayed
- If istiod is **overloaded**, new pods can't join the mesh and certificate rotation stalls
- If istiod is **pushing bad config**, sidecars silently reject updates and continue with old rules — a failure mode that `kubectl apply` will never surface

Most teams invest heavily in data plane observability (request latency, error rates) but have zero visibility into whether their config changes are actually reaching their proxies. This post fixes that.

---

## How the Control Plane Works (The Metrics Context)

Before diving into metrics, it helps to understand the flow that istiod goes through when you apply a configuration change:

```mermaid
sequenceDiagram
    participant User as kubectl apply
    participant API as Kubernetes API
    participant Istiod as istiod
    participant Proxy as Envoy Sidecar

    User->>API: Apply VirtualService

    API->>Istiod: Watch event<br/>(config changed)

    Note over Istiod: Debounce period<br/>(batch rapid changes)

    Note over Istiod: Compute xDS update<br/>(translate Istio → Envoy config)

    Note over Istiod: Queue push<br/>(wait for worker)

    Istiod->>Proxy: xDS push<br/>(CDS, LDS, RDS, EDS)

    alt Config valid
        Proxy->>Istiod: ACK
        Note over Proxy: Apply new config
    else Config invalid
        Proxy->>Istiod: NACK (rejection)
        Note over Proxy: Keep old config
    end
```

Each step in this flow has a corresponding metric. Together they tell you the complete story of configuration health. One caveat up front: istiod's latency metrics stop when istiod finishes *sending* a push. The proxy's ACK or NACK, and the time Envoy takes to apply the config, are tracked separately (by rejection metrics and `istioctl proxy-status`).

All metric names, types, and labels in this post were checked against `pilot/pkg/xds/monitoring.go`, `pkg/xds/monitoring.go`, and `security/pkg/server/ca/monitoring.go` on istio/istio master (December 2026). Queries that use `{app="istiod"}` assume your Prometheus scrape config copies pod labels onto the series, as the `labelmap` rule for `__meta_kubernetes_pod_label_(.+)` in Istio's sample Prometheus addon (`samples/addons/prometheus.yaml`) does. If yours does not, select on `job` or `namespace`/`pod` instead.

---

## Golden Signal 1: Latency (Configuration Push Time)

**What it measures:** How long it takes for istiod to process a configuration change and send the updated xDS config to the affected proxies.

This is the single most important control plane metric. If push latency is high, your deployments, traffic shifts, and security policy changes all have a hidden delay.

**Key metrics:**

| Metric | Type | Description |
|--------|------|-------------|
| `pilot_xds_push_time` | Histogram | Time to generate and send **one xDS type to one proxy**, labeled by `type` (cds, lds, rds, eds, ...) |
| `pilot_proxy_convergence_time` | Histogram | Time from the config change (start of the push request) until istiod has finished **sending** every required type to a proxy. Recorded per proxy, at send time, not on ACK |
| `pilot_debounce_time` | Histogram | Time from the first change entering debounce until the merged push is queued (includes push context init) |
| `pilot_pushcontext_init_seconds` | Histogram | Time to rebuild istiod's global push context for a full push |
| `pilot_proxy_queue_time` | Histogram | Time a proxy waits in the push queue before a worker picks it up |

**How these metrics relate:**

```mermaid
graph LR
    A["Config Change<br/>Detected"] --> B["Debounce<br/>⏱ pilot_debounce_time"]
    B --> C["Queue Wait<br/>⏱ pilot_proxy_queue_time"]
    C --> D["Compute + Push<br/>⏱ pilot_xds_push_time"]
    A -.->|"Total"| D

    E["⏱ pilot_proxy_convergence_time"] -.-> A
    E -.-> D

    style A fill:#e3f2fd,stroke:#1565c0
    style B fill:#fff3e0,stroke:#e65100
    style C fill:#fff3e0,stroke:#e65100
    style D fill:#e8f5e9,stroke:#2e7d32
    style E fill:#eff6ff,stroke:#1d4ed8,stroke-width:2px,stroke-dasharray:5
```

**PromQL queries:**

```promql
# P99 xDS push time (per proxy, per xDS type)
histogram_quantile(0.99,
  sum(rate(pilot_xds_push_time_bucket[5m])) by (le)
)

# P99 convergence time (config change → istiod finished sending to the proxy)
histogram_quantile(0.99,
  sum(rate(pilot_proxy_convergence_time_bucket[5m])) by (le)
)

# Push queue wait time (indicates istiod is backlogged)
histogram_quantile(0.99,
  sum(rate(pilot_proxy_queue_time_bucket[5m])) by (le)
)

# Debounce time (how long istiod waits to batch changes)
histogram_quantile(0.50,
  sum(rate(pilot_debounce_time_bucket[5m])) by (le)
)
```

**What to alert on:**

```yaml
# Alert: xDS push time exceeds 10 seconds
- alert: SlowXDSPush
  expr: |
    histogram_quantile(0.99,
      sum(rate(pilot_xds_push_time_bucket[5m])) by (le)
    ) > 10
  for: 5m
  labels:
    severity: warning
  annotations:
    summary: "istiod xDS push P99 >10s — sidecars are receiving stale config"

# Alert: Convergence time exceeds 20 seconds.
# The highest finite bucket is 30s, so histogram_quantile can never return
# more than 30: a "> 30" threshold would never fire. Stay below the top bucket.
- alert: SlowConfigConvergence
  expr: |
    histogram_quantile(0.99,
      sum(rate(pilot_proxy_convergence_time_bucket[5m])) by (le)
    ) > 20
  for: 5m
  labels:
    severity: critical
  annotations:
    summary: "Config convergence P99 >20s — config changes are severely delayed"

# Alert: Push queue backlog
- alert: XDSPushQueueBacklog
  expr: |
    histogram_quantile(0.99,
      sum(rate(pilot_proxy_queue_time_bucket[5m])) by (le)
    ) > 5
  for: 5m
  labels:
    severity: warning
  annotations:
    summary: "istiod push queue backlogged — config updates are delayed"
```

**What healthy looks like:**

| Metric | Healthy | Degraded | Critical |
|--------|---------|----------|----------|
| P99 push time | < 2s | 2–10s | > 10s |
| P99 convergence | < 5s | 5–20s | > 20s |
| P99 queue time | < 1s | 1–5s | > 5s |

These thresholds are starting points from experience, not Istio-published targets. Tune them against your own baseline.

If push times are high, the likely causes are:
- Too many proxies for one istiod replica
- Too many Istio config objects (use `Sidecar` resources to reduce scope)
- Insufficient CPU/memory on istiod pods
- Frequent config changes causing push storms

---

## Golden Signal 2: Traffic (xDS Push Volume)

**What it measures:** How much configuration is being pushed and how many proxies istiod is managing.

**Key metrics:**

| Metric | Type | Description |
|--------|------|-------------|
| `pilot_xds_pushes` | Counter | xDS pushes, counted **once per proxy per type**. The `type` label covers `cds`, `lds`, `rds`, `eds`, ... and also `cds_senderr`, `lds_senderr`, `rds_senderr`, `eds_senderr` for failed sends |
| `pilot_xds` | Gauge | xDS clients connected **to this istiod replica**, labeled by proxy `version`: sidecars, gateways, waypoints, ztunnels, and proxyless gRPC clients alike |
| `pilot_services` | Gauge | Total services known to istiod |
| `pilot_virt_services` | Gauge | Total VirtualService objects |
| `pilot_xds_config_size_bytes` | Histogram | Size of xDS config pushed to each proxy |

**PromQL queries:**

```promql
# xDS pushes per second, by type (successful pushes only)
sum(rate(pilot_xds_pushes{type!~".*_senderr"}[5m])) by (type)

# Failed sends, by type
sum(rate(pilot_xds_pushes{type=~".*_senderr"}[5m])) by (type)

# Pushes per connected proxy per second (comparable across mesh sizes)
sum(rate(pilot_xds_pushes{type!~".*_senderr"}[5m])) / sum(pilot_xds)

# Number of connected xDS clients, mesh-wide (sum across istiod replicas)
sum(pilot_xds)

# Total services in the mesh
pilot_services

# Config size being pushed (helps identify bloated configs)
histogram_quantile(0.99,
  sum(rate(pilot_xds_config_size_bytes_bucket[5m])) by (le)
)

# Push rate trending (should be steady, spikes = config churn)
sum(rate(pilot_xds_pushes{type!~".*_senderr"}[5m]))
```

**What to alert on:**

```yaml
# Alert: Number of connected proxies dropped (mesh-wide).
# Sum across replicas: per-pod series disappear during istiod rollouts, and
# proxies rebalance between replicas, so a per-replica comparison pages falsely.
# The "> 50" guard avoids paging on tiny meshes.
- alert: ConnectedProxiesDrop
  expr: |
    sum(pilot_xds) < sum(pilot_xds offset 10m) * 0.8
    and sum(pilot_xds offset 10m) > 50
  for: 5m
  labels:
    severity: critical
  annotations:
    summary: "Connected proxy count dropped >20% — proxies may be disconnecting"

# Alert: Excessive push rate (config churn), normalized per connected proxy.
# A single endpoint change produces roughly one push per proxy, so a fixed
# absolute threshold means different things at 50 and 5,000 proxies.
# The threshold is illustrative: baseline it on your own mesh.
- alert: ExcessiveXDSPushRate
  expr: |
    sum(rate(pilot_xds_pushes{type!~".*_senderr"}[5m])) / sum(pilot_xds) > 1
  for: 10m
  labels:
    severity: warning
  annotations:
    summary: "istiod pushing >1 xDS update/sec per proxy — check for config flapping"

# Alert: istiod failing to send pushes
- alert: XDSPushSendErrors
  expr: |
    sum(rate(pilot_xds_pushes{type=~".*_senderr"}[5m])) > 0
  for: 10m
  labels:
    severity: warning
  annotations:
    summary: "istiod is failing to send xDS pushes to some proxies"
```

**What to watch for:**

- **Push rate spikes** correlate with config changes. Because `pilot_xds_pushes` counts one push per proxy per type, the absolute rate scales with mesh size: with 1,000 proxies, a single endpoint change produces on the order of 1,000 pushes. Watch the per-proxy rate, and look for sustained spikes that suggest config flapping or a runaway operator. Keep `*_senderr` out of the volume panel and alert on it separately.
- **Config size** growing over time indicates config bloat. Large configs increase push time and proxy memory. Use `Sidecar` resources to limit which services each proxy knows about.
- **Connected proxy count** (`sum(pilot_xds)`) counts every xDS client: sidecars, gateways, waypoints, ztunnels (one per node), and proxyless gRPC. It does *not* equal your pod count, especially in ambient mode, where hundreds of pods may sit behind one ztunnel per node. Compare it against an expectation per client type; `istioctl proxy-status` lists each connected client and its type. A sudden drop means clients are disconnecting: check for istiod restarts, network issues, or OOM kills.

---

## Golden Signal 3: Errors (Push Failures and Rejections)

**What it measures:** Configuration that fails to compile or gets rejected by sidecars. This is the most undermonitored control plane signal — and arguably the most critical.

**Why this matters:** When a proxy NACKs (rejects) an xDS update, it continues running with the **previous config**. This means your latest VirtualService or DestinationRule change **didn't take effect** on that proxy. But `kubectl apply` succeeded. There's no error in the Kubernetes events. The only way to know is through these metrics.

**Key metrics:**

| Metric | Type | Description |
|--------|------|-------------|
| `pilot_total_xds_rejects` | Counter | xDS responses rejected by proxies, labeled by `type`. **Use this for rates and alerts** |
| `pilot_xds_cds_reject` | Gauge | CDS rejections, labeled by `node` (proxy) and `err`. Kept for backward compatibility; use it to see *which* proxy rejected *what*, not for rates |
| `pilot_xds_lds_reject` | Gauge | Same, for LDS |
| `pilot_xds_eds_reject` | Gauge | Same, for EDS |
| `pilot_xds_rds_reject` | Gauge | Same, for RDS |
| `pilot_total_xds_internal_errors` | Counter | Internal errors in istiod's xDS server |
| `pilot_conflict_inbound_listener` | Gauge | Port conflicts in inbound listener configuration |
| `pilot_conflict_outbound_listener_tcp_over_current_tcp` | Gauge | Outbound TCP listener conflicts |
| `galley_validation_failed` | Counter | Config validation failures at admission time |

**PromQL queries:**

```promql
# Total xDS rejections per second
sum(rate(pilot_total_xds_rejects[5m]))

# Rejections per second, by xDS type
sum(rate(pilot_total_xds_rejects[5m])) by (type)

# Which proxies have rejected config, and with which error (table panel).
# These are gauges keyed by node and err: read them, don't rate() them.
pilot_xds_lds_reject > 0
pilot_xds_cds_reject > 0
pilot_xds_rds_reject > 0
pilot_xds_eds_reject > 0

# Internal errors in istiod (bugs or resource exhaustion)
sum(rate(pilot_total_xds_internal_errors[5m]))

# Listener conflicts (common cause of subtle routing bugs)
pilot_conflict_inbound_listener
pilot_conflict_outbound_listener_tcp_over_current_tcp

# Config validation failures at admission
sum(rate(galley_validation_failed[5m]))
```

**What to alert on:**

```yaml
# Alert: Any xDS rejections (proxy is refusing config)
- alert: XDSConfigRejected
  expr: |
    sum(rate(pilot_total_xds_rejects[5m])) > 0
  for: 5m
  labels:
    severity: critical
  annotations:
    summary: "Proxies are rejecting xDS config — check istiod logs for invalid configuration"

# Alert: istiod internal errors
- alert: IstiodInternalErrors
  expr: |
    sum(rate(pilot_total_xds_internal_errors[5m])) > 0
  for: 5m
  labels:
    severity: critical
  annotations:
    summary: "istiod is experiencing internal errors"

# Alert: Listener port conflicts
- alert: ListenerConflicts
  expr: pilot_conflict_inbound_listener > 0
  for: 1m
  labels:
    severity: warning
  annotations:
    summary: "Port conflicts detected — services may have overlapping ports"
```

**Debugging rejections:**

When you see xDS rejections, check the istiod logs for the NACK details. istiod logs a NACK as `ADS:<TYPE>: ACK ERROR <proxy> <code>:<message>` (the word "NACK" does not appear), so grep for `ACK ERROR`:

```bash
# Find which proxies are rejecting config (all istiod replicas, full log)
kubectl logs -n istio-system -l app=istiod --tail=-1 | grep "ACK ERROR"

# Check a specific proxy's sync status
istioctl proxy-status

# Output shows SYNCED vs NOT SENT vs STALE
# NAME             CDS    LDS    EDS    RDS    ECDS   ISTIOD
# pod-abc.default  SYNCED SYNCED SYNCED SYNCED        istiod-xyz
# pod-def.default  SYNCED STALE  SYNCED SYNCED        istiod-xyz
#                         ^^^^^
#                         This proxy has stale listener config
```

Common causes of rejections:
- **Duplicate listener ports** — two services claiming the same port
- **Invalid regex** in VirtualService match rules
- **Incompatible Envoy version** — istiod generating config that the proxy version doesn't understand
- **Resource limits** — config too large for the proxy to accept

---

## Golden Signal 4: Saturation (istiod Resource Pressure)

**What it measures:** How close istiod is to its operational limits.

**Key metrics:**

| Metric | Type | Description |
|--------|------|-------------|
| `container_cpu_usage_seconds_total` | Counter | istiod container CPU usage (cAdvisor; container name `discovery`) |
| `container_memory_working_set_bytes` | Gauge | istiod container working set: what the kernel compares against the memory limit for OOM kills (cAdvisor) |
| `go_memstats_alloc_bytes` | Gauge | Live Go heap only. Useful for leak hunting, not for OOM risk |
| `go_goroutines` | Gauge | Number of goroutines (proxy connection pressure) |
| `pilot_xds` | Gauge | Connected xDS clients per replica (one scaling dimension) |
| `citadel_server_csr_count` | Counter | Certificate signing requests |
| `citadel_server_success_cert_issuance_count` | Counter | Successful cert issuances |
| `citadel_server_csr_sign_err_count` | Counter | CSRs that failed at signing |

**PromQL queries:**

```promql
# istiod CPU usage as a fraction of the CPU request, per pod
# (cAdvisor + kube-state-metrics)
sum by (pod) (rate(container_cpu_usage_seconds_total{namespace="istio-system", container="discovery"}[5m]))
/
sum by (pod) (kube_pod_container_resource_requests{namespace="istio-system", container="discovery", resource="cpu"})

# istiod working set as a fraction of the memory limit, per pod
# (only meaningful if you set a memory limit; the chart sets none by default)
sum by (pod) (container_memory_working_set_bytes{namespace="istio-system", container="discovery"})
/
sum by (pod) (kube_pod_container_resource_limits{namespace="istio-system", container="discovery", resource="memory"})

# Live Go heap (MB), for leak hunting
go_memstats_alloc_bytes{app="istiod"} / 1024 / 1024

# Goroutine count (scales with connected proxies)
go_goroutines{app="istiod"}

# Certificate issuance rate
sum(rate(citadel_server_success_cert_issuance_count[5m]))

# CSR failures (certificate rotation problems)
sum(rate(citadel_server_csr_sign_err_count[5m]))
+ sum(rate(citadel_server_id_extraction_err_count[5m]))
+ sum(rate(citadel_server_csr_parsing_err_count[5m]))

# Ratio: connected xDS clients per healthy istiod replica (sizing metric).
# sum() first: pilot_xds carries per-pod and version labels that would
# never match the unlabeled right-hand side.
sum(pilot_xds) / count(up{app="istiod"} == 1)
```

**What to alert on:**

```yaml
# Alert: istiod CPU above 80% of its request
- alert: IstiodHighCPU
  expr: |
    sum by (pod) (rate(container_cpu_usage_seconds_total{namespace="istio-system", container="discovery"}[5m]))
    /
    sum by (pod) (kube_pod_container_resource_requests{namespace="istio-system", container="discovery", resource="cpu"})
    > 0.8
  for: 10m
  labels:
    severity: warning
  annotations:
    summary: "istiod {{ $labels.pod }} CPU >80% of request — consider scaling istiod replicas"

# Alert: istiod working set near its memory limit (OOM risk)
- alert: IstiodHighMemory
  expr: |
    sum by (pod) (container_memory_working_set_bytes{namespace="istio-system", container="discovery"})
    /
    sum by (pod) (kube_pod_container_resource_limits{namespace="istio-system", container="discovery", resource="memory"})
    > 0.85
  for: 10m
  labels:
    severity: warning
  annotations:
    summary: "istiod {{ $labels.pod }} working set >85% of memory limit — check for config bloat or proxy count"

# Alert: Certificate signing failures
- alert: CertSigningFailures
  expr: |
    sum(rate(citadel_server_csr_sign_err_count[5m]))
    + sum(rate(citadel_server_id_extraction_err_count[5m]))
    > 0
  for: 5m
  labels:
    severity: critical
  annotations:
    summary: "Certificate signing failures — mTLS certificate rotation may be broken"

# Alert: Many xDS clients per istiod replica (illustrative threshold;
# derive yours from convergence and queue time, see sizing below)
- alert: IstiodOverloaded
  expr: |
    sum(pilot_xds) / count(up{app="istiod"} == 1) > 1000
  for: 5m
  labels:
    severity: warning
  annotations:
    summary: "istiod managing >1000 xDS clients per replica — consider horizontal scaling"
```

A note on memory: istiod imports `automemlimit`, which sets `GOMEMLIMIT` to 90% of the container's cgroup memory limit, so the Go GC works harder as it approaches a limit. Without a limit (the chart default sets only requests), there is no OOM ceiling to measure against, and working set vs. *node* capacity is what matters.

**Sizing guidance:**

There is no reliable "proxies per replica" number. istiod's load depends on the number of services and config objects *in each proxy's scope*, multiplied by the rate of change (endpoint and config churn), at least as much as on the raw proxy count. Istio's own [performance and scalability page](https://istio.io/latest/docs/ops/deployment/performance-and-scalability/) says istiod's CPU and memory "scale with the amount of configurations and possible system states" and does not publish a per-proxy sizing table.

The table below is **illustrative only**: a starting point for a mesh with moderate churn and `Sidecar` scoping in place, not a sourced recommendation.

| Cluster Size (illustrative) | istiod Replicas | CPU (per replica) | Memory (per replica) |
|-------------|----------------|-------------------|---------------------|
| < 500 proxies | 1–2 | 1 core | 1 GB |
| 500–1500 proxies | 2–3 | 2 cores | 2 GB |
| 1500–5000 proxies | 3–5 | 4 cores | 4 GB |
| 5000+ proxies | 5+ | 4+ cores | 8+ GB |

Base the actual scaling decision on the signals that measure the outcome: `pilot_proxy_convergence_time` and `pilot_proxy_queue_time`. If those stay healthy, you are sized correctly, whatever the proxy count.

**Tips for reducing istiod load:**
- Use `Sidecar` resources to scope which services each proxy sees — this is the single biggest lever
- Reduce unnecessary config objects (delete unused VirtualServices, DestinationRules)
- Increase the debounce period (`PILOT_DEBOUNCE_AFTER` and `PILOT_DEBOUNCE_MAX`) to batch more changes per push
- Use `discoverySelectors` in the mesh config to limit which namespaces istiod watches

---

## Certificate Health: The Hidden Control Plane Dependency

istiod's built-in CA (formerly Citadel) manages mTLS certificates for every sidecar in the mesh. Certificate rotation failures are silent and devastating — when a certificate expires, all mTLS connections to that pod fail with TLS handshake errors.

**Key metrics for certificate health:**

| Metric | Type | Description |
|--------|------|-------------|
| `citadel_server_csr_count` | Counter | Total CSR requests received |
| `citadel_server_success_cert_issuance_count` | Counter | Successful certificate issuances |
| `citadel_server_csr_parsing_err_count` | Counter | Malformed CSRs |
| `citadel_server_id_extraction_err_count` | Counter | CSRs where the caller's identity could not be extracted |
| `citadel_server_csr_sign_err_count` | Counter | CSRs that failed at signing |
| `citadel_server_authentication_failure_count` | Counter | Authentication failures during CSR |
| `citadel_server_root_cert_expiry_timestamp` | Gauge | Root CA expiry (Unix timestamp) |
| `citadel_server_cert_chain_expiry_timestamp` | Gauge | Expiry of istiod's CA signing cert chain (Unix timestamp); with plugged-in `cacerts`, this is the intermediate |

**PromQL queries:**

```promql
# Certificate issuance success rate
sum(rate(citadel_server_success_cert_issuance_count[5m]))
/
sum(rate(citadel_server_csr_count[5m]))

# Time until root CA expires (days)
(citadel_server_root_cert_expiry_timestamp - time()) / 86400

# Time until the CA signing chain (intermediate, with cacerts) expires (days)
(citadel_server_cert_chain_expiry_timestamp - time()) / 86400

# CSR failures
sum(rate(citadel_server_csr_sign_err_count[5m]))
+ sum(rate(citadel_server_id_extraction_err_count[5m]))
+ sum(rate(citadel_server_csr_parsing_err_count[5m]))
+ sum(rate(citadel_server_authentication_failure_count[5m]))
```

**What to alert on:**

```yaml
# Alert: Root CA expires within 30 days
- alert: RootCAExpiringSoon
  expr: |
    (citadel_server_root_cert_expiry_timestamp - time()) / 86400 < 30
  for: 1h
  labels:
    severity: critical
  annotations:
    summary: "Istio root CA expires in {{ $value | humanize }} days — rotate immediately"

# Alert: CA signing chain (intermediate) expires within 30 days.
# With plugged-in cacerts, the intermediate usually expires long before the root.
- alert: CACertChainExpiringSoon
  expr: |
    (citadel_server_cert_chain_expiry_timestamp - time()) / 86400 < 30
  for: 1h
  labels:
    severity: critical
  annotations:
    summary: "istiod CA signing cert expires in {{ $value | humanize }} days — rotate cacerts"

# Alert: Certificate issuance failures
- alert: CertIssuanceFailures
  expr: |
    sum(rate(citadel_server_csr_sign_err_count[5m]))
    + sum(rate(citadel_server_id_extraction_err_count[5m]))
    + sum(rate(citadel_server_csr_parsing_err_count[5m]))
    + sum(rate(citadel_server_authentication_failure_count[5m]))
    > 0
  for: 5m
  labels:
    severity: critical
  annotations:
    summary: "Certificate issuance failures — pods may lose mTLS connectivity"
```

Root CA expiry is a **ticking time bomb** in every Istio installation. The default self-signed root CA is valid for 10 years. With plugged-in `cacerts` (an intermediate signed by your own root), the most likely outage is the *intermediate* expiring, which the root-only alert misses; that's what `CACertChainExpiringSoon` covers.

---

## Control Plane Summary Dashboard

| Panel | Query | Purpose |
|-------|-------|---------|
| Connected xDS Clients | `sum(pilot_xds)` | How many proxies (all types) istiod is managing |
| Push Rate | `sum(rate(pilot_xds_pushes{type!~".*_senderr"}[5m])) by (type)` | Config churn indicator |
| Push Send Errors | `sum(rate(pilot_xds_pushes{type=~".*_senderr"}[5m])) by (type)` | Failed sends |
| P99 Push Time | `histogram_quantile(0.99, sum(rate(pilot_xds_push_time_bucket[5m])) by (le))` | Config delivery speed |
| P99 Convergence Time | `histogram_quantile(0.99, sum(rate(pilot_proxy_convergence_time_bucket[5m])) by (le))` | End-to-end config propagation |
| xDS Rejections | `sum(rate(pilot_total_xds_rejects[5m])) by (type)` | Config that proxies refused |
| Listener Conflicts | `pilot_conflict_inbound_listener` | Misconfiguration indicator |
| istiod CPU | `sum by (pod) (rate(container_cpu_usage_seconds_total{namespace="istio-system", container="discovery"}[5m]))` | Resource saturation (compare to request) |
| istiod Memory | `sum by (pod) (container_memory_working_set_bytes{namespace="istio-system", container="discovery"})` | Resource saturation (compare to limit) |
| Cert Issuance Rate | `sum(rate(citadel_server_success_cert_issuance_count[5m]))` | CA health |
| Root CA Expiry | `(citadel_server_root_cert_expiry_timestamp - time()) / 86400` | Days until root CA expires |
| CA Chain Expiry | `(citadel_server_cert_chain_expiry_timestamp - time()) / 86400` | Days until the signing (intermediate) cert expires |
| Goroutines | `go_goroutines{app="istiod"}` | Connection pressure |

---

## The Alert Priority Hierarchy

Combining both data plane and control plane alerts, here's the priority order:

```mermaid
graph TD
    subgraph P1["Page Immediately (P1)"]
        A1["xDS rejections > 0"]
        A2["istiod internal errors"]
        A3["Certificate signing failures"]
        A4["Root or intermediate CA expiring < 30 days"]
        A5["Connected proxies dropped > 20%"]
        A6["5xx error rate > 5%"]
        A7["TLS handshake failures"]
    end

    subgraph P2["Urgent — Fix Within 1 Hour (P2)"]
        B1["P99 latency > 500ms"]
        B2["5xx error rate > 1%"]
        B3["gRPC error rate > 5%"]
        B4["xDS push time > 10s"]
        B5["Config convergence > 20s"]
        B6["Circuit breaker tripping"]
    end

    subgraph P3["Warning — Investigate (P3)"]
        C1["istiod CPU > 80% of request"]
        C2["istiod memory > 85% of limit"]
        C3["Envoy memory > 200MB"]
        C4["Traffic drop > 50% vs last week"]
        C5["> 1000 xDS clients per istiod"]
        C6["Excessive xDS push rate"]
        C7["Listener port conflicts"]
    end

    style P1 fill:#ffebee,stroke:#c62828,stroke-width:2px
    style P2 fill:#fff3e0,stroke:#e65100,stroke-width:2px
    style P3 fill:#fffde7,stroke:#f9a825,stroke-width:2px
```

---

## Common Pitfalls

### 1. Not Monitoring xDS Rejections

This is the #1 control plane blind spot. A NACK from a proxy means your config change **didn't take effect**, but nothing in your CI/CD pipeline will tell you. You must alert on `pilot_total_xds_rejects`.

### 2. Ignoring Push Latency

If istiod takes 30 seconds to push config, your blue-green deployments, canary rollouts, and security policy changes all have a 30-second delay. This is invisible without `pilot_xds_push_time`.

### 3. Not Tracking Certificate Expiry

The root CA expiry is a ticking time bomb. When it expires, **all mTLS in the mesh breaks simultaneously**. Alert on `citadel_server_root_cert_expiry_timestamp`, and on `citadel_server_cert_chain_expiry_timestamp` if you plug in an intermediate.

### 4. Scaling istiod Reactively

By the time istiod shows high CPU or memory, push latency is already degraded. Watch `pilot_proxy_queue_time` and `pilot_proxy_convergence_time` trends, together with `sum(pilot_xds)` (connected clients of every type) and churn, as **leading indicators**, and scale istiod before it gets overloaded.

### 5. Config Bloat

Every VirtualService, DestinationRule, and ServiceEntry contributes to the config that istiod computes and pushes to every proxy. In large clusters, unused config objects accumulate and slow down pushes. Regularly audit with:

```bash
# Count config objects
kubectl get virtualservices --all-namespaces --no-headers | wc -l
kubectl get destinationrules --all-namespaces --no-headers | wc -l
kubectl get serviceentries --all-namespaces --no-headers | wc -l
kubectl get envoyfilters --all-namespaces --no-headers | wc -l
```

---

## Conclusion

The control plane is the foundation that everything else depends on. If istiod is healthy — pushing config fast, no rejections, certificates rotating cleanly — the data plane takes care of itself. If istiod is struggling, every service in the mesh feels the pain.

The key metrics to start with:
1. **`pilot_xds_push_time`** — are config changes reaching proxies quickly?
2. **`pilot_total_xds_rejects`** — are proxies actually accepting the config?
3. **`sum(pilot_xds)`** — how many xDS clients are connected?
4. **`citadel_server_root_cert_expiry_timestamp`** — when does the CA expire?

Get these four into a dashboard and set up alerts. Everything else is refinement.

---

*Related posts:*
- *[Part 1: Golden Signals for the Data Plane — HTTP, TLS, and gRPC](/blog/istio-observability-data-plane/)*
- *[Envoy Config Dump Explained](/blog/envoy-config-dump-explained/)*
- *[mTLS Debugging Guide](/blog/mtls-debugging-guide/)*
- *[Local istiod Development Guide](/blog/istiod-local-development-guide/)*
