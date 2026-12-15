---
title: "The Definitive Guide to Debugging mTLS in Istio"
date: 2026-01-15
draft: false
tags: ["istio", "mtls", "security", "debugging", "spiffe", "certificates"]
categories: ["security"]
author: "Service Mesh Blog"
description: "Systematic approach to diagnosing mTLS handshake failures, certificate issues, and RBAC policy mismatches in Istio — with runbooks, the right Envoy stats, and the analyzer messages you will actually see."
cover:
  image: ""
  alt: "mTLS Certificate Chain"
  caption: ""
  relative: false
ShowToc: true
TocOpen: false
---

## Why mTLS Debugging is Hard

Mutual TLS failures are notoriously difficult to diagnose because errors surface at multiple layers:

- **Certificate validation** — expired certs, wrong SAN, untrusted CA
- **TLS negotiation** — cipher suite mismatch, protocol version mismatch
- **RBAC policy** — cert is valid but identity is not authorized
- **PeerAuthentication mode** — STRICT vs PERMISSIVE misconfiguration
- **Proxy misconfiguration** — sidecar not injected, wrong port mapping

This guide gives you a systematic runbook to work through each layer.

> **Version note:** Commands and YAML below target current Istio (1.27+). All security resources use `security.istio.io/v1`, which has been the stable API since Istio 1.22.

## Layer 1: Verify the Workload Is in the Mesh

Before debugging mTLS itself, confirm both workloads actually have a data plane. How you check depends on the data plane mode.

### Sidecar mode

Since Istio 1.27, native sidecars are enabled by default on clusters that support them (`ENABLE_NATIVE_SIDECARS`). With native sidecars, `istio-proxy` is injected as an **init container** with `restartPolicy: Always`, not as a regular container. A check that only looks at `.spec.containers` will print just your app on a correctly injected pod, so look at both lists:

```bash
# Regular containers and init containers
kubectl get pod <pod-name> -n <namespace> \
  -o jsonpath='{"containers: "}{.spec.containers[*].name}{"\ninitContainers: "}{.spec.initContainers[*].name}{"\n"}'
# Native sidecar (1.27+ default): istio-proxy appears under initContainers
# Classic sidecar:                istio-proxy appears under containers
```

The simplest way to answer "why was (or wasn't) this pod injected?" is `check-inject`, which evaluates the injection webhooks against the pod's labels:

```bash
istioctl x check-inject -n <namespace> <pod-name>
```

If you check labels by hand, remember there are two ways to enable injection. The namespace label `istio-injection=enabled` is one; revision-based installs use `istio.io/rev=<revision>` instead:

```bash
kubectl get namespace <namespace> -L istio-injection -L istio.io/rev
```

Injection can also be disabled per pod. The `sidecar.istio.io/inject` **label** is the preferred form (the annotation form still works but is older):

```bash
kubectl get pod <pod-name> -n <namespace> -L sidecar.istio.io/inject
# "false" means injection was explicitly disabled for this pod
```

### Ambient mode

Ambient pods have no sidecar at all — mTLS is handled by the node's ztunnel — so "no `istio-proxy` container" is **expected**, not a failure. Check enrolment instead:

```bash
# Namespace (or pod) enrolled in ambient?
kubectl get namespace <namespace> -L istio.io/dataplane-mode
# Expected: ambient

# What ztunnel knows about the workload (protocol should be HBONE)
istioctl ztunnel-config workload | grep <pod-name>
```

The rest of this guide focuses on sidecar mode; in ambient, L4 mTLS issues are debugged from ztunnel's logs and config, and L7 policy lives on waypoints.

## Layer 2: Check PeerAuthentication Policy

The most common mTLS misconfiguration is a `STRICT` PeerAuthentication on a namespace that still has workloads without sidecars.

The important thing to know is that **more than one policy can apply to a workload**, and Istio applies the narrowest one:

1. **Workload-specific** policy (`selector` matches the pod) — wins over everything below. Only workload-specific policies may set **`portLevelMtls`**, which overrides the mode for individual ports.
2. **Namespace-wide** policy (no `selector`) in the workload's namespace.
3. **Mesh-wide** policy — a policy in the **root namespace** (`istio-system` by default) with no `selector`.

If none applies, the mode is `PERMISSIVE`. So listing just the target namespace is not enough — the surprising cases come from a mesh-wide policy in `istio-system` or a workload/port-level override:

```bash
# All policies, including the mesh-wide one in the root namespace
kubectl get peerauthentication --all-namespaces

# Let Istio tell you what applies to a specific pod
istioctl x describe pod <pod-name> -n <namespace>
```

`istioctl x describe pod` reports how the pod's server side and its clients are configured and flags conflicts, for example a pod that enforces mTLS while a DestinationRule makes clients speak plain HTTP.

```yaml
# STRICT mode — all traffic MUST be mTLS
apiVersion: security.istio.io/v1
kind: PeerAuthentication
metadata:
  name: default
  namespace: production
spec:
  mtls:
    mode: STRICT
---
# Workload-level override: STRICT, except a legacy metrics port
apiVersion: security.istio.io/v1
kind: PeerAuthentication
metadata:
  name: legacy-metrics
  namespace: production
spec:
  selector:
    matchLabels:
      app: legacy-app
  mtls:
    mode: STRICT
  portLevelMtls:
    9102:
      mode: PERMISSIVE
```

**Tip**: Start with PERMISSIVE, verify all traffic is mTLS using Kiali or the `connection_security_policy` label on Istio metrics, then switch to STRICT.

## Layer 3: Inspect the Certificate Chain

Use `istioctl` to inspect what certificate a proxy is presenting:

```bash
# Check the cert Envoy is using for workload identity
istioctl proxy-config secret <pod-name>.<namespace>

# Example output:
# RESOURCE NAME     TYPE           STATUS     VALID CERT  SERIAL NUMBER  NOT AFTER                NOT BEFORE
# default           Cert Chain     ACTIVE     true        ...            2026-01-15T12:00:00Z     2026-01-14T12:00:00Z
# ROOTCA            CA             ACTIVE     true        ...            2036-01-13T12:00:00Z     2026-01-13T12:00:00Z
```

Dive deeper to see the full certificate. Select the secret **by name** — the order of `dynamicActiveSecrets` is not guaranteed, and index `[0]` can be `ROOTCA` instead of the workload cert:

```bash
# Dump full cert details of the workload certificate
istioctl proxy-config secret <pod-name>.<namespace> -o json | \
  jq -r '.dynamicActiveSecrets[] | select(.name=="default")
         | .secret.tlsCertificate.certificateChain.inlineBytes' | \
  base64 -d | openssl x509 -text -noout

# Key fields to check:
# Subject Alternative Name: URI:spiffe://cluster.local/ns/<namespace>/sa/<service-account>
# Validity: Not Before / Not After
# Issuer: depends on your CA. With istiod's default self-signed CA it is O=cluster.local;
#         with a plug-in CA, cert-manager/istio-csr, or an external CA you will see that CA's subject.
```

## Layer 4: Real-Time TLS Debugging with Envoy Stats, Access Logs and Logs

Don't start with log grepping — Envoy keeps **counters** for exactly the failures you care about, and they are unambiguous.

### TLS counters

Envoy's TLS stats live under each listener (server side, e.g. the inbound listener) and each cluster (client side):

| Counter | Meaning |
|---------|---------|
| `ssl.connection_error` | Handshake failed (any reason) |
| `ssl.fail_verify_no_cert` | Peer presented no certificate when one was required |
| `ssl.fail_verify_error` | Certificate failed CA verification (untrusted CA, expired, …) |
| `ssl.fail_verify_san` | Certificate verified but SAN didn't match |
| `ssl.handshake` | Successful handshakes |

```bash
kubectl exec <pod-name> -n <namespace> -c istio-proxy -- \
  pilot-agent request GET stats | grep -E 'ssl\.(connection_error|fail_verify|handshake)'
```

If counters you expect are missing, Istio's default stats inclusion list may be filtering them; add them with `proxyStatsMatcher` (e.g. `inclusionRegexps: [".*ssl.*"]`) in the pod's `proxy.istio.io/config` annotation.

Note that a SAN mismatch and an expired/untrusted cert both surface to the *client* as a certificate verification failure; the counters above tell you which one it was.

### Access log fields

The access log shows the outcome of each request. The useful fields are `%RESPONSE_FLAGS%`, `%RESPONSE_CODE_DETAILS%`, and `%UPSTREAM_TRANSPORT_FAILURE_REASON%`. On the client side, a TLS failure toward the upstream shows up in `UPSTREAM_TRANSPORT_FAILURE_REASON` (look for `CERTIFICATE_VERIFY_FAILED`). On the server side, an authorization denial shows `rbac_access_denied_matched_policy[...]` in `RESPONSE_CODE_DETAILS`.

### Debug logs

If you still need logs, raise the level for the relevant loggers. The logger names are lowercase, so grep case-insensitively:

```bash
istioctl proxy-config log <pod-name>.<namespace> --level connection:debug,rbac:debug

kubectl logs <pod-name> -n <namespace> -c istio-proxy -f | grep -iE 'tls|ssl|rbac'
```

For HTTP authorization the RBAC filter logs `enforced allowed, matched policy ...` or `enforced denied, matched policy ...` at debug level, which tells you which policy made the decision. Reset the level afterwards (`--level connection:info,rbac:info`); debug logs are noisy.

## Layer 5: Check AuthorizationPolicy

If the certificate is valid but traffic is being denied, the issue is likely an `AuthorizationPolicy`:

```bash
# List all authorization policies
kubectl get authorizationpolicy --all-namespaces

# Inspect what applies to the workload
kubectl get authorizationpolicy -n <namespace> -o yaml
```

Remember how actions combine: Istio evaluates `CUSTOM` first, then `DENY`, then `ALLOW`. **A matching DENY always wins** — adding an ALLOW policy next to it cannot override it.

A common mistake is building "default deny" out of a catch-all DENY policy:

```yaml
# Problematic: this denies EVERY request to every workload in the namespace,
# and no ALLOW policy can override it.
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: deny-all
  namespace: production
spec:
  action: DENY
  rules:
  - {}   # empty rule matches everything
```

Adding an `allow-frontend` policy next to this changes nothing. The fix is to **delete the DENY policy** and use the documented *allow-nothing* policy instead. An ALLOW policy with an empty spec matches nothing, so requests are denied unless some other ALLOW policy matches them:

```yaml
# Default deny for the namespace: allow nothing...
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: allow-nothing
  namespace: production
spec: {}
---
# ...then allow specific sources explicitly
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: allow-frontend
  namespace: production
spec:
  selector:
    matchLabels:
      app: backend
  action: ALLOW
  rules:
  - from:
    - source:
        principals: ["cluster.local/ns/production/sa/frontend"]
    to:
    - operation:
        methods: ["GET", "POST"]
        ports: ["8080"]
```

Note that `principals` is derived from the peer certificate, so this rule only matches mTLS traffic — another reason to fix Layers 2–4 first.

**What about health probes?** Probes are sent by the **kubelet** (not kube-proxy). With Istio's default probe rewriting, HTTP, TCP and gRPC probes are rewritten to go to the pilot-agent on port 15020 (e.g. `/app-health/<container>/livez`), which then checks the app locally. They therefore never pass through the inbound authorization chain, and neither of the policies above breaks them. If you have turned rewriting off (`sidecar.istio.io/rewriteAppHTTPProbers: "false"`), probes do hit the app port through the sidecar, and both mTLS STRICT and authorization policies apply to them.

## Layer 6: Use `istioctl analyze`

Istio's built-in analyzer catches many common misconfigurations:

```bash
# Analyze a specific namespace
istioctl analyze -n production
```

Messages are identified by stable codes. The ones you'll most often see while debugging mTLS rollouts:

| Code | Name | What it means |
|------|------|---------------|
| IST0101 | `ReferencedResourceNotFound` | A resource refers to something that doesn't exist (e.g. a VirtualService destination host) |
| IST0102 | `NamespaceNotInjected` | The namespace is not enabled for injection |
| IST0103 | `PodMissingProxy` | A pod is missing the Istio proxy |

Note that the analyzer does not specifically correlate PeerAuthentication mode with uninjected pods — you'll get `PodMissingProxy`, and it's up to you to notice that a STRICT policy applies to that namespace. The full list is in the [analyzer message reference](https://istio.io/latest/docs/reference/config/analysis/).

## Quick Reference: Diagnostic Commands

```bash
# Full proxy status overview
istioctl proxy-status

# Check xDS sync for a specific pod
istioctl proxy-status <pod>.<namespace>

# Effective mTLS / policy view for a pod
istioctl x describe pod <pod> -n <namespace>

# Verify DestinationRule TLS settings
kubectl get destinationrule --all-namespaces -o yaml | grep -A5 "tls:"
```

**Testing connectivity through the mesh:** run the client from the **application container** of an injected pod (or from an injected test client such as Istio's `curl` sample), not from the `istio-proxy` container:

```bash
# Good: app container — traffic is redirected through the sidecar and uses mTLS
kubectl exec -it <source-pod> -n <namespace> -c <app-container> -- \
  curl -sv http://myservice.production:8080/health

# Or an injected test client
kubectl exec -it deploy/curl -n <namespace> -- curl -sv http://myservice.production:8080/health
```

Don't use `-c istio-proxy` for this. Processes in that container run as UID 1337, and Istio's iptables rules deliberately exclude that UID from redirection so that Envoy's own traffic isn't looped back to itself. A `curl` from there bypasses Envoy and goes out as plain HTTP. Under STRICT you get a connection reset, which looks like "mTLS is broken". Under PERMISSIVE it succeeds without exercising mTLS at all.

Confirm the result from the access log of the source and destination proxies (response flags and `%UPSTREAM_TRANSPORT_FAILURE_REASON%`) or with `istioctl x describe pod`.

## mTLS Migration Checklist

When migrating a namespace to STRICT mTLS:

- [ ] All pods in the namespace have `istio-proxy` injected (check `initContainers` too) — or are enrolled in ambient
- [ ] You know which mesh-wide, namespace and workload/port-level PeerAuthentication policies apply
- [ ] `PeerAuthentication` is PERMISSIVE while testing
- [ ] No existing `DestinationRule` with `tls.mode: DISABLE`
- [ ] Kubernetes probes are rewritten via pilot-agent (the default, unless `sidecar.istio.io/rewriteAppHTTPProbers: "false"`)
- [ ] External traffic (Ingress Gateway) has appropriate TLS termination config
- [ ] `istioctl analyze` shows no errors
- [ ] Grafana/Kiali show 100% mTLS traffic in the namespace
- [ ] Switch `PeerAuthentication` to STRICT
- [ ] Monitor error rate and `ssl.connection_error` / `ssl.fail_verify_*` counters for 30 minutes

---

*Got a specific mTLS error not covered here? Open an issue or PR.*
