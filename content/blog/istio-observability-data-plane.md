---
title: "Istio Observability Series (1/2): Golden Signals for the Data Plane — HTTP, TLS, and gRPC"
date: 2026-03-25
draft: false
tags: ["istio", "envoy", "observability", "prometheus", "grafana", "metrics"]
categories: ["observability"]
author: "Service Mesh Blog"
description: "Part 1 of our observability series. The golden signals you should monitor for Istio's data plane — broken down by HTTP, TLS, and gRPC protocols. Specific Prometheus metrics, PromQL queries, and production alert rules."
ShowToc: true
TocOpen: false
---

> *This is **Part 1 of 2** in the Istio Observability series. This post covers the **data plane** (Envoy sidecars). [Part 2 covers the **control plane** (istiod)](/blog/istio-observability-control-plane/).*

---

## Why Golden Signals for the Data Plane?

Google's SRE book defined the **four golden signals** — latency, traffic, errors, and saturation — as the minimum set of metrics you need to understand the health of any system.

In Istio's data plane, every request between services passes through Envoy sidecars that emit rich telemetry. But the signals aren't one-size-fits-all — **different protocols expose different dimensions**:

- **HTTP** gives you status codes, request duration, and body sizes
- **TLS** gives you handshake metrics, certificate errors, and session reuse
- **gRPC** has its own status code system that hides behind HTTP 200, plus streaming semantics that break traditional RPS metrics

This post breaks down all four golden signals for each protocol, with the exact Prometheus metrics, PromQL queries, and alert rules you need for production.

---

## Prerequisite: Enable Envoy Cluster and TLS Stats

There are two families of data plane metrics in this post:

- **Istio standard metrics** (`istio_requests_total`, `istio_request_duration_milliseconds`, `istio_tcp_*`, ...). These are emitted by default.
- **Raw Envoy stats** (`envoy_cluster_*`, `envoy_listener_*`). Most of these are **not** emitted by default. To keep cardinality down, Istio's bootstrap `stats_matcher` only includes the `cluster_manager`, `listener_manager`, `server`, `cluster.xds-grpc`, and `wasm` prefixes, plus a few suffixes (see `pkg/bootstrap/config.go`). Per-cluster stats such as `upstream_rq_time`, `upstream_cx_overflow`, `upstream_rq_pending_*`, and `ssl.*`, and per-listener `ssl.*` stats, are filtered out. Panels built on them stay empty, and alerts on them never fire.

Every query below that uses an `envoy_cluster_*` or `envoy_listener_*` stat (other than `envoy_server_*`) is marked **(needs stats inclusion)**. To enable them, add targeted inclusion patterns with `proxyStatsMatcher`, either for selected workloads through the pod annotation:

```yaml
# Pod template annotation: only for the workloads you want to observe this deeply
metadata:
  annotations:
    proxy.istio.io/config: |
      proxyStatsMatcher:
        inclusionRegexps:
        - "cluster\\.outbound\\|.*\\.upstream_(cx|rq)_.*"
        - "cluster\\.outbound\\|.*\\.ssl\\..*"
        - "cluster\\.outbound\\|.*\\.http2\\.pending_send_bytes"
        - "listener\\..*\\.ssl\\..*"
```

or mesh-wide through `meshConfig.defaultConfig.proxyStatsMatcher` (same fields). The annotation is read when the proxy starts, so restart the pods after adding it.

> **Cardinality warning:** per-cluster stats are multiplied by every outbound cluster (each service × port × subset) in every proxy. Enabling `upstream_*` mesh-wide on a large mesh can add millions of series. Prefer the annotation on the workloads you care about, keep the regexps narrow, and use `Sidecar` resources to cut the number of clusters each proxy has.

### A Note on Ambient Mode

The queries below assume sidecars. In **ambient** mode:

- **ztunnel** emits only L4 metrics: `istio_tcp_connections_opened_total`, `istio_tcp_connections_closed_total`, `istio_tcp_sent_bytes_total`, `istio_tcp_received_bytes_total`. There are no `istio_requests_total` series from ztunnel.
- **L7 metrics** (`istio_requests_total`, `istio_request_duration_milliseconds`, ...) come only from **waypoints**, and are reported with `reporter="waypoint"`.

So every `reporter="destination"` L7 query in this post returns nothing for ambient workloads. For services behind a waypoint, use `reporter="waypoint"`. For ambient workloads without a waypoint, you only have L4 signals, for example:

```promql
# L7 request rate for an ambient service behind a waypoint
sum(rate(istio_requests_total{
  reporter="waypoint",
  destination_service_name="my-service"
}[5m]))

# L4 connection rate for an ambient service without a waypoint (from ztunnel)
sum(rate(istio_tcp_connections_opened_total{
  reporter="destination",
  destination_service_name="my-service"
}[5m]))
```

---

## HTTP Protocol

HTTP traffic is the most common in a service mesh. Envoy emits detailed L7 metrics for every HTTP request/response.

### Golden Signal 1: Latency

**What it measures:** How long it takes for the upstream service to respond to an HTTP request, as observed by the sidecar.

**Key metrics:**

| Metric | Type | Description |
|--------|------|-------------|
| `istio_request_duration_milliseconds` | Histogram | Request duration from the Envoy sidecar's perspective |
| `envoy_cluster_upstream_rq_time` | Histogram | Upstream request time in milliseconds, per cluster **(needs stats inclusion)** |

**PromQL queries:**

```promql
# P50 latency for a specific service (server-side, inbound)
histogram_quantile(0.50,
  sum(rate(istio_request_duration_milliseconds_bucket{
    reporter="destination",
    destination_service_name="my-service",
    request_protocol="http"
  }[5m])) by (le)
)

# P99 latency (the tail that catches slowdowns)
histogram_quantile(0.99,
  sum(rate(istio_request_duration_milliseconds_bucket{
    reporter="destination",
    destination_service_name="my-service",
    request_protocol="http"
  }[5m])) by (le)
)

# P99 latency broken down by source → destination
histogram_quantile(0.99,
  sum(rate(istio_request_duration_milliseconds_bucket{
    reporter="destination",
    request_protocol="http"
  }[5m])) by (le, source_workload, destination_workload)
)
```

**What to alert on:**

```yaml
# Alert: P99 latency exceeds 500ms for 5 minutes
- alert: HighP99Latency
  expr: |
    histogram_quantile(0.99,
      sum(rate(istio_request_duration_milliseconds_bucket{
        reporter="destination",
        request_protocol="http"
      }[5m])) by (le, destination_service_name)
    ) > 500
  for: 5m
  labels:
    severity: warning
  annotations:
    summary: "High P99 latency on {{ $labels.destination_service_name }}"
```

**Important nuance:** Istio reports latency from **two perspectives**:
- `reporter="source"` — measured by the **client-side** sidecar (includes the client sidecar's own processing, the network, the server sidecar, and the server)
- `reporter="destination"` — measured by the **server-side** sidecar (mostly server processing time)

The gap between the two is a **rough indicator** of time spent outside the server: network, the client sidecar's own processing, and connection setup. Treat it with care: the difference of two p99s is not the p99 of the network time, and because sidecars pool mTLS connections, the handshake cost is amortized across many requests, so the gap is mostly *not* mTLS handshake overhead. To see handshake cost directly, look at handshake rates and connection churn (see the TLS section).

---

### Golden Signal 2: Traffic (Throughput)

**What it measures:** The volume of HTTP requests flowing through the mesh.

**Key metrics:**

| Metric | Type | Description |
|--------|------|-------------|
| `istio_requests_total` | Counter | Total count of requests, labeled by source, destination, response code, method |
| `istio_request_bytes` | Histogram | Request body size in bytes |
| `istio_response_bytes` | Histogram | Response body size in bytes |

**PromQL queries:**

```promql
# Requests per second to a service
sum(rate(istio_requests_total{
  reporter="destination",
  destination_service_name="my-service",
  request_protocol="http"
}[5m]))

# RPS broken down by HTTP method
sum(rate(istio_requests_total{
  reporter="destination",
  destination_service_name="my-service",
  request_protocol="http"
}[5m])) by (request_method)

# Bandwidth: bytes/sec received by a service
sum(rate(istio_request_bytes_sum{
  reporter="destination",
  destination_service_name="my-service"
}[5m]))

# Top 10 busiest service-to-service edges
topk(10,
  sum(rate(istio_requests_total{reporter="source"}[5m]))
    by (source_workload, destination_workload)
)
```

**What to alert on:**

```yaml
# Alert: Traffic drop > 50% compared to same time last week.
# Aggregate by destination_service_name on both sides so the label survives
# for the annotation, and require meaningful traffic last week (> 1 rps here)
# so quiet periods don't divide by near-zero and flap.
- alert: TrafficDrop
  expr: |
    (
      sum by (destination_service_name) (rate(istio_requests_total{
        reporter="destination"
      }[5m]))
      /
      sum by (destination_service_name) (rate(istio_requests_total{
        reporter="destination"
      }[5m] offset 7d))
    ) < 0.5
    and
    sum by (destination_service_name) (rate(istio_requests_total{
      reporter="destination"
    }[5m] offset 7d)) > 1
  for: 10m
  labels:
    severity: critical
  annotations:
    summary: "Traffic to {{ $labels.destination_service_name }} dropped >50% vs last week"
```

---

### Golden Signal 3: Errors

**What it measures:** The rate of failed HTTP requests — 4xx client errors and 5xx server errors.

**Key metrics:**

| Metric | Type | Description |
|--------|------|-------------|
| `istio_requests_total` | Counter | Labeled with `response_code` (200, 404, 500, etc.) and `response_flags` |
| `envoy_cluster_upstream_rq_xx` | Counter | Aggregated by response class (2xx, 4xx, 5xx) **(needs stats inclusion)** |

**PromQL queries:**

```promql
# Error rate (5xx only) as a percentage
sum(rate(istio_requests_total{
  reporter="destination",
  destination_service_name="my-service",
  response_code=~"5.*",
  request_protocol="http"
}[5m]))
/
sum(rate(istio_requests_total{
  reporter="destination",
  destination_service_name="my-service",
  request_protocol="http"
}[5m])) * 100

# Error rate broken down by response code
sum(rate(istio_requests_total{
  reporter="destination",
  destination_service_name="my-service",
  response_code=~"[45].*"
}[5m])) by (response_code)

# Errors caused by Envoy itself (not the upstream)
# response_flags tells you WHY a request failed
sum(rate(istio_requests_total{
  reporter="destination",
  destination_service_name="my-service",
  response_flags!=""
}[5m])) by (response_flags)
```

**Envoy response flags you should know:**

| Flag | Meaning | Indicates |
|------|---------|-----------|
| `UH` | No healthy upstream | All endpoints are unhealthy |
| `UF` | Upstream connection failure | TCP connect failed, **or the upstream TLS handshake failed** (the link to the TLS section below) |
| `UT` | Upstream request timeout | Request exceeded timeout |
| `UC` | Upstream connection termination | Connection reset mid-request |
| `NR` | No route configured | Missing VirtualService or routing rule |
| `URX` | Upstream retry limit exceeded | All retries exhausted |
| `DC` | Downstream connection termination | Client disconnected |
| `RL` | Rate limited | Local or global rate limit hit |

**What to alert on:**

```yaml
# Alert: 5xx error rate exceeds 1% for 5 minutes
- alert: HighErrorRate
  expr: |
    (
      sum(rate(istio_requests_total{
        reporter="destination",
        response_code=~"5.*",
        request_protocol="http"
      }[5m])) by (destination_service_name)
      /
      sum(rate(istio_requests_total{
        reporter="destination",
        request_protocol="http"
      }[5m])) by (destination_service_name)
    ) > 0.01
  for: 5m
  labels:
    severity: critical
  annotations:
    summary: "5xx error rate >1% on {{ $labels.destination_service_name }}"
```

---

### Golden Signal 4: Saturation

**What it measures:** How close the data plane is to its resource limits.

**Key metrics:**

| Metric | Type | Description |
|--------|------|-------------|
| `envoy_cluster_upstream_cx_active` | Gauge | Active connections to upstream **(needs stats inclusion)** |
| `envoy_cluster_upstream_cx_overflow` | Counter | Connection circuit breaker overflowed **(needs stats inclusion)** |
| `envoy_cluster_upstream_rq_pending_active` | Gauge | Requests waiting for a connection **(needs stats inclusion)** |
| `envoy_cluster_upstream_rq_pending_overflow` | Counter | Requests failed by the pending-request or (mainly HTTP/2) request circuit breaker **(needs stats inclusion)** |
| `envoy_cluster_upstream_rq_retry_overflow` | Counter | Retries skipped due to the retry circuit breaker or retry budget **(needs stats inclusion)** |
| `envoy_server_memory_allocated` | Gauge | Envoy process memory usage (emitted by default) |
| `envoy_server_concurrency` | Gauge | Number of worker threads (emitted by default) |

Each overflow counter maps to a `DestinationRule` `trafficPolicy.connectionPool` field:

| Envoy counter | Envoy circuit breaker | DestinationRule field | Typically trips for |
|---------------|-----------------------|-----------------------|---------------------|
| `upstream_cx_overflow` | `max_connections` | `tcp.maxConnections` | HTTP/1.1 and TCP |
| `upstream_rq_pending_overflow` | `max_pending_requests` | `http.http1MaxPendingRequests` | HTTP/1.1 requests queued for a connection |
| `upstream_rq_pending_overflow` | `max_requests` | `http.http2MaxRequests` | HTTP/2 and gRPC (concurrent requests) |
| `upstream_rq_retry_overflow` | `max_retries` | `http.maxRetries` | Retry storms |

For HTTP/2 and gRPC, requests are multiplexed over few connections, so `upstream_cx_overflow` rarely moves; the request-level counters are the ones that trip.

**PromQL queries:**

```promql
# All queries in this block need stats inclusion (see Prerequisite)

# Connection pool utilization per cluster
envoy_cluster_upstream_cx_active{
  cluster_name="outbound|8080||my-service.default.svc.cluster.local"
}

# Circuit breaker trips: connection, request/pending, and retry overflows
sum(rate(envoy_cluster_upstream_cx_overflow{
  cluster_name=~"outbound.*my-service.*"
}[5m]))
sum(rate(envoy_cluster_upstream_rq_pending_overflow{
  cluster_name=~"outbound.*my-service.*"
}[5m]))
sum(rate(envoy_cluster_upstream_rq_retry_overflow{
  cluster_name=~"outbound.*my-service.*"
}[5m]))

# Pending request queue depth (requests waiting for a connection)
envoy_cluster_upstream_rq_pending_active{
  cluster_name=~"outbound.*my-service.*"
}

# Envoy memory usage per pod (emitted by default)
envoy_server_memory_allocated / 1024 / 1024  # in MB
```

**What to alert on:**

```yaml
# Alert: Circuit breaker is tripping (connection, request, or retry overflow)
# Needs stats inclusion (see Prerequisite)
- alert: CircuitBreakerTripping
  expr: |
    sum by (pod, cluster_name) (
      rate(envoy_cluster_upstream_cx_overflow[5m])
      + rate(envoy_cluster_upstream_rq_pending_overflow[5m])
      + rate(envoy_cluster_upstream_rq_retry_overflow[5m])
    ) > 0
  for: 2m
  labels:
    severity: warning
  annotations:
    summary: "Circuit breaker overflow on {{ $labels.pod }} for {{ $labels.cluster_name }}"

# Alert: Envoy memory usage exceeds 200MB
- alert: EnvoyHighMemory
  expr: envoy_server_memory_allocated > 200 * 1024 * 1024
  for: 10m
  labels:
    severity: warning
```

---

## HTTPS / TLS Protocol

When traffic is encrypted (either mTLS between sidecars or TLS origination to external services), additional metrics become critical. TLS failures are one of the most common issues in a service mesh, and without the right signals they are invisible.

### Golden Signal 1: Latency

TLS adds handshake overhead on top of HTTP latency. Envoy does not publish a handshake *duration* histogram: all of its TLS stats are counters. So you measure handshake cost indirectly, through how *often* handshakes happen.

**Key metrics:**

| Metric | Type | Description |
|--------|------|-------------|
| `istio_request_duration_milliseconds` | Histogram | Same as HTTP — includes TLS termination time |
| `envoy_cluster_ssl_handshake` | Counter | Successful TLS handshakes to upstream **(needs stats inclusion)** |
| `envoy_listener_ssl_handshake` | Counter | Successful TLS handshakes on inbound listeners **(needs stats inclusion)** |

**PromQL queries:**

```promql
# Rough indicator only: gap between client-side and server-side p99.
# This is NOT the p99 of network or handshake time (see the HTTP latency
# nuance above); use it to spot trends, not to measure mTLS cost.
histogram_quantile(0.99,
  sum(rate(istio_request_duration_milliseconds_bucket{
    reporter="source",
    destination_service_name="my-service"
  }[5m])) by (le)
)
-
histogram_quantile(0.99,
  sum(rate(istio_request_duration_milliseconds_bucket{
    reporter="destination",
    destination_service_name="my-service"
  }[5m])) by (le)
)
```

**What to watch for:** A source-destination gap that grows over time, *together with* a rising handshake rate or falling requests-per-connection (next section), points to connection churn: each new connection pays a full handshake. A stable gap with a low handshake rate is mostly client-side processing and network, not TLS. There is no universal threshold; baseline your own services.

---

### Golden Signal 2: Traffic

TLS traffic volume is best tracked through connection-level metrics since TLS operates at the connection layer.

**Key metrics:**

| Metric | Type | Description |
|--------|------|-------------|
| `envoy_cluster_ssl_handshake` | Counter | Successful TLS handshakes to upstream **(needs stats inclusion)** |
| `envoy_cluster_upstream_cx_total` | Counter | Total upstream connections (TLS and non-TLS) **(needs stats inclusion)** |
| `envoy_cluster_upstream_rq_total` | Counter | Total upstream requests **(needs stats inclusion)** |

**PromQL queries:**

```promql
# All queries in this block need stats inclusion (see Prerequisite)

# New TLS handshakes per second (high rate = poor connection reuse)
sum(rate(envoy_cluster_ssl_handshake[5m])) by (pod)

# Connection reuse: requests per upstream connection, per cluster.
# Both sides are Envoy cluster stats with the same labels, so they match.
# Low values mean many short-lived connections, each paying a handshake.
sum by (pod, cluster_name) (rate(envoy_cluster_upstream_rq_total[5m]))
/
sum by (pod, cluster_name) (rate(envoy_cluster_upstream_cx_total[5m]))
```

---

### Golden Signal 3: Errors

TLS errors are distinct from HTTP errors — they happen **before** any HTTP exchange occurs.

**Key metrics:**

All `envoy_*_ssl_*` stats below **need stats inclusion** (see Prerequisite).

| Metric | Type | Description |
|--------|------|-------------|
| `envoy_cluster_ssl_connection_error` | Counter | Outbound TLS connection errors, **not including** failed certificate verifications |
| `envoy_listener_ssl_connection_error` | Counter | Inbound TLS connection errors, not including failed certificate verifications |
| `envoy_cluster_ssl_fail_verify_error` | Counter | Peer certificate failed CA verification (outbound) |
| `envoy_cluster_ssl_fail_verify_san` | Counter | SAN verification failures (certificate doesn't match expected identity) |
| `envoy_cluster_ssl_fail_verify_cert_hash` | Counter | Certificate pinning (hash) mismatch |
| `envoy_listener_ssl_fail_verify_no_cert` | Counter | Inbound: client didn't present a certificate when one was required (mTLS enforcement). On the client (cluster) side this is effectively unused, since servers always present a certificate |
| `envoy_listener_ssl_fail_verify_error` | Counter | Inbound: client certificate failed CA verification |
| `istio_requests_total{response_flags="UF"}` | Counter | Upstream connection failures, including upstream TLS handshake failures (emitted by default) |

**PromQL queries:**

```promql
# TLS failure rate, outbound: connection errors PLUS certificate verification
# failures (connection_error alone excludes the fail_verify_* cases)
sum by (pod) (
  rate(envoy_cluster_ssl_connection_error[5m])
  + rate(envoy_cluster_ssl_fail_verify_error[5m])
  + rate(envoy_cluster_ssl_fail_verify_san[5m])
  + rate(envoy_cluster_ssl_fail_verify_cert_hash[5m])
)

# SAN verification failures (wrong identity / cert mismatch)
sum(rate(envoy_cluster_ssl_fail_verify_san[5m])) by (pod)

# Requests failing due to upstream connection failure (often TLS)
sum(rate(istio_requests_total{
  response_flags="UF",
  reporter="source"
}[5m])) by (source_workload, destination_workload)

# No-cert failures (client didn't present an mTLS cert): server/listener side
sum(rate(envoy_listener_ssl_fail_verify_no_cert[5m])) by (pod)
```

**What to alert on:**

```yaml
# Alert: outbound TLS failure ratio > 1%, covering connection errors and
# certificate verification failures, with a minimum-volume guard so a single
# error on a quiet pod doesn't page. Needs stats inclusion (see Prerequisite).
- alert: TLSHandshakeFailures
  expr: |
    (
      sum by (pod) (
        rate(envoy_cluster_ssl_connection_error[5m])
        + rate(envoy_cluster_ssl_fail_verify_error[5m])
        + rate(envoy_cluster_ssl_fail_verify_san[5m])
        + rate(envoy_cluster_ssl_fail_verify_cert_hash[5m])
      )
      /
      sum by (pod) (rate(envoy_cluster_upstream_cx_total[5m]))
    ) > 0.01
    and
    sum by (pod) (rate(envoy_cluster_upstream_cx_total[5m])) > 0.1
  for: 5m
  labels:
    severity: critical
  annotations:
    summary: "TLS handshake failures on {{ $labels.pod }}"

# Alert: SAN verification failures (certificate identity mismatch)
- alert: TLSSANVerificationFailure
  expr: |
    sum(rate(envoy_cluster_ssl_fail_verify_san[5m])) by (pod) > 0
  for: 2m
  labels:
    severity: critical
  annotations:
    summary: "TLS SAN verification failing on {{ $labels.pod }} — check certificate identities"
```

---

### Golden Signal 4: Saturation

TLS-specific saturation relates to connection overhead: how many handshakes are full handshakes versus cheaper session resumptions.

**Key metrics:**

| Metric | Type | Description |
|--------|------|-------------|
| `envoy_cluster_ssl_session_reused` | Counter | Successful TLS session resumptions (outbound) **(needs stats inclusion)** |
| `envoy_cluster_ssl_handshake` | Counter | Successful TLS handshakes, resumed or full (outbound) **(needs stats inclusion)** |

**PromQL queries:**

```promql
# TLS session resumption ratio (higher = fewer full handshakes)
# Needs stats inclusion (see Prerequisite)
sum(rate(envoy_cluster_ssl_session_reused[5m])) by (pod)
/
sum(rate(envoy_cluster_ssl_handshake[5m])) by (pod)
```

For pooled sidecar-to-sidecar mTLS, the requests-per-connection ratio from Golden Signal 2 usually matters more than resumption: a long-lived pooled connection avoids handshakes altogether.

---

## gRPC Protocol

gRPC uses HTTP/2 under the hood, so it shares many HTTP metrics. But gRPC has its own status code system and streaming semantics that require dedicated signals.

### Golden Signal 1: Latency

**Key metrics:**

| Metric | Type | Description |
|--------|------|-------------|
| `istio_request_duration_milliseconds` | Histogram | Same metric, filtered by `request_protocol="grpc"` |

Envoy's per-method gRPC stats (`envoy_cluster_grpc_*`) come only from Envoy's `grpc_stats` HTTP filter, which Istio does not configure. You'd have to add it with an `EnvoyFilter` yourself; this post sticks to what Istio emits.

**PromQL queries:**

```promql
# P99 latency for gRPC services
histogram_quantile(0.99,
  sum(rate(istio_request_duration_milliseconds_bucket{
    reporter="destination",
    destination_service_name="my-grpc-service",
    request_protocol="grpc"
  }[5m])) by (le)
)

```

**Per-method latency:** Istio's standard metrics have **no method or path label**, so a query `by (request_path)` returns nothing out of the box. You have two options:

1. **Tracing** (recommended): per-method latency is exactly what spans are for, without any metric cardinality cost.
2. **Add a bounded label with the Telemetry API**, scoped to gRPC workloads only. For gRPC, the URL path is `/package.Service/Method`, a bounded set:

```yaml
apiVersion: telemetry.istio.io/v1
kind: Telemetry
metadata:
  name: grpc-method-label
  namespace: my-grpc-namespace
spec:
  # Only the gRPC servers: never apply this to HTTP services, where paths
  # contain IDs and the label cardinality is unbounded.
  selector:
    matchLabels:
      app: my-grpc-service
  metrics:
  - providers:
    - name: prometheus
    overrides:
    - match:
        metric: REQUEST_COUNT
        mode: SERVER
      tagOverrides:
        request_path:
          value: "request.url_path"
    - match:
        metric: REQUEST_DURATION
        mode: SERVER
      tagOverrides:
        request_path:
          value: "request.url_path"
```

> **Cardinality warning:** every distinct value of the new label multiplies the series of each metric it is added to. Keep it on gRPC servers with a known, small method set.

With that in place:

```promql
# Latency by gRPC method (requires the Telemetry override above)
histogram_quantile(0.99,
  sum(rate(istio_request_duration_milliseconds_bucket{
    reporter="destination",
    request_protocol="grpc",
    destination_service_name="my-grpc-service"
  }[5m])) by (le, request_path)
)
```

**gRPC latency nuance:** For **unary RPCs**, latency is straightforward — time from request to response. For **streaming RPCs**, `istio_request_duration_milliseconds` measures the **total stream duration**, which can be minutes or hours for long-lived streams. You need to interpret this differently:

```promql
# For streaming gRPC, track stream duration separately
# Long durations are NORMAL for streams — don't alert on these
histogram_quantile(0.99,
  sum(rate(istio_request_duration_milliseconds_bucket{
    reporter="destination",
    request_protocol="grpc",
    grpc_response_status="0"  # only successful streams
  }[5m])) by (le, destination_service_name)
)
```

---

### Golden Signal 2: Traffic

**Key metrics:**

| Metric | Type | Description |
|--------|------|-------------|
| `istio_requests_total` | Counter | Request count with `request_protocol="grpc"` |
| `istio_request_messages_total` | Counter | Total gRPC messages sent (for streaming) |
| `istio_response_messages_total` | Counter | Total gRPC messages received (for streaming) |

**PromQL queries:**

```promql
# gRPC RPS by service
sum(rate(istio_requests_total{
  reporter="destination",
  request_protocol="grpc"
}[5m])) by (destination_service_name)

# gRPC message rate for streaming services
# (messages per second, not requests per second)
sum(rate(istio_request_messages_total{
  reporter="destination",
  destination_service_name="my-streaming-service"
}[5m]))

# gRPC traffic by method path
# (requires the Telemetry request_path override from Golden Signal 1)
sum(rate(istio_requests_total{
  reporter="destination",
  request_protocol="grpc",
  destination_service_name="my-grpc-service"
}[5m])) by (request_path)
```

**Why message rate matters for gRPC:** A single gRPC stream can carry thousands of messages. If you only track `istio_requests_total`, you'll see 1 RPS for a stream that's processing 10,000 messages/sec. `istio_request_messages_total` and `istio_response_messages_total` give the true throughput.

---

### Golden Signal 3: Errors

gRPC has its own status code system that is **independent** of HTTP status codes. A gRPC error returns HTTP 200 with a gRPC status in the `grpc-status` trailer.

**gRPC status codes you must monitor:**

| Code | Name | Meaning |
|------|------|---------|
| 0 | OK | Success |
| 1 | CANCELLED | Client cancelled the request |
| 2 | UNKNOWN | Unknown error (often a panic in the server) |
| 4 | DEADLINE_EXCEEDED | Timeout |
| 5 | NOT_FOUND | Resource not found |
| 7 | PERMISSION_DENIED | Auth failed |
| 8 | RESOURCE_EXHAUSTED | Rate limited or quota exceeded |
| 13 | INTERNAL | Server bug |
| 14 | UNAVAILABLE | Service temporarily unavailable (retryable) |

**Key metrics:**

| Metric | Type | Description |
|--------|------|-------------|
| `istio_requests_total` | Counter | Labeled with `grpc_response_status` (0, 1, 2, ...) |
| `istio_request_messages_total` / `istio_response_messages_total` | Counter | gRPC messages sent / received |

**PromQL queries:**

```promql
# gRPC error rate (all non-OK status codes)
sum(rate(istio_requests_total{
  reporter="destination",
  request_protocol="grpc",
  grpc_response_status!="0"
}[5m])) by (destination_service_name)
/
sum(rate(istio_requests_total{
  reporter="destination",
  request_protocol="grpc"
}[5m])) by (destination_service_name) * 100

# gRPC errors broken down by status code
sum(rate(istio_requests_total{
  reporter="destination",
  request_protocol="grpc",
  grpc_response_status!="0"
}[5m])) by (destination_service_name, grpc_response_status)

# DEADLINE_EXCEEDED specifically (timeout issues)
sum(rate(istio_requests_total{
  reporter="destination",
  request_protocol="grpc",
  grpc_response_status="4"
}[5m])) by (source_workload, destination_workload)

# UNAVAILABLE errors (service overloaded or crashing)
sum(rate(istio_requests_total{
  reporter="destination",
  request_protocol="grpc",
  grpc_response_status="14"
}[5m])) by (destination_service_name)
```

**The HTTP 200 trap:** A common mistake is alerting only on HTTP 5xx errors for gRPC services. gRPC errors come back as HTTP 200 with a non-zero `grpc-status` trailer. If your monitoring only looks at `response_code`, you'll miss all gRPC errors. **Always use `grpc_response_status` for gRPC services.**

**What to alert on:**

```yaml
# Alert: gRPC error rate exceeds 5%
- alert: GRPCHighErrorRate
  expr: |
    (
      sum(rate(istio_requests_total{
        reporter="destination",
        request_protocol="grpc",
        grpc_response_status!="0",
        grpc_response_status!="1"
      }[5m])) by (destination_service_name)
      /
      sum(rate(istio_requests_total{
        reporter="destination",
        request_protocol="grpc"
      }[5m])) by (destination_service_name)
    ) > 0.05
  for: 5m
  labels:
    severity: critical
  annotations:
    summary: "gRPC error rate >5% on {{ $labels.destination_service_name }}"

# Alert: DEADLINE_EXCEEDED spike (timeout issues)
- alert: GRPCDeadlineExceeded
  expr: |
    sum(rate(istio_requests_total{
      reporter="destination",
      request_protocol="grpc",
      grpc_response_status="4"
    }[5m])) by (destination_service_name) > 1
  for: 5m
  labels:
    severity: warning
  annotations:
    summary: "gRPC DEADLINE_EXCEEDED errors on {{ $labels.destination_service_name }}"
```

Note: We exclude status code `1` (CANCELLED) from the error rate because client-initiated cancellations are normal behavior, not server errors.

---

### Golden Signal 4: Saturation

gRPC uses HTTP/2 multiplexing, so connection-level saturation looks different from HTTP/1.1.

**Key metrics:**

All metrics in this table **need stats inclusion** (see Prerequisite).

| Metric | Type | Description |
|--------|------|-------------|
| `envoy_cluster_upstream_cx_active` | Gauge | Active HTTP/2 connections |
| `envoy_cluster_upstream_rq_active` | Gauge | Active requests (streams) across all connections |
| `envoy_cluster_upstream_cx_rx_bytes_total` | Counter | Bytes received |
| `envoy_cluster_upstream_cx_tx_bytes_total` | Counter | Bytes sent |
| `envoy_cluster_http2_pending_send_bytes` | Gauge | HTTP/2 data buffered waiting to send (flow control backpressure) |
| `envoy_cluster_upstream_rq_pending_overflow` | Counter | Requests failed by the `http2MaxRequests` circuit breaker (see the HTTP saturation table) |

**PromQL queries:**

```promql
# Needs stats inclusion (see Prerequisite)

# Active streams per connection (high = good multiplexing, but watch limits)
envoy_cluster_upstream_rq_active / envoy_cluster_upstream_cx_active

# HTTP/2 flow control backpressure (buffered data waiting to send)
envoy_cluster_http2_pending_send_bytes > 0

# Max concurrent streams approaching limit
# Default Envoy max concurrent streams per connection: 2147483647
# If your server sets a lower limit, watch this
envoy_cluster_upstream_rq_active
```

---

## Data Plane Summary Dashboard

Here's a consolidated view of the essential panels for a data plane Grafana dashboard:

| Panel | Query | Protocol |
|-------|-------|----------|
| Request Rate | `sum(rate(istio_requests_total{reporter="destination"}[5m])) by (destination_service_name)` | All |
| P99 Latency | `histogram_quantile(0.99, sum(rate(istio_request_duration_milliseconds_bucket{reporter="destination"}[5m])) by (le, destination_service_name))` | All |
| Error Rate % | `sum(rate(istio_requests_total{reporter="destination", request_protocol="http", response_code=~"5.*"}[5m])) / sum(rate(istio_requests_total{reporter="destination", request_protocol="http"}[5m])) * 100` | HTTP |
| gRPC Error Rate % | `sum(rate(istio_requests_total{reporter="destination", request_protocol="grpc", grpc_response_status!="0"}[5m])) / sum(rate(istio_requests_total{reporter="destination", request_protocol="grpc"}[5m])) * 100` | gRPC |
| TLS Errors † | `sum by (pod) (rate(envoy_cluster_ssl_connection_error[5m]) + rate(envoy_cluster_ssl_fail_verify_error[5m]) + rate(envoy_cluster_ssl_fail_verify_san[5m]))` | TLS |
| Circuit Breaker Trips † | `sum by (cluster_name) (rate(envoy_cluster_upstream_cx_overflow[5m]) + rate(envoy_cluster_upstream_rq_pending_overflow[5m]) + rate(envoy_cluster_upstream_rq_retry_overflow[5m]))` | All |
| Envoy Memory | `envoy_server_memory_allocated` | All |
| Active Connections † | `envoy_cluster_upstream_cx_active` | All |

† Needs stats inclusion (see [Prerequisite](#prerequisite-enable-envoy-cluster-and-tls-stats)). For ambient workloads behind a waypoint, swap `reporter="destination"` for `reporter="waypoint"`.

---

## Common Pitfalls

### 1. Only Monitoring HTTP Status Codes for gRPC

gRPC errors return HTTP 200. If your dashboards only show `response_code=~"5.*"`, you're blind to gRPC failures. Always use `grpc_response_status` for gRPC services.

### 2. Ignoring the Source vs Destination Reporter

`reporter="source"` and `reporter="destination"` give different perspectives. Source includes network latency; destination doesn't. If you mix them in the same query, you'll get double-counted or misleading results.

### 3. Missing TLS Error Metrics

mTLS problems are a common source of confusing 503s in Istio, typically surfacing as `UF` (upstream connection failure) response flags. Without TLS error metrics, you can spend hours debugging what looks like an application error but is actually a certificate or mTLS-mode mismatch. Remember that these stats need to be enabled first.

### 4. Not Using Envoy Response Flags

`response_flags` tells you **why** Envoy returned an error, not just **what** the error code was. A 503 with `UH` (no healthy upstream) is a completely different problem from a 503 with `UC` (upstream connection termination). Always include response flags in your error dashboards.

### 5. Ignoring Saturation Until It's Too Late

Circuit breaker trips are an early warning that a service is under stress. Watch all of them, not just `envoy_cluster_upstream_cx_overflow`: for HTTP/2 and gRPC the trips show up in `upstream_rq_pending_overflow` (`http2MaxRequests`), and retry storms in `upstream_rq_retry_overflow`. And enable them first: on a default install none of these are emitted.

---

## What's Next

This covered the data plane — the Envoy sidecars processing your traffic. But a healthy data plane depends entirely on a healthy control plane.

**[Continue to Part 2: Golden Signals for the Control Plane (istiod)](/blog/istio-observability-control-plane/)** — where we cover xDS push latency, config convergence time, xDS rejections, certificate signing health, and istiod scaling thresholds.

---

*Related posts:*
- *[Part 2: Golden Signals for the Control Plane (istiod)](/blog/istio-observability-control-plane/)*
- *[Envoy Config Dump Explained](/blog/envoy-config-dump-explained/)*
- *[mTLS Debugging Guide](/blog/mtls-debugging-guide/)*
