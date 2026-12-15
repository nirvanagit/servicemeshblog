---
title: "How IstioD Manages Configuration at Scale: A Deep Dive into XDS"
date: 2026-04-03
draft: false
tags: ["istio", "istiod", "xds", "envoy", "performance", "scalability", "operations"]
categories: ["operations"]
author: "Service Mesh Blog"
description: "How istiod translates Istio resources into Envoy xDS configuration, why it's fast, what makes it slow, how to scale it, and which metrics matter most."
ShowToc: true
TocOpen: false
---

At the core of every Istio deployment is a deceptively simple contract: you define intent in Kubernetes resources (`VirtualService`, `DestinationRule`, `AuthorizationPolicy`), and every Envoy proxy in the mesh gets the right configuration — automatically, within seconds, at any scale. Making that contract hold is istiod's entire job.

This post is a complete technical reference for how istiod manages configuration delivery via xDS: the protocol mechanics, what makes it fast by design, every parameter that degrades performance, scalability limits and how to break through them, and the precise set of metrics that tell you whether your control plane is healthy.

Env var names, defaults, and metric names in this post were checked against istio/istio master as of December 2026 (the line after 1.32.x); the main files are cited inline.

---

## The xDS Protocol: What It Is and Why It Exists

**xDS** (x Discovery Service) is a family of gRPC-based APIs originally designed by the Envoy project for dynamic proxy configuration. The "x" is a placeholder — there are multiple resource types, each with its own discovery service:

| API | Full Name | What It Controls |
|-----|-----------|-----------------|
| **LDS** | Listener Discovery Service | Ports Envoy listens on, filter chains |
| **RDS** | Route Discovery Service | HTTP routing rules (VirtualService → routes) |
| **CDS** | Cluster Discovery Service | Upstream service definitions (DestinationRule → clusters) |
| **EDS** | Endpoint Discovery Service | Pod IP addresses backing each cluster |
| **NDS** | Name Discovery Service | DNS name resolution table |
| **ECDS** | Extension Config Discovery Service | Dynamic Wasm filter configuration |

Envoy proxies establish a **persistent bidirectional gRPC stream** to istiod and subscribe to resource types. Istiod pushes updates on that stream whenever the relevant configuration changes. Proxies respond with an **ACK** (config accepted) or **NACK** (config rejected with a reason).

This is fundamentally different from polling — the proxy does not ask "do you have anything new?" on a timer. Istiod pushes the moment something changes.

---

## How Istiod Translates Configuration: The Full Pipeline

When you run `kubectl apply -f virtual-service.yaml`, here is the exact sequence istiod executes before any proxy receives new config:

```mermaid
graph TD
    A[kubectl apply] --> B[Kubernetes API Server]
    B --> C{Shared Informer Cache}
    C --> D[Config Change Event]
    D --> E[Debounce Timer<br/>PILOT_DEBOUNCE_AFTER / PILOT_DEBOUNCE_MAX]
    E --> F{Full push?}
    F -->|yes: config/service change| F2[Push Context Init<br/>rebuild global indexes of config and services]
    F -->|no: endpoint-only change| G
    F2 --> G[Push Queue]
    G --> H{Per-Proxy Push Worker<br/>PILOT_PUSH_THROTTLE}
    H --> I[Generate resources for this proxy<br/>using the xDS cache where possible]
    I --> J[Serialize xDS response<br/>bytes required before gRPC can transmit]
    J --> K[Send over gRPC stream<br/>convergence time recorded here]
    K --> L{Proxy Response}
    L -->|ACK| M[Record nonce,<br/>update subscription state]
    L -->|NACK| N[Log ACK ERROR,<br/>count pilot_total_xds_rejects,<br/>proxy keeps old config]
```

**Each stage has a cost.** Understanding which stage dominates your latency is the starting point for any istiod performance investigation.

### Stage 1: Informer Cache

Istiod uses Kubernetes shared informers to watch all relevant resources — Istio CRDs, Services, EndpointSlices, Namespaces, Pods, Secrets. The informer cache is an in-memory snapshot of Kubernetes state. Reads from it are O(1) and never hit the API server.

| Resource | Intensity | What Makes It High |
|----------|-----------|-------------------|
| CPU | 🟢 **Low** | O(1) reads; event dispatch is lightweight goroutine work |
| Memory | 🔴 **High** | istiod holds a full in-memory copy of every watched Kubernetes object (pods, services, endpoints, namespaces, secrets, Istio CRDs) for every namespace it watches. Endpoint objects for high-replica services add up quickly. In large clusters (for example 10,000 pods and 1,000 services), the informer cache alone can reach hundreds of MB to around 1 GB before any mesh config is loaded (an order-of-magnitude estimate, not a measured constant). |

The memory cost here is often underestimated, and it does not shrink when you add istiod replicas: every replica (and every revision) keeps its own full informer cache. The supported way to shrink it is `meshConfig.discoverySelectors` (see the remediation playbook).

### Stage 2: Debouncing

Istiod does not push immediately on every change. It waits for a quiet window so that a rapid sequence of changes (e.g., a rolling deployment updating 50 pods) produces one push, not 50. Two parameters control this:

- **`PILOT_DEBOUNCE_AFTER`** (default: `100ms`) — how long after the *last* event to wait before triggering a push
- **`PILOT_DEBOUNCE_MAX`** (default: `10s`) — the maximum time istiod will keep delaying, even if events keep arriving

| Resource | Intensity | What Makes It High |
|----------|-----------|-------------------|
| CPU | 🟢 **Low** | Timer resets and event queuing; negligible compute |
| Memory | 🟢 **Low** | Buffers only pointers to pending event objects, not copies; bounded by the debounce window |

This is a deliberate trade-off: higher debounce values reduce push frequency (less CPU) but increase propagation latency (slower convergence).

### Stage 3: Push Context Init (Full Pushes Only)

Not every push rebuilds the push context. istiod distinguishes two kinds of push:

- **Full push**: triggered by config or service changes (a `VirtualService` edit, a new `Service`, and so on). istiod re-initializes the `PushContext` and then regenerates the affected resource types for affected proxies.
- **Incremental (EDS) push**: triggered by endpoint-only changes (pods scaling up or down). The existing push context is reused, and only endpoint (EDS) updates are sent. This is the common case during rollouts, and it is much cheaper.

The `PushContext` is a set of **indexes** over Istio config and services: which `VirtualService`s apply to which hosts, which `DestinationRule`s, `AuthorizationPolicy`s, `Sidecar` scopes, `EnvoyFilter`s, and so on. It is **not** a materialized graph of Envoy clusters, routes, and listeners; those are generated per proxy in Stage 5. Building it involves:

- Indexing `VirtualService`s by host and gateway
- Indexing `DestinationRule` and `ServiceEntry` resources
- Indexing `AuthorizationPolicy` and `PeerAuthentication` resources
- Computing `Sidecar` scopes per namespace/workload
- Indexing `EnvoyFilter` resources

| Resource | Intensity | What Makes It High |
|----------|-----------|-------------------|
| CPU | 🟡 **Medium** | Runs once per full push, not per proxy. Cost grows with the number of services and config objects. Measure it directly with `pilot_pushcontext_init_seconds`. |
| Memory | 🟡 **Medium** | Indexes over every service and config object istiod knows about. The previous context stays alive until in-flight pushes finish with it, so two can briefly coexist. |

Because it runs once per full push, push context init is rarely the dominant CPU cost in a large mesh. The per-proxy generation in Stage 5 usually is. A mesh with 5,000 services and 10 proxies has a similar context init cost to one with 5,000 proxies, but the total push work is very different.

### Stage 4: Push Queue

After the push context is built, istiod enqueues a push job for every connected proxy that needs an update.

| Resource | Intensity | What Makes It High |
|----------|-----------|-------------------|
| CPU | 🟢 **Low** | Queue operations are O(1); no computation happens here |
| Memory | 🟡 **Medium** | One queue entry per connected proxy per push cycle. At 10,000 proxies, the queue itself holds 10,000 structs simultaneously — not large per entry, but multiplied by push frequency it creates GC pressure. Grows if workers consume the queue slower than pushes arrive (queue backup). |

### Stage 5: Per-Proxy Resource Generation

A pool of workers picks proxies from the queue and **generates** the Envoy resources each one needs (clusters, listeners, routes, endpoints) from the push context, the proxy's `Sidecar` scope, and its metadata. istiod does not diff against a "last ACK'd version": it regenerates the resource types the push requires, and tracks per proxy which resource names it has subscribed to and the nonces it has sent and had acknowledged.

Two things keep this affordable:

- **The xDS cache** (`PILOT_ENABLE_XDS_CACHE`, on by default; `pilot/pkg/features/xds.go`). Generated clusters, routes, and endpoints are cached and reused across proxies that need identical output, so 1,000 proxies with the same scope don't cost 1,000 independent generations.
- **Delta xDS**, on by default since Istio 1.22 (`ISTIO_DELTA_XDS=true`, `pilot/pkg/features/experimental.go`). Proxies subscribe incrementally, and istiod can send only the changed or removed resources for some types. It is not perfectly minimal: the flag's own description notes that istiod "may still occasionally send unchanged configurations", and several types are still regenerated in full.

The number of concurrent push workers is controlled by **`PILOT_PUSH_THROTTLE`**. It defaults to `0`, which means *automatic*: `min(15 + 5 × GOMAXPROCS, 100)` (`pilot/pkg/features/tuning.go`). A 2-CPU istiod gets 25 workers, a 4-CPU one gets 35, and only 17 or more CPUs reach the cap of 100.

| Resource | Intensity | What Makes It High |
|----------|-----------|-------------------|
| CPU | 🔴 **High** | In large meshes this is usually the dominant CPU cost. It runs once per proxy per push, and each run scales with the number of services in that proxy's scope. Total cost is roughly *proxies × services in scope*, reduced by xDS cache hits. A cluster-wide `EnvoyFilter` adds patching work to every proxy's generation. Check `pilot_xds_push_time` (per proxy, per type). |
| Memory | 🟡 **Medium** | Per-connection state (subscribed resource names, nonces, the proxy's metadata and scope) persists while the proxy is connected and grows linearly with proxy count. The xDS cache also holds generated resources. |

### Stage 6: Serialize xDS Response

Workers serialize the computed delta into a `DiscoveryResponse` protobuf message. Serialization must happen before the gRPC send — gRPC transmits raw bytes over the wire, not Go structs, so the in-memory config objects must be encoded first. Note: the xDS protocol calls this message a `DiscoveryResponse` — a legacy name from when xDS was purely request/response. In istiod's push model this is an outgoing *push*, not a reply to anything.

| Resource | Intensity | What Makes It High |
|----------|-----------|-------------------|
| CPU | 🟡 **Medium** | Protobuf marshaling scales directly with payload size. Without `Sidecar` scoping, each response encodes the full mesh config — hundreds of clusters, thousands of routes — which is CPU-intensive. With scoping, the same marshaling cost drops proportionally. A proxy restart triggering a full state-of-world push is the worst-case serialization event. |
| Memory | 🟡 **Medium** | Each worker holds its fully serialized response byte slice in memory until the gRPC write completes. Peak allocation is roughly `push workers × response_size`. Without scoping, for example, 100 workers × 20 MB = 2 GB held simultaneously just for in-flight serialized payloads; with scoping, the same 100 workers × 400 KB = 40 MB. |

Without `Sidecar` scoping, each response can be 10–50 MB (full mesh config). With scoping, the same response is typically under 500 KB.

### Stage 7: gRPC Send

The serialized response is written to the proxy's persistent gRPC stream.

| Resource | Intensity | What Makes It High |
|----------|-----------|-------------------|
| CPU | 🟢 **Low** | Network I/O; gRPC handles framing and flow control |
| Memory | 🟢 **Low** | gRPC manages its own send buffers independently of istiod's heap |

When proxies are slow to consume data (backpressure), gRPC write calls block the push worker goroutine — tying up a worker slot without additional CPU or memory cost, but increasing queue wait time for other proxies.

### Stage 8: Certificate Issuance (Istiod CA) — Not Part of xDS

Istiod's built-in CA signs workload mTLS certificates (SVIDs), but this path is **separate from the xDS push pipeline**. Certificate rotation does not trigger a push from istiod:

1. In sidecar mode, **istio-agent** (pilot-agent, in the `istio-proxy` container) generates the private key and a CSR.
2. The agent calls istiod's CSR gRPC service, and istiod signs the certificate.
3. The agent serves the key and certificate to Envoy over a **local SDS socket** inside the pod. Envoy's SDS stream goes to the agent, not to istiod.

In ambient mode, ztunnel plays the agent's role: it requests certificates for the workloads on its node and uses them itself.

The lifetime is requested by the agent with `SECRET_TTL` (default `24h`, `pilot/cmd/pilot-agent/options/options.go`). istiod applies `DEFAULT_WORKLOAD_CERT_TTL` (24h) when the client asks for none, and caps requests at `MAX_WORKLOAD_CERT_TTL` (90 days by default) (`pilot/pkg/bootstrap/istio_ca.go`). The agent rotates when `SECRET_GRACE_PERIOD_RATIO` of the lifetime remains, **0.5 by default** (with ±1% jitter): about every 12 hours for a 24h certificate.

At 10,000 proxies, that's 10,000 signatures per ~12 hours: about one CSR every ~4.3 seconds (≈0.23 per second) at steady state.

| Resource | Intensity | What Makes It High |
|----------|-----------|-------------------|
| CPU | 🟢 **Low** (🟡 during mass restarts) | Each issuance is one signature with the CA key: on the order of 1 ms for RSA-2048, much less for ECDSA P-256. At ~0.23 signatures per second that is well under 1% of one core. It matters only with very short TTLs (a 1h TTL at 10,000 proxies is ~5.6 signatures per second) or during a **thundering herd**: a mass restart or node-pool replacement where thousands of new pods request certificates at once, on top of the xDS push wave for the same proxies. |
| Memory | 🟢 **Low** | Signing state is transient; the resulting certificate is small and handed off immediately |

### Stage 9: ACK / NACK Handling

After a proxy receives an xDS update, it responds with an ACK (config valid and applied) or NACK (config rejected, reason included). Istiod records the response and updates the proxy's version state.

| Resource | Intensity | What Makes It High |
|----------|-----------|-------------------|
| CPU | 🟢 **Low** | Map update per proxy per resource type |
| Memory | 🟢 **Low** | Small update to existing per-proxy state already tracked in Stage 5 |

NACK handling itself is cheap. The *consequence* of NACKs — proxies staying on stale config, triggering retry pushes — can amplify CPU and memory cost upstream.

---

## Resource Intensity at a Glance

| Pipeline Stage | CPU | Memory | Scales With |
|----------------|-----|--------|-------------|
| Informer Cache | 🟢 Low | 🔴 High | Cluster object count (pods, services, endpoints) |
| Debouncing | 🟢 Low | 🟢 Low | Event rate (bounded by debounce window) |
| Push Context Init (full pushes only) | 🟡 Medium | 🟡 Medium | Service and config count × full-push frequency |
| Push Queue | 🟢 Low | 🟡 Medium | Connected proxy count |
| Per-Proxy Resource Generation | 🔴 High | 🟡 Medium | Proxy count × services in each proxy's scope (less xDS cache hits) |
| Serialize xDS Response | 🟡 Medium | 🟡 Medium | Response size (dramatically reduced by Sidecar scoping) |
| gRPC Send | 🟢 Low | 🟢 Low | Network throughput; blocks worker on backpressure |
| Certificate Issuance (separate CSR path) | 🟢 Low (spikes on mass restart) | 🟢 Low | Proxy count ÷ certificate lifetime |
| ACK / NACK Handling | 🟢 Low | 🟢 Low | Push frequency × proxy count |

---

## Why XDS Is Performant by Design

Several deliberate architectural decisions make istiod's xDS implementation fast:

### 1. Incremental Pushes and Delta xDS

The biggest saving comes from **not doing a full push at all**. Endpoint-only changes, the most frequent kind (pods scaling, rolling deployments), produce incremental EDS pushes that reuse the existing push context and send only endpoint updates.

On top of that, istiod speaks the **delta xDS** protocol, which has been the default since Istio 1.22 (`ISTIO_DELTA_XDS=true`). In state-of-the-world xDS, some resource types must be retransmitted in full on every push. In delta xDS, istiod can send only changed and removed resources. It is not perfectly minimal: some types are still regenerated and sent in full, and istiod may resend unchanged resources. So the payload saving for a small change is real but varies by type. Don't count on it being proportional to the fraction of services that changed. There is nothing to turn on: if you run a supported Istio release, you are already using it.

### 2. Per-Proxy Scoping with Sidecar Resources

By default, every proxy receives configuration for every service in the mesh. For a mesh with 500 services, every proxy carries 500 clusters and their routes — even if a given pod only calls 3 services.

The `Sidecar` resource lets you declare explicit egress scope:

```yaml
apiVersion: networking.istio.io/v1
kind: Sidecar
metadata:
  name: default
  namespace: payments
spec:
  egress:
  - hosts:
    - "payments/*"
    - "istio-system/*"
    - "shared-services/redis.shared-services.svc.cluster.local"
```

With this, istiod generates a much smaller xDS response for every proxy in the `payments` namespace. Per-proxy generation time drops, push size drops, serialization time drops, and network bandwidth drops — all roughly in proportion to how aggressively you scope.

> **Caveat: `Sidecar` scoping is a correctness change, not just a performance knob.** With the default `outboundTrafficPolicy: ALLOW_ANY`, a call to a host that is *not* in the egress list doesn't fail. It falls through to `PassthroughCluster`, which silently bypasses that host's `VirtualService` and `DestinationRule` policy (retries, timeouts, mTLS settings, subsets). With `REGISTRY_ONLY`, the same call fails with a 502. Build egress lists from observed dependencies (for example, Kiali's graph or `istio_requests_total` by `source_workload_namespace` and `destination_service`), roll out one namespace at a time, and watch for new `PassthroughCluster` traffic.

### 3. Shared Push Context and the xDS Cache

The push context (the indexes over config and services) is built once per full push and shared by every push worker, so the expensive lookups ("which `VirtualService`s apply to this host?") aren't redone per proxy. The Envoy resources themselves *are* generated per proxy, but the **xDS cache** lets proxies with identical inputs reuse already-generated clusters, routes, and endpoints instead of regenerating them.

### 4. Debouncing Batches Rapid Changes

As described above, the debounce window ensures that a rolling deployment of 50 pods — which produces 50 endpoint update events — triggers one push cycle rather than 50. This keeps CPU flat during the most common high-change-rate scenario in production.

### 5. gRPC Streaming (No Connection Overhead)

Proxies hold a persistent gRPC connection to istiod. There is no TCP handshake, no TLS negotiation, no HTTP/1.1 keep-alive overhead per push. A push is simply writing to an already-open stream.

---

## Configuration Parameters That Impact CPU Utilization

These are the levers that directly affect how much CPU istiod consumes. Misconfiguring any of them — or ignoring them as your mesh grows — leads to a CPU-bound control plane.

### Debounce Settings

| Parameter | Default | Effect on CPU |
|-----------|---------|---------------|
| `PILOT_DEBOUNCE_AFTER` | `100ms` | Shorter → more frequent pushes → higher CPU |
| `PILOT_DEBOUNCE_MAX` | `10s` | Lower → pushes trigger even during change storms → higher CPU |

**Rule of thumb:** In a cluster with frequent rolling deployments, increase `PILOT_DEBOUNCE_AFTER` to `200–500ms`. You add latency to config propagation but dramatically cut push frequency.

### Push Throttle

| Parameter | Default | Effect on CPU |
|-----------|---------|---------------|
| `PILOT_PUSH_THROTTLE` | `0` (auto: `min(15 + 5 × GOMAXPROCS, 100)`) | Higher → more parallelism → spikes in CPU; Lower → slower convergence |

This controls how many proxies istiod pushes to simultaneously. With the default, it scales with GOMAXPROCS: 25 workers at 2 CPUs, 35 at 4. Before overriding it, check what GOMAXPROCS istiod actually runs with. Recent Go versions derive it from the container's CPU *limit*, and without a limit it is the node's core count, which may be far more than the CPU *request* the pod is scheduled with. Setting it too high causes CPU spikes during large push waves (e.g., after a full `kubectl rollout restart`). Setting it too low causes push queues to back up and convergence time to grow linearly.

### Scope: The Largest CPU Driver

**Number of proxies × number of services in each proxy's scope** is the dominant factor in total push CPU, because resource generation (Stage 5) runs per proxy. Push context init, by contrast, runs once per full push and scales with the total service and config count.

The most impactful CPU-reduction technique is therefore **scoping via `Sidecar` resources**, which shrinks the per-proxy term. A mesh with 1,000 services where every proxy is scoped to 20 services has a per-proxy generation cost much closer to a 20-service mesh. It still pays push context init over all 1,000 services, though, and the informer cache still holds all of them.

### EnvoyFilter Resources

`EnvoyFilter` resources are indexed in the push context, and their patches are applied while generating each proxy's resources, merging arbitrary patches into the Envoy config. Each `EnvoyFilter` adds overhead proportional to how broadly it is scoped. A single cluster-wide `EnvoyFilter` is evaluated against every proxy on every push — it is one of the most CPU-expensive resources per-instance.

**Minimize `EnvoyFilter` usage.** If you need one, scope it tightly to a specific namespace or workload selector.

### ServiceEntry Resources

Each `ServiceEntry` with `MESH_INTERNAL` resolution requires istiod to track endpoints (like a Kubernetes Service) and evaluate it during push context builds. Large numbers of `ServiceEntry` resources — especially those covering external services with many resolution addresses — inflate push context build time significantly.

### Certificate Rotation

Certificate rotation does **not** create xDS push load: the agent (or ztunnel) sends a CSR to istiod and hands the result to Envoy over local SDS (see Stage 8). The only istiod cost is the CSR signing itself: about one signature every ~4.3 seconds at 10,000 proxies with the default 24h lifetime and 50% rotation point.

The lifetime is requested per proxy with `SECRET_TTL` (set via `meshConfig.defaultConfig.proxyMetadata` or the `proxy.istio.io/config` annotation) and capped by istiod's `MAX_WORKLOAD_CERT_TTL`. Longer lifetimes mean fewer rotations, but longer exposure if a key is compromised.

### Number of Connected Proxies

Each connected proxy maintains a gRPC stream, consumes memory for the connection state, and receives a push job on every push cycle. Istiod CPU scales approximately linearly with proxy count for a given push context size.

---

## Why an XDS Push Slows Down

Push latency degrades for distinct reasons at each pipeline stage. Knowing which stage is slow tells you exactly where to intervene.

### Slow or Frequent Full Pushes (`pilot_pushcontext_init_seconds` and `pilot_push_triggers`)

**Symptoms:** High `pilot_pushcontext_init_seconds` percentiles, a high rate of full-push triggers, CPU pegged even outside of deployments.

`pilot_pushcontext_init_seconds` measures how long each push context init takes. `pilot_push_triggers` counts pushes by reason (`type` label: `config`, `service`, `endpoint`, `proxy`, and so on), so it shows whether you're seeing a stream of full pushes (config/service) or mostly cheap EDS pushes (endpoint).

**Causes:**
- Too many services, `ServiceEntry`, or `AuthorizationPolicy` resources
- Something (an operator, a GitOps loop) rewriting Istio config continuously, so full pushes never stop
- High-frequency changes preventing debounce from batching (check `pilot_debounce_time`)

**Fix:** Find and stop config churn, reduce config object count, tune debounce upward.

### Slow Per-Proxy Generation (`pilot_xds_push_time` is high)

**Symptoms:** High `pilot_xds_push_time` percentiles (recorded per proxy, per xDS type), CPU scaling with the number of connected proxies.

**Causes:**
- `Sidecar` resources absent — every proxy gets the full mesh config
- Broad `EnvoyFilter` resources patched into every proxy's config
- Low xDS cache hit rate (many proxies with unique scopes or metadata)

**Fix:** Add `Sidecar` scoping and reduce `EnvoyFilter` breadth.

### Long Push Queue Wait (`pilot_proxy_queue_time` is high)

**Symptoms:** Push context builds quickly, but proxies converge slowly. `pilot_proxy_queue_time` p99 is high. Push queue depth grows.

**Causes:**
- `PILOT_PUSH_THROTTLE` too low for the number of connected proxies
- A large push wave (many proxies need updating simultaneously) overwhelms the worker pool
- Slow gRPC sends due to network saturation or proxy-side backpressure

**Fix:** Scale out istiod replicas so each handles fewer proxies (see below), or increase `PILOT_PUSH_THROTTLE` cautiously after checking GOMAXPROCS.

### High Serialization Cost

**Symptoms:** Per-proxy push time is high even with a small delta.

**Causes:**
- Proxies are not scoped — each push response is large (many clusters/routes to serialize)
- Resource types that are still sent in full even over delta xDS, and full resends when a proxy reconnects

**Fix:** Add `Sidecar` scoping. Check `pilot_xds_config_size_bytes` to find proxies with oversized config.

### Proxy NACK Rate (`pilot_total_xds_rejects` is rising)

**Symptoms:** Proxies receive config but reject it. Old config stays in place silently.

**Causes:**
- Invalid `EnvoyFilter` patch (malformed JSON, incompatible with Envoy version)
- `VirtualService` references a host that doesn't exist in scope
- Cluster configuration references a secret that hasn't propagated yet (race condition)

**Fix:** Check istiod logs for NACK reasons: istiod logs them as `ADS:<TYPE>: ACK ERROR <proxy> ...`, so `grep "ACK ERROR"`. The proxy logs the exact error too. This is often a config authoring error, not a performance issue.

### Network Back-Pressure

**Symptoms:** Slow pushes correlating with high network utilization on the istiod pod.

**Causes:**
- gRPC stream backpressure from slow proxies causes istiod push workers to block
- Large push payloads (no `Sidecar` scoping) saturating istiod's egress bandwidth

**Fix:** Scope your mesh with `Sidecar` resources, and scale out istiod replicas to spread connections.

---

## Scalability Concerns

### The O(services × proxies) Problem

Istiod's push context build time grows with the number of services and policies, while total push work grows with the number of proxies. Both dimensions independently drive CPU. The combination — large service count *and* large proxy count — is where istiod hits its limits.

As a rough, illustrative guide (from experience, not an Istio-published benchmark):
- ~1,000 services with ~1,000 proxies: manageable without scoping
- ~5,000 services with ~5,000 proxies: requires tight `Sidecar` scoping and several istiod replicas
- ~10,000+ proxies: scale istiod replicas horizontally; ~10,000+ services: `discoverySelectors` and scoping become essential

These numbers depend heavily on churn, the complexity of your policies, `EnvoyFilter` usage, and how aggressively services are scoped. Size by outcome (convergence and queue time), not by these numbers.

### Kubernetes API Server Pressure

Istiod watches a large set of Kubernetes resources. In clusters with very high pod churn (HPA scaling, spot instance recycling), the event rate on the Endpoints/EndpointSlice watch can overwhelm the debounce mechanism and keep istiod in a continuous push cycle. Monitor the Kubernetes API server's watch event rate alongside istiod metrics.

### Certificate Issuance at Scale

At 10,000 proxies, with certificates rotating at 50% of a 24-hour lifetime (~12 hours), istiod signs roughly one certificate every ~4.3 seconds. At steady state that is a negligible fraction of istiod's CPU. The cases to plan for are very short lifetimes and mass restarts, where thousands of CSRs arrive together with the xDS push wave for the same new proxies. Teams that want signing out of istiod entirely (often for PKI policy reasons, not CPU) can use an external CA such as cert-manager istio-csr; see the remediation playbook.

### Memory Growth with Proxy Count

Istiod holds in-memory state for every connected proxy: subscribed resource names and nonces per type, the proxy's metadata and computed scope, and the connection itself. Memory grows approximately linearly with proxy count *per replica*, so adding replicas spreads it. The informer cache and push context, on the other hand, are duplicated in every replica.

---

## Metrics to Monitor Istiod Performance

These are the metrics that matter, what they tell you, and what action to take when they trend in the wrong direction.

### Push Latency (Most Important)

| Metric | Type | What to Watch |
|--------|------|---------------|
| `pilot_xds_push_time` | Histogram | Time to generate and send one xDS type to one proxy; p99 > 5s is a warning sign |
| `pilot_proxy_convergence_time` | Histogram | Config change → istiod has finished **sending** all required config to the proxy. Recorded at send time (`pilot/pkg/xds/ads.go`), not on ACK, so it does not include NACKs or the proxy's apply time |
| `pilot_pushcontext_init_seconds` | Histogram | Time to rebuild the push context on a full push |
| `pilot_debounce_time` | Histogram | Time batching changes; high values mean many rapid changes are arriving |
| `pilot_proxy_queue_time` | Histogram | Time waiting for a push worker; high values mean scale out replicas or (carefully) raise `PILOT_PUSH_THROTTLE` |

Pair `pilot_proxy_convergence_time` with `pilot_total_xds_rejects` (did the proxy accept it?) and `istioctl proxy-status` (is each proxy `SYNCED`?) to get the full picture.

**Alert thresholds:**
- `pilot_proxy_convergence_time` p99 > 20s → investigate immediately (its highest finite bucket is 30s, so a `> 30` alert can never fire)
- `pilot_xds_push_time` p99 > 10s → per-proxy generation is too expensive; check scoping

### Push Volume

| Metric | Type | What to Watch |
|--------|------|---------------|
| `pilot_xds_pushes` | Counter | Pushes per proxy per type (cds, lds, rds, eds, plus `*_senderr` for failed sends); sudden spike = event storm |
| `pilot_push_triggers` | Counter | Pushes by trigger reason (`type`: config, service, endpoint, ...); a growing share of config/service triggers = more full pushes |
| `pilot_total_xds_rejects` | Counter | Proxy NACKs by type; any sustained non-zero value needs investigation |

### Connected Proxies and Endpoint Health

| Metric | Type | What to Watch |
|--------|------|---------------|
| `pilot_xds` | Gauge | xDS clients connected to *this replica* (sidecars, gateways, waypoints, ztunnels, proxyless gRPC); `sum(pilot_xds)` across replicas for the mesh total |
| `pilot_xds_expired_nonce` | Counter | Push nonces timing out; indicates very slow or stalled proxies |
| `endpoint_no_pod` | Gauge | Endpoints in config with no backing pod; stale config |

### Resource Counts (Scaling Indicators)

| Metric | Type | What to Watch |
|--------|------|---------------|
| `pilot_services` | Gauge | Total services istiod is tracking |
| `pilot_virt_services` | Gauge | VirtualService count |

### CPU and Memory

These are standard container metrics but critical for istiod:

| Metric | Threshold to Watch |
|--------|-------------------|
| `container_cpu_usage_seconds_total` (istiod) | Sustained > 80% of request → scale out replicas |
| `container_memory_working_set_bytes` (istiod) | Growing without bound → proxy connection leak |
| `go_goroutines` (istiod) | Growing without bound → goroutine leak, often in push workers |

---

## When and How to Scale istiod

### The Metric That Tells You to Scale

> **`pilot_proxy_convergence_time` p99 above your target (for example 20 seconds) sustained, after `Sidecar` scoping is in place.**

This is the main signal. If config changes take too long to reach proxies at p99, and you have already applied `Sidecar` scoping and tuned debounce, you need more control plane capacity.

A secondary signal is sustained istiod CPU above 80% of its request during normal (non-rollout) operation. During rollouts CPU spikes are expected; during steady state they are not.

`pilot_xds_push_time` p99 by itself is insufficient because it only measures one stage. `pilot_proxy_convergence_time` covers debounce, queueing, generation, and sending, and is the right trigger (remember it stops at send, not ACK).

### Step 1: Scale Out Replicas (the Primary Answer to Proxy Count)

Replicas of the **same** istiod revision already split the per-proxy work: each proxy holds one xDS connection to one replica, so connections, per-proxy generation, and per-proxy memory are spread across replicas. The istiod Helm chart enables a HorizontalPodAutoscaler by default (`autoscaleEnabled: true`, `autoscaleMin: 1`, `autoscaleMax: 5` in the `istiod` chart values). Raise the bounds for large meshes:

```bash
helm upgrade istiod istio/istiod -n istio-system \
  --reuse-values \
  --set autoscaleMin=3 \
  --set autoscaleMax=10
```

Proxies don't move to new replicas until they reconnect, so connection balance improves gradually (the istiod chart sets `keepaliveMaxServerConnectionAge: 30m`, so istiod gracefully closes each xDS connection after 30 minutes and the proxy reconnects, possibly to a different replica).

Scaling out does **not** reduce what each replica watches: every replica keeps its own full informer cache and builds its own push context.

### Step 2: Shrink What istiod Watches with `discoverySelectors`

If memory and API-server load are driven by cluster size rather than mesh size, limit the namespaces istiod processes with `meshConfig.discoverySelectors` (see the memory remediation below). This reduces work in *every* replica.

### Revisions Are Isolation, Not Sharding

Istio revisions (`istio.io/rev` namespace labels) are an **upgrade and isolation** mechanism, not a way to split load. Each revision is an independent control plane that runs its own informers over the *whole cluster* and builds its own full push context, so a second revision adds API-server watch load and memory rather than dividing it. What it does give you is isolation: proxies in namespaces labeled `istio.io/rev=<name>` connect only to that revision, so its push queue and failures don't affect the others.

```bash
# Helm: install a second istiod revision
helm install istiod-isolated istio/istiod -n istio-system --set revision=isolated

# or with istioctl
istioctl install --set revision=isolated

# Point a namespace at it (and restart its pods to reconnect)
kubectl label namespace payments istio-injection- istio.io/rev=isolated --overwrite
```

(The `IstioOperator` custom resource still works as an input file for `istioctl install -f`, but the in-cluster operator controller that reconciled it was removed in Istio 1.24.)

Consider a separate revision only when you need that isolation: for example, to keep a high-churn batch namespace's push storms from delaying config for latency-sensitive namespaces. Pair it with `discoverySelectors` on each revision so that each one watches only its own namespaces; without that, you pay the full watch and memory cost twice.

**By cluster region:** In multi-cluster setups, a dedicated istiod per cluster or region (multi-primary) close to the proxies it serves is the standard topology, and it does divide the work, because each one watches a different cluster.

---

## Remediation Playbook

Use the intensity table above to identify which stages are 🔴 High for CPU or Memory, then apply the fixes below. Start at the highest-impact stage and work down.

### When CPU Is High

#### Push work is the culprit
*Indicated by: `pilot_xds_push_time` p99 high, a high rate of config/service `pilot_push_triggers` or high `pilot_pushcontext_init_seconds`, istiod CPU sustained > 80% even outside rollouts.*

**1. Add `Sidecar` scoping (highest impact)**

This is almost always the right first fix for per-proxy generation cost. Without it, every proxy's config covers the full service mesh.

```yaml
# Apply a default Sidecar to each namespace that restricts egress
# to only what that namespace actually needs.
# Build the host list from observed dependencies first: hosts left out fall
# through to PassthroughCluster (ALLOW_ANY) or fail with 502 (REGISTRY_ONLY).
apiVersion: networking.istio.io/v1
kind: Sidecar
metadata:
  name: default
  namespace: my-namespace
spec:
  egress:
  - hosts:
    - "./*"               # all services in same namespace
    - "istio-system/*"   # istiod, Prometheus scrape endpoint
```

Scoping mostly reduces **per-proxy generation time and payload size**, which is where the CPU goes in large meshes. It does little for push context init, which still indexes every service. Roll it out namespace by namespace, starting from observed dependencies, and watch for traffic shifting to `PassthroughCluster` (see the caveat in "Per-Proxy Scoping with Sidecar Resources").

**2. Restrict or remove `EnvoyFilter` resources**

Each cluster-scoped `EnvoyFilter` is evaluated against every proxy on every push. Audit your `EnvoyFilter` resources:

```bash
kubectl get envoyfilter -A
```

For each one, add a `workloadSelector` to limit its scope:

```yaml
spec:
  workloadSelector:
    labels:
      app: my-gateway   # instead of matching all proxies
```

**3. Increase debounce to batch more aggressively**

```yaml
# istiod deployment env vars
- name: PILOT_DEBOUNCE_AFTER
  value: "300ms"    # default 100ms — increase during high-churn periods
- name: PILOT_DEBOUNCE_MAX
  value: "15s"      # default 10s
```

This trades propagation latency for fewer push cycles. Acceptable for most production meshes where 5–15s convergence is fine.

**4. Reduce `ServiceEntry` complexity**

Replace broad wildcard `ServiceEntry` resources with specific ones. Remove `MESH_INTERNAL` `ServiceEntry` resources that duplicate Kubernetes `Service` objects — istiod tracks them like services, indexes them in every context build, and generates config for them in every proxy that has them in scope.

#### Certificate Issuance is the culprit
*Indicated by: CPU spikes that line up with `citadel_server_csr_count` spikes, typically during mass restarts; or a very short certificate lifetime.*

With default settings this is rarely the cause (see Stage 8). If it is:

**1. Lengthen the certificate lifetime**

The lifetime is requested by each proxy's agent, so set it in proxy config, and make sure istiod's cap allows it:

```yaml
meshConfig:
  defaultConfig:
    proxyMetadata:
      SECRET_TTL: "48h"   # agent default is 24h; rotation happens at 50% of this
# istiod caps requests at MAX_WORKLOAD_CERT_TTL (default 90 days)
```

Balance against your security posture: a longer lifetime means longer exposure if a key is compromised.

**2. Use ECDSA keys**

Two different keys are involved:

- **Workload keys** are generated by the agent. Switch them from RSA to ECDSA with `proxyMetadata`; this reduces key generation cost in the agent and handshake cost in Envoy:

  ```yaml
  meshConfig:
    defaultConfig:
      proxyMetadata:
        ECC_SIGNATURE_ALGORITHM: "ECDSA"   # curve set by ECC_CURVE, default P256
  ```

- **The CA signing key** determines istiod's per-signature cost. To have istiod sign with ECDSA, plug in an ECDSA intermediate CA through the `cacerts` secret (see Istio's [plug in CA certificates](https://istio.io/latest/docs/tasks/security/cert-management/plugin-ca-cert/) task).

(Envoy's `privateKeyProvider: cryptomb` is unrelated to istiod. It offloads the *data plane's* TLS handshake private-key operations to AVX-512 instructions on supported Intel CPUs.)

**3. Offload to an external CA**

To take signing out of istiod entirely, use an external CA such as [cert-manager istio-csr](https://cert-manager.io/docs/usage/istio-csr/). Turn off istiod's CA server and point the **agents** (not istiod) at istio-csr:

```bash
istioctl install \
  --set values.global.caAddress=cert-manager-istio-csr.cert-manager.svc:443 \
  --set values.pilot.env.ENABLE_CA_SERVER=false
```

Follow the istio-csr installation guide for the matching cert-manager side (issuer, root CA distribution). Note that `EXTERNAL_CA` on istiod accepts only `ISTIOD_RA_KUBERNETES_API` (Kubernetes CSR API as registration authority), and `CA_ADDR` is an *agent* setting, so setting it on istiod does not redirect workloads.

#### Push workers are saturated
*Indicated by: `pilot_proxy_queue_time` p99 elevated, `sum(pilot_xds)` per replica high.*

**1. Scale out istiod replicas**

This is the primary fix for proxy count: each replica handles a fraction of the connections and their push work. Raise the HPA bounds as shown in "When and How to Scale istiod".

**2. Tune `PILOT_PUSH_THROTTLE`**

First check the automatic value: `min(15 + 5 × GOMAXPROCS, 100)`. If GOMAXPROCS is lower than the CPUs istiod can really use (for example, a tight CPU limit), fix the CPU sizing rather than the throttle. Override only after that, and increase cautiously — higher values spike CPU:

```yaml
- name: PILOT_PUSH_THROTTLE
  value: "100"    # default 0 = auto (25 workers at 2 CPUs, 35 at 4)
```

---

### When Memory Is High

#### Informer Cache is the culprit
*Indicated by: memory growing in proportion to cluster object count (pods, services, endpoints), not to mesh config complexity.*

**1. Limit discovery with `discoverySelectors`**

If your mesh only spans a subset of namespaces, use `meshConfig.discoverySelectors` so that istiod only processes those namespaces. This is the supported way to shrink istiod's watched set. (Current istiod always uses EndpointSlices, so there is no Endpoints-vs-EndpointSlice switch to flip.)

```yaml
meshConfig:
  discoverySelectors:
  - matchLabels:
      istio-discovery: enabled
```

```bash
kubectl label namespace payments istio-discovery=enabled
```

This prevents istiod from holding and processing state for namespaces that have no mesh workloads, which is common in large multi-tenant clusters. Make sure every namespace with mesh workloads, gateways, or Istio config that proxies need, as well as `istio-system`, matches a selector.

**2. Increase istiod memory limits**

If the informer cache size is legitimately driven by cluster scale, set memory limits accordingly and ensure istiod is on nodes with sufficient headroom:

```yaml
resources:
  requests:
    memory: "2Gi"
  limits:
    memory: "8Gi"
```

#### Push work is the culprit
*Indicated by: memory spikes coinciding with push cycles, proportional to service count.*

Peak memory during a push wave comes from the push context indexes (proportional to total services and config), plus the generated and serialized config that in-flight workers hold (proportional to each proxy's scope × concurrent workers).

**1. Add `Sidecar` scoping (same fix as CPU)**

Scoping doesn't shrink the push context itself, but it shrinks every proxy's generated config, the xDS cache entries, and the serialized payloads that workers hold in flight. A proxy scoped to 20 services generates far smaller config than one that sees the full mesh, and with many workers running at once this adds up to significant memory savings.

**2. Tune `PILOT_PUSH_THROTTLE` downward**

Each concurrent worker holds a serialized xDS payload in memory. Setting the throttle below the automatic value reduces peak memory allocation during large push waves:

```yaml
- name: PILOT_PUSH_THROTTLE
  value: "20"    # below the auto value; trades convergence speed for memory headroom
```

**3. Reduce `AuthorizationPolicy` and `PeerAuthentication` count**

These are indexed in the push context and evaluated per workload during generation. Consolidate overlapping policies where possible. A single namespace-scoped `AuthorizationPolicy` is cheaper than one per workload.

#### Per-proxy state is the culprit
*Indicated by: memory growing linearly with `pilot_xds` on a replica, not with push frequency or service count.*

**1. Scale out istiod replicas**

The cleanest solution when memory growth is driven purely by proxy count. Each replica of the same revision holds per-proxy state only for the proxies connected to it. (A separate revision would not help here: it duplicates the informer cache and push context.)

**2. Audit zombie connections**

Compare the total connected xDS clients with what you expect. If clients exceed expected, you may have zombie connections from pods that terminated without cleanly closing their gRPC stream. This is common with spot/preemptible nodes:

```bash
# Expected sidecar count (pods with an injected sidecar)
kubectl get pods -A -l security.istio.io/tlsMode=istio --no-headers | wc -l

# Actual connections: list every connected client (istioctl asks istiod directly)
istioctl proxy-status | tail -n +2 | wc -l
```

Or in Prometheus, sum across replicas, because `pilot_xds` is per replica:

```promql
sum(pilot_xds)
```

Remember that `pilot_xds` and `istioctl proxy-status` also count gateways, waypoints, and ztunnels, so compare like with like. (istiod images are distroless, so `kubectl exec ... curl` won't work; use `kubectl port-forward -n istio-system deploy/istiod 15014` and fetch `localhost:15014/metrics` from your machine, or `istioctl x internal-debug syncz` to see per-proxy sync state.)

**3. Increase `PILOT_DEBOUNCE_AFTER` to reduce push context churn**

Frequent full pushes mean the old push context must remain in memory until all in-flight workers finish with it before GC can collect it. Higher debounce reduces the overlap between successive push contexts, lowering peak memory.

---

## Recommended Grafana Dashboard Panels

A minimal istiod monitoring dashboard should include these panels in order of importance:

```
Row 1: Health Summary
  - pilot_proxy_convergence_time (p50, p95, p99) — line chart
  - pilot_total_xds_rejects rate — stat panel (0 is green)
  - sum(pilot_xds) — stat panel (all xDS clients, summed across replicas)

Row 2: Push Pipeline Breakdown
  - pilot_debounce_time p99
  - pilot_pushcontext_init_seconds p99
  - pilot_xds_push_time p99 by xDS type (cds/lds/rds/eds)
  - pilot_proxy_queue_time p99

Row 3: Volume
  - pilot_xds_pushes rate by type (excluding *_senderr)
  - pilot_push_triggers rate by type (full vs endpoint pushes)

Row 4: Resources
  - pilot_services, pilot_virt_services — gauges
  - istiod container CPU % of request
  - istiod container memory working set
```

---

## Summary

| Topic | Key Takeaway |
|-------|-------------|
| **Protocol** | xDS is a persistent gRPC subscription model — push, not poll |
| **Pipeline** | Debounce → push context init (full pushes only) → queue → per-proxy generation → send → ACK/NACK |
| **Performance** | Incremental EDS pushes + xDS cache + `Sidecar` scoping + debounce batching (delta xDS is already on by default) |
| **CPU drivers** | Per-proxy resource generation (proxies × services in scope) dominates in large meshes; certificate signing is minor except during mass restarts |
| **Memory drivers** | Informer cache (🔴 High) scales with cluster size and is duplicated per replica; per-proxy state scales with connections per replica |
| **Push slowdowns** | Full-push churn, per-proxy generation, queue depth, serialization size, NACK rate — each has a distinct fix |
| **Scale limits** | Rough guide: ~5,000 services × 5,000 proxies with scoping and several replicas |
| **Scale trigger** | `pilot_proxy_convergence_time` p99 above target after scoping; scale replicas first, then `discoverySelectors`; revisions are for isolation |
| **Top metric** | `pilot_proxy_convergence_time` — end-to-end from istiod's view (to send); pair it with `pilot_total_xds_rejects` and `istioctl proxy-status` |
| **First fix, always** | Add `Sidecar` scoping — it reduces CPU, memory, push size, and convergence time simultaneously |
