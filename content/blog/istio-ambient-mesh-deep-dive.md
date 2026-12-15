---
title: "Istio Ambient Mesh: A Deep Dive into Ztunnel and Waypoint Proxies"
date: 2026-03-10
draft: false
tags: ["istio", "ambient-mesh", "ztunnel", "envoy", "kubernetes"]
categories: ["traffic-management"]
author: "Service Mesh Blog"
description: "Explore how Istio Ambient Mesh eliminates the sidecar model with per-node Ztunnels and on-demand Waypoint proxies, and what this means for your platform."
cover:
  image: ""
  alt: "Istio Ambient Mesh Architecture"
  caption: ""
  relative: false
ShowToc: true
TocOpen: false
---

## Background: The Sidecar Tax

The classic Istio sidecar model — injecting an Envoy proxy into every pod — has been the dominant service mesh architecture for years. It provides powerful capabilities: mTLS, traffic management, observability. But it comes with real costs:

- **Memory overhead**: Each Envoy sidecar consumes 50–150 MB of RAM
- **CPU tax**: Proxy interception adds latency and burns CPU cycles
- **Operational complexity**: Sidecar lifecycle is tied to pod lifecycle; enrolling a workload or upgrading the data plane requires a pod restart

Istio Ambient Mesh reached Beta in Istio 1.22 and became generally available (stable) in Istio 1.24 (November 2024). It fundamentally changes this model. This post describes ambient as it behaves in current releases (Istio 1.32.x as of December 2026).

## The Ambient Architecture

Ambient introduces a two-layer proxy architecture:

```
┌─────────────────────────────────────────────────────────────┐
│  Kubernetes Node                                             │
│                                                             │
│  ┌──────────┐   ┌──────────┐   ┌──────────┐               │
│  │  Pod A   │   │  Pod B   │   │  Pod C   │               │
│  │ (no sidecar) │ (no sidecar) │ (no sidecar)              │
│  └────┬─────┘   └────┬─────┘   └────┬─────┘               │
│       │              │              │                       │
│       └──────────────┴──────────────┘                      │
│                       │                                     │
│              ┌────────▼────────┐                           │
│              │    Ztunnel      │  ← Layer 4 (per node)     │
│              │  (per node DaemonSet)│                       │
│              └────────┬────────┘                           │
└───────────────────────┼─────────────────────────────────────┘
                        │
              ┌─────────▼─────────┐
              │  Waypoint Proxy   │  ← Layer 7 (typically per namespace)
              │  (Envoy, opt-in)  │
              └───────────────────┘
```

### Ztunnel: The L4 Foundation

Ztunnel is a purpose-built, lightweight Rust proxy deployed as a DaemonSet — one per node. It handles:

- **mTLS establishment** using SPIFFE certificates from the Istiod CA
- **L4 policy enforcement** (authorization by source/destination identity)
- **Transparent traffic interception** via in-pod redirection: the istio-cni node agent sets up iptables rules *inside each enrolled pod's network namespace*, and ztunnel opens its listening sockets inside that namespace (this replaced the earlier node-level and eBPF redirection modes in Istio 1.21)
- **HBONE tunneling** (HTTP-Based Overlay Network Encapsulation)

Crucially, Ztunnel does **not** do L7 processing. It understands TCP flows, not HTTP routes. It is also **not Envoy**: there is no Envoy `config_dump`, and the image is distroless (no shell or `curl`), so `kubectl exec ... curl` does not work. Use `istioctl ztunnel-config` (alias `istioctl zc`) instead:

```bash
# Check Ztunnel pods (one per node)
kubectl get pods -n istio-system -l app=ztunnel

# Inspect what ztunnel knows (the state it received from istiod)
istioctl ztunnel-config workloads
istioctl ztunnel-config services
istioctl ztunnel-config certificates
istioctl ztunnel-config policies
```

### Waypoint Proxies: On-Demand L7

When you need HTTP routing, retries, fault injection, or L7 authorization, you deploy a **Waypoint proxy**: a standard Envoy deployment, usually one per namespace. (Early ambient releases scoped waypoints to a service account; that model was removed in Istio 1.22.)

Deploying a waypoint is only half the job. Traffic goes through it only once a namespace, service, or pod is **enrolled** with the `istio.io/use-waypoint` label. The quickest way to do both:

```bash
# Create a waypoint named "waypoint" in bookinfo and label the namespace to use it
istioctl waypoint apply -n bookinfo --enroll-namespace
```

Or do it by hand with the `Gateway` resource plus the label:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: waypoint
  namespace: bookinfo
  labels:
    istio.io/waypoint-for: service
spec:
  gatewayClassName: istio-waypoint
  listeners:
  - name: mesh
    port: 15008
    protocol: HBONE
```

```bash
# Without this label, the waypoint exists but no traffic uses it,
# and L7 policy and routing silently do not apply
kubectl label namespace bookinfo istio.io/use-waypoint=waypoint
```

The label can be applied at three levels:

- **Namespace**: all services (and pods) in the namespace use the waypoint
- **Service** (or `ServiceEntry`): only traffic addressed to that service uses it, overriding the namespace setting
- **Pod**: traffic addressed directly to the pod (for example, by pod IP) uses it; this needs a waypoint whose `istio.io/waypoint-for` covers workloads

See [Configure waypoint proxies](https://istio.io/latest/docs/ambient/usage/waypoint/) for the full attachment rules.

The key insight: Waypoints only exist when you need them. If your service only needs mTLS and L4 identity, Ztunnel handles it with near-zero overhead. You add a waypoint only for the namespaces or services that require L7 policies.

## Traffic Flow Walkthrough

Here's how a request from Pod A to Service B flows in Ambient mode.

**Without a waypoint (L4 only):**

1. **Pod A** opens a normal TCP connection to Service B's cluster IP
2. The in-pod redirection rules send it to the **ztunnel on Node A**, which is listening inside Pod A's network namespace
3. Ztunnel A picks a Service B endpoint and opens (or reuses) an **HBONE** tunnel: HTTP/2 CONNECT over mTLS to port 15008. Identity is carried by the SPIFFE certificates on that mTLS connection, not by headers
4. The **ztunnel on Node B** terminates the tunnel, enforces L4 `AuthorizationPolicy`, and delivers the connection to Pod B
5. The response flows back over the same connection

**With a waypoint enrolled for Service B:**

1. **Pod A** opens a TCP connection to Service B's cluster IP, and ztunnel A intercepts it as before
2. Ztunnel A sees (from istiod's configuration) that Service B uses a waypoint, so it tunnels to the **waypoint** over HBONE instead of to Pod B. The waypoint decision happens on the *client* side
3. The **waypoint** applies L7 policy: `HTTPRoute` routing, retries, timeouts, L7 `AuthorizationPolicy`, and so on, then picks a Pod B endpoint
4. The waypoint opens an HBONE tunnel to the **ztunnel on Node B**, which delivers the connection to Pod B
5. The response flows back through the same path

## Resource Comparison

Istio's [performance and scalability page](https://istio.io/latest/docs/ops/deployment/performance-and-scalability/) (measured on Istio 1.24, 1,000 HTTP requests per second with 1 KB payloads) gives these per-proxy figures:

| Component | How many | CPU (at 1,000 rps) | Memory | Restart required for data-plane upgrade/enrollment? |
|-----------|----------|--------------------|--------|-----------------------------------------------------|
| Sidecar (Envoy, 2 workers) | One per pod | ~0.20 vCPU | ~60 MB | Yes (pod restart) |
| Ztunnel | One per node | ~0.06 vCPU | ~12 MB | No |
| Waypoint (Envoy, 2 workers) | One per namespace (typical) | ~0.25 vCPU | ~60 MB | No |

How to read this:

- The ambient cost is **not zero**. It moves from per-pod to per-node (ztunnel) and per-namespace (waypoint). The savings grow with pod density: 100 pods on a node pay for 100 sidecars, but share one ztunnel.
- Configuration changes (routes, policies) reach sidecars over xDS **without** a restart in either model. The restart difference is about enrolling workloads and upgrading the data plane.
- Latency depends heavily on payload, protocol, and connection reuse. The Istio page publishes p90/p99 latency charts rather than a single number; L4-only ambient adds the least, and adding a waypoint adds an extra Envoy hop. Measure your own workloads rather than relying on a per-request figure.

## Enabling Ambient Mode

Before installing, check the [platform prerequisites](https://istio.io/latest/docs/ambient/install/platform-prerequisites/). Some platforms (for example GKE, some EKS CNI setups, k3d, minikube) need platform-specific istio-cni values.

```bash
# Waypoints need the Kubernetes Gateway API CRDs, which istioctl does not install.
# Use the Gateway API version supported by your Istio release (see the Istio
# getting-started docs).
kubectl get crd gateways.gateway.networking.k8s.io &> /dev/null || \
  kubectl apply -f https://github.com/kubernetes-sigs/gateway-api/releases/download/<version>/standard-install.yaml

# Install Istio with ambient profile
istioctl install --set profile=ambient

# Label a namespace for ambient
kubectl label namespace bookinfo istio.io/dataplane-mode=ambient

# Verify pods are enrolled: ambient workloads show protocol HBONE
istioctl ztunnel-config workloads -n bookinfo
```

Checking for a missing `istio-proxy` container proves nothing, because pods that are *not* enrolled have no sidecar either. The `HBONE` protocol in ztunnel's workload list is the real signal.

## Limitations to Know

1. **L4 vs L7 policy attachment**: ztunnel *does* enforce L4 `AuthorizationPolicy` per workload via `selector` (source identity, ports, and so on). L7 policy (HTTP methods, paths, headers) must attach to the **waypoint** with `targetRefs`. If you bind an L7 rule to an ambient workload with `selector`, ztunnel cannot evaluate it at L7, so it will not be enforced the way you expect. Check where each policy attaches when migrating from sidecars.
2. **HBONE compatibility**: East-west traffic uses HBONE; ensure firewall rules allow port 15008
3. **Egress**: Ambient egress commonly uses an *egress waypoint*: a waypoint bound to a `ServiceEntry` with the `istio.io/use-waypoint` label, rather than only a classic Envoy egress gateway. See [Configure waypoint proxies](https://istio.io/latest/docs/ambient/usage/waypoint/).
4. **Multicluster**: Ambient multicluster went alpha in Istio 1.27. [Multi-network multicluster reached Beta in Istio 1.29](https://istio.io/latest/blog/2026/ambient-multinetwork-multicluster-beta/); single-network multicluster is still alpha. Check the current docs before relying on it in production.

## When to Choose Ambient

Choose Ambient if:
- You have high pod density and sidecar memory costs are significant
- You want gradual mesh adoption without pod restarts
- Your use case is primarily mTLS + basic L4 policy

Stick with sidecars if:
- You need per-pod L7 telemetry granularity
- Your team is deeply invested in sidecar-specific tooling
- You're on a release older than Istio 1.24 (where ambient became GA); for new deployments, use a currently supported release

## Conclusion

Ambient Mesh represents a maturation of the service mesh concept — separating concerns between L4 connectivity (cheap, always-on) and L7 policy (powerful, on-demand). For most greenfield deployments, it's now the recommended starting point.

---

*Next in the series: Debugging HBONE tunnels with Ztunnel's built-in diagnostics.*
