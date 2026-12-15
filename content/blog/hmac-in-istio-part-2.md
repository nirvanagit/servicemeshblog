---
title: "HMAC in Istio: Series 2/2 - Cipher Suites, Debugging, and Performance"
date: 2026-04-11
draft: false
tags: ["hmac", "cryptography", "mtls", "security", "tls", "debugging", "performance"]
categories: ["security"]
author: "Service Mesh Blog"
description: "Series 2/2 of our HMAC series: which cipher suites Istio negotiates and where HMAC really appears, how to pin TLS versions, how to debug handshake and certificate failures, what drives mTLS cost, and how certificate rotation works."
ShowToc: true
TocOpen: false
---

## Where We Left Off

[Part 1](/blog/hmac-in-istio-part-1/) showed that in Istio's mTLS, HMAC lives in the **handshake**: TLS 1.3 derives every key with HKDF (which is HMAC) and authenticates the handshake transcript with an HMAC in the Finished message. Each **record** is protected by an AEAD tag (AES-GCM or ChaCha20-Poly1305), not by a per-record HMAC.

This part turns that into operations: which cipher suites you actually get, how to pin the TLS version, what a failing handshake really looks like, how to debug certificate problems, and what drives the cost of mTLS.

---

## 1. Cipher Suites: Where HMAC Is (and Isn't)

The hash at the end of a cipher suite name is easy to misread as "the HMAC". For modern suites it isn't.

**TLS 1.2 AEAD suites** (what Istio uses when TLS 1.2 is negotiated):

```
ECDHE-RSA-AES256-GCM-SHA384
├─ ECDHE: ephemeral elliptic-curve Diffie-Hellman key exchange
├─ RSA: certificate signature algorithm
├─ AES256-GCM: AEAD record protection (encryption + GHASH tag)
└─ SHA384: hash for the TLS 1.2 PRF (key derivation, Finished)
           NOT a per-record HMAC
```

**TLS 1.2 CBC suites** (legacy, not used by Istio's mesh mTLS by default):

```
AES256-SHA   (or ECDHE-RSA-AES256-SHA)
├─ AES256 in CBC mode for encryption
└─ HMAC-SHA1 on every record, MAC-then-encrypt
   This is the only place a per-record HMAC exists.
```

**TLS 1.3 suites** ([RFC 8446 §B.4](https://www.rfc-editor.org/rfc/rfc8446#appendix-B.4)):

```
TLS_AES_128_GCM_SHA256
TLS_AES_256_GCM_SHA384
TLS_CHACHA20_POLY1305_SHA256
├─ The cipher names the AEAD used for records
└─ The hash is used by HKDF (key schedule) and the Finished HMAC
```

So **record protection with AES-GCM costs the same in TLS 1.2 and TLS 1.3**. TLS 1.3 isn't faster per byte because "it drops HMAC": TLS 1.2 GCM suites never had a per-record HMAC. What TLS 1.3 actually improves:

- **One round trip for a full handshake** instead of two
- **Encrypted handshake**: certificates (and so workload SPIFFE IDs) are no longer visible on the wire
- **A small, AEAD-only cipher set** with forward-secret key exchange always on
- **A simpler, HKDF-based key schedule** with a cleaner security analysis

Inside a mesh, Envoy and ztunnel negotiate TLS 1.3 with each other whenever both sides support it, which in a current mesh is always.

### Checking What Was Negotiated

`istioctl authn tls-check` was removed years ago (around Istio 1.6) and isn't in any supported release. Use these instead:

```bash
# Is mTLS in effect for this pod, and under which policy?
istioctl x describe pod <pod> -n <namespace>

# Which certificate is the proxy using, and is it valid?
istioctl proxy-config secret <pod> -n <namespace>
```

For the negotiated **version and cipher**, look at Envoy's TLS statistics. Every TLS listener and cluster counts handshakes by version, cipher and curve (see Envoy's [TLS statistics](https://www.envoyproxy.io/docs/envoy/latest/configuration/listeners/stats#tls-statistics)). The admin `/stats` endpoint shows all of them:

```bash
kubectl exec -n <namespace> <pod> -c istio-proxy -- \
  pilot-agent request GET stats | grep -E 'ssl\.(versions|ciphers|curves)\.'

# Example lines (names vary with listener/cluster):
# listener.0.0.0.0_15006.ssl.versions.TLSv1.3: 42
# listener.0.0.0.0_15006.ssl.ciphers.TLS_AES_128_GCM_SHA256: 42
```

### Pinning the Minimum TLS Version

`PeerAuthentication` controls only the mTLS **mode** (`STRICT`, `PERMISSIVE`, `DISABLE`). It has no fields for TLS version, cipher suites or session resumption. To require TLS 1.3 for mesh mTLS, set it in [MeshConfig](https://istio.io/latest/docs/reference/config/istio.mesh.v1alpha1/):

```yaml
# IstioOperator / Helm values excerpt
meshConfig:
  meshMTLS:
    minProtocolVersion: TLSV1_3
```

And to require mTLS at all, in a given namespace:

```bash
kubectl apply -n <namespace> -f - <<'YAML'
apiVersion: security.istio.io/v1
kind: PeerAuthentication
metadata:
  name: default
spec:
  mtls:
    mode: STRICT
YAML
```

---

## 2. Session Resumption

Resumption lets a client skip parts of a full handshake on a new connection. What it reuses is often misdescribed:

- **TLS 1.2**: an abbreviated handshake reuses the **master secret** from the earlier session, but both sides send **fresh randoms** and derive **new record keys** from them. The record keys are not "the same session key". The catch is that the master secret is reused, so resumed sessions don't get fresh (EC)DHE: compromising the stored master secret, or the server's session-ticket key, exposes every connection resumed from it.
- **TLS 1.3**: resumption uses a pre-shared key (PSK) derived from the earlier session. With the `psk_dhe_ke` mode, which is what BoringSSL uses, the resumed handshake still runs a fresh (EC)DHE exchange, so **forward secrecy is preserved**.

In a mesh, what resumption saves is mostly the certificate signing and verification work, not a noticeable amount of latency: in-cluster round trips are typically well under a millisecond. And because mesh connections are long-lived and pooled, most requests don't open a new connection at all.

Istio doesn't expose resumption settings through `PeerAuthentication` or `DestinationRule`, so there's no supported Istio knob to "disable" it. With TLS 1.3 and `psk_dhe_ke`, there's also little reason to.

**Forward secrecy**, stated precisely: compromising a **long-term private key** (here, a workload certificate's key) does not let an attacker decrypt **past** sessions, because each session's keys came from ephemeral (EC)DHE values that were thrown away. It's a property of the key exchange, not of keys "expiring".

---

## 3. Debugging Handshake and Certificate Failures

When mTLS fails, it almost always fails **in the handshake**: certificate validation, an identity (SAN) mismatch, or no common protocol version or group. Record-level integrity failures (a bad AEAD tag) are rare inside a cluster, because they need on-path corruption or tampering.

### What a Failure Looks Like to the Client

There is no "403 HMAC verification failed". When a client sidecar can't complete mTLS to an upstream:

- The application gets a **503** from its sidecar.
- The client sidecar's access log shows response flags such as **`UF`** (upstream connection failure), plus **`URX`** if retries were exhausted.
- **`%UPSTREAM_TRANSPORT_FAILURE_REASON%`** carries the TLS error from BoringSSL, for example a string containing `CERTIFICATE_VERIFY_FAILED`.

On the server side, `%DOWNSTREAM_TRANSPORT_FAILURE_REASON%` records why an inbound handshake failed. Add both fields to your access log format if they aren't there.

### Scenario 1: Expired Certificate

An expired certificate fails **certificate validation during the handshake**. The peer that validates it aborts with a `certificate_expired` alert, and BoringSSL reports `CERTIFICATE_VERIFY_FAILED`. The handshake never reaches key derivation, so there's no "mismatched session key" and no MAC failure.

In Istio, workload certificates are short-lived (**24 hours by default**) and rotated automatically by **istio-agent** (or ztunnel), which sends a CSR to istiod and pushes the new certificate to Envoy over SDS. So an expired workload certificate almost always means **rotation stopped**: the agent can't reach istiod on port 15012, istiod's CA is unhealthy, or the CSR is being rejected.

### Scenario 2: Clock Skew

Certificate validity is checked against the local clock. If a node's clock is behind, a freshly issued certificate can look **not yet valid**, and the handshake fails with a certificate validation error. Fix the clocks (see Best Practices below).

### Scenario 3: Identity Mismatch

The certificate is valid, but its SPIFFE identity isn't the one the client expects, for example after a ServiceAccount rename, or with the wrong `subjectAltNames` in a DestinationRule. Envoy counts these under `ssl.fail_verify_san`. `istioctl x describe pod` and the DestinationRule's TLS settings are the place to look.

### Debugging Tools

**1. Envoy TLS statistics.** The useful counters (per listener and per cluster) from Envoy's [TLS statistics](https://www.envoyproxy.io/docs/envoy/latest/configuration/listeners/stats#tls-statistics):

| Stat | Meaning |
|---|---|
| `ssl.handshake` | Successful handshakes |
| `ssl.connection_error` | TLS connection errors, not including failed certificate verifications |
| `ssl.fail_verify_error` | Certificate verification failed (expired, untrusted CA, ...) |
| `ssl.fail_verify_san` | Certificate valid but SAN didn't match |
| `ssl.no_certificate` | Peer sent no certificate |
| `ssl.session_reused` | Resumed sessions |
| `ssl.versions.<version>`, `ssl.ciphers.<cipher>`, `ssl.curves.<curve>` | What was negotiated |

```bash
kubectl exec -n <namespace> <pod> -c istio-proxy -- \
  pilot-agent request GET stats | grep -E 'ssl\.(handshake|connection_error|fail_verify|no_certificate|session_reused)'
```

The admin `/stats` endpoint shows everything. The **Prometheus** endpoint that Istio scrapes includes only a default subset of Envoy stats, so per-listener and per-cluster `ssl.*` stats may not reach Prometheus until you add them with `proxyStatsMatcher`:

```yaml
# Pod annotation (or meshConfig.defaultConfig for the whole mesh)
metadata:
  annotations:
    proxy.istio.io/config: |
      proxyStatsMatcher:
        inclusionRegexps:
        - ".*ssl.*"
```

Check the resulting Prometheus names on your version before writing alerts:

```bash
kubectl exec -n <namespace> <pod> -c istio-proxy -- \
  pilot-agent request GET stats/prometheus | grep ssl_
```

**2. The workload certificate.** `istioctl` shows the certificate Envoy received over SDS, with its validity window:

```bash
istioctl proxy-config secret <pod> -n <namespace>
# Columns include STATUS, VALID CERT, NOT AFTER and NOT BEFORE

# Decode the full chain
istioctl proxy-config secret <pod> -n <namespace> -o json \
  | jq -r '[.dynamicActiveSecrets[] | select(.name == "default")][0].secret.tlsCertificate.certificateChain.inlineBytes' \
  | base64 --decode \
  | openssl x509 -noout -subject -issuer -dates -ext subjectAltName
```

**3. istio-agent and istiod logs.** Certificate requests and rotation are logged by the agent running in the `istio-proxy` container, and by istiod:

```bash
kubectl logs -n <namespace> <pod> -c istio-proxy | grep -iE 'cert|csr|sds'
kubectl logs -n istio-system deploy/istiod | grep -iE 'csr|cert'
```

**4. Envoy debug logging for the TLS path.** Raise only the relevant loggers, and turn them back down afterwards:

```bash
istioctl proxy-config log <pod> -n <namespace> --level connection:debug,conn_handler:debug
# ... reproduce, read `kubectl logs <pod> -c istio-proxy` ...
istioctl proxy-config log <pod> -n <namespace> --level connection:warning,conn_handler:warning
```

**5. Packet capture (last resort).** Application containers usually don't contain tcpdump and lack the capabilities to capture. Use an ephemeral debug container instead, and capture the **application port** (sidecar-to-sidecar mTLS runs on the destination service's port, not 443). The full procedure, including cleanup, is in [Post-Quantum mTLS in Istio](/blog/post-quantum-mtls-istio/#inside-the-mesh-sidecar-mode). In short:

```bash
kubectl debug -n <namespace> <pod> --image=nicolaka/netshoot \
  --profile=netadmin --container=pcap -- sleep 3600

kubectl exec -n <namespace> <pod> -c pcap -- \
  timeout 60 tcpdump -i eth0 -s 0 -U -w - 'tcp port <app-port>' > mtls.pcap
```

Know what you'll see in TLS 1.3: the ClientHello and ServerHello (version, cipher, key-share group) are in the clear, but **the certificates are encrypted**. A `ChangeCipherSpec` record may appear, but in TLS 1.3 it exists only for middlebox compatibility and means nothing. To inspect certificates, use `istioctl proxy-config secret` instead.

### Real-World Debugging Example

An illustrative incident, using the tools above:

```
Symptom: requests from service-a to service-b fail with 503

Step 1: Read the client sidecar's access log
$ kubectl logs <service-a-pod> -c istio-proxy | tail
... 503 UF,URX ... upstream_transport_failure_reason: "...CERTIFICATE_VERIFY_FAILED..."
→ The handshake to service-b failed certificate validation.

Step 2: Check service-b's certificate
$ istioctl proxy-config secret <service-b-pod> -n <ns>
→ NOT AFTER is in the past. The certificate expired and was not rotated.

Step 3: Why didn't istio-agent rotate it?
$ kubectl logs <service-b-pod> -c istio-proxy | grep -iE 'csr|cert'
→ Repeated CSR failures: connection to istiod:15012 timing out.

Step 4: Check the path to istiod and istiod's CA health
- A NetworkPolicy recently applied to service-b's namespace blocks egress
  to istiod on 15012.
- istiod is healthy: citadel_server_success_cert_issuance_count is
  increasing for other workloads.

Fix: allow egress to istiod:15012, then confirm a fresh certificate:
$ istioctl proxy-config secret <service-b-pod> -n <ns>
```

Note what's *not* in the runbook: cert-manager. In a default install, istiod is the CA, and workload certificates never touch cert-manager. (cert-manager is only involved if you deployed [istio-csr](https://cert-manager.io/docs/usage/istio-csr/), or use it to issue the intermediate CA you plug into istiod.)

---

## 4. What Actually Drives the Cost of mTLS

This section used to quote benchmark numbers. They had no reproducible source, so they're gone. Here's what you can rely on instead, and how to measure your own.

### Where the CPU Goes

- **Handshakes**: asymmetric operations (certificate signature, ECDHE) dominate the per-connection cost. That cost is paid per **connection**, not per request, and mesh connections are pooled and long-lived.
- **Record protection**: AES-GCM or ChaCha20-Poly1305 per byte. On modern server CPUs this is cheap compared with the HTTP parsing and proxying Envoy already does.
- **The proxy itself**: an extra hop through two proxies costs far more than the crypto. Istio's own [performance and scalability page](https://istio.io/latest/docs/ops/deployment/performance-and-scalability/) is the reference for sidecar and ambient overhead, with its methodology.

### Hardware Acceleration, Correctly

- **AES-NI** (x86) accelerates **AES**, which makes AES-GCM fast. It does **not** accelerate HMAC-SHA256.
- **SHA-256** is accelerated by the x86 **SHA extensions** (`sha_ni`) and by the **ARMv8 SHA2 instructions**.
- **ARMv8 cores, including AWS Graviton and Apple M-series**, have both the AES and SHA crypto extensions.
- **ChaCha20-Poly1305** is designed to be fast in software. It helps on CPUs **without** AES acceleration. On CPUs with AES-NI or ARMv8 AES, AES-GCM is usually as fast or faster.

Check what a node has:

```bash
# x86
grep -o -w -E 'aes|sha_ni' /proc/cpuinfo | sort -u
# ARM (look for aes, sha2, pmull)
grep -m1 Features /proc/cpuinfo
```

BoringSSL picks the right implementation automatically; there's nothing to configure in Istio.

### Measure It Yourself

If mTLS overhead matters for a workload, measure it in your environment:

- Use a load generator such as [fortio](https://github.com/fortio/fortio) (which Istio's own benchmarks use) or [Nighthawk](https://github.com/envoyproxy/nighthawk).
- Compare plaintext, sidecar mTLS and ambient on the **same** nodes, Istio version and request size.
- Run once **with connection reuse** (the normal mesh case) and once with a **new connection per request** (to isolate handshake cost).
- Record the hardware, Istio/Envoy version, concurrency and payload size alongside the results, so they can be reproduced.

---

## 5. Certificate Lifecycle and Rotation

### The Default Hierarchy

```
istiod (default install, self-signed CA)
├─ Root CA certificate + key, generated by istiod
│  ├─ Stored in the istio-ca-secret Secret in istio-system
│  ├─ The root KEY is what must be protected
│  └─ The root CERTIFICATE is public: it's distributed to every
│     namespace as the istio-ca-root-cert ConfigMap so workloads
│     can verify peers
└─ Workload certificates, signed DIRECTLY by the root (no intermediate)
   ├─ One per workload, carrying its SPIFFE identity
   ├─ 24-hour lifetime by default
   └─ Rotated by istio-agent / ztunnel before expiry
```

For production, most teams **plug in their own CA**: an offline root and a per-cluster intermediate, loaded into istiod via the [`cacerts` secret](https://istio.io/latest/docs/tasks/security/cert-management/plugin-ca-cert/). That's where an intermediate enters the picture.

Workload certificate lifetime is not configured on `PeerAuthentication`. The requested lifetime is the istio-agent setting `SECRET_TTL` (set through `proxyMetadata`, mesh-wide in `meshConfig.defaultConfig` or per pod via the `proxy.istio.io/config` annotation), and istiod caps it at its configured maximum workload certificate TTL.

Rotation doesn't drop connections: new certificates apply to **new** handshakes, and established connections keep running.

### Monitor the CA and Handshakes

istiod exports CA metrics you can alert on:

| Metric | Use |
|---|---|
| `citadel_server_root_cert_expiry_timestamp` | When the root certificate expires (Unix time) |
| `citadel_server_cert_chain_expiry_timestamp` | When istiod's signing chain expires |
| `citadel_server_success_cert_issuance_count` | Successful workload certificate issuances |
| `citadel_server_csr_count` | CSRs received |

Confirm the exact exported names (some exporters add a `_total` suffix to counters) on istiod's monitoring port before relying on them:

```bash
kubectl port-forward -n istio-system deploy/istiod 15014:15014 &
curl -s localhost:15014/metrics | grep citadel_server
```

Example Prometheus rules:

```yaml
groups:
- name: istio-security
  rules:
  - alert: IstioRootCertExpiringSoon
    expr: (citadel_server_root_cert_expiry_timestamp - time()) < 30 * 24 * 3600
    for: 1h
    annotations:
      summary: "Istio root certificate expires in less than 30 days"

  - alert: IstioCertChainExpiringSoon
    expr: (citadel_server_cert_chain_expiry_timestamp - time()) < 30 * 24 * 3600
    for: 1h
    annotations:
      summary: "istiod's signing certificate chain expires in less than 30 days"

  - alert: IstioCertIssuanceStalled
    # CSRs are arriving but none succeed
    expr: |
      sum(rate(citadel_server_csr_count[15m])) > 0
      and sum(rate(citadel_server_success_cert_issuance_count[15m])) == 0
    for: 15m
    annotations:
      summary: "istiod is receiving CSRs but issuing no certificates"
```

For handshake failures, alert on the Envoy `ssl.connection_error` and `ssl.fail_verify_*` counters, once you've exposed them with `proxyStatsMatcher` and confirmed their Prometheus names on your version (see Debugging Tools above). Without that step, an alert on them will never fire.

### Test Rotation in a Non-Production Cluster

There are no per-namespace `istio.default` secrets to delete: since Istio moved to SDS, workload certificates live only in memory in istio-agent and Envoy. To exercise rotation, shorten the certificate lifetime for a test workload and watch it rotate:

```yaml
# Test workload's pod template
metadata:
  annotations:
    proxy.istio.io/config: |
      proxyMetadata:
        SECRET_TTL: "1h"
```

```bash
# Watch the serial number and NOT AFTER change over time
watch -n 60 "istioctl proxy-config secret <pod> -n <namespace>"

# In parallel, confirm traffic keeps flowing
while true; do
  kubectl exec -n <namespace> <client-pod> -c <app-container> -- \
    curl -s -o /dev/null -w '%{http_code}\n' http://service-b:8080/health
  sleep 5
done
```

### Clock Synchronization

Certificate validation depends on node clocks. Check them on the **nodes**, not through `kubectl top` (which reports resource usage, not time):

```bash
# On a node (or via a node debug pod: kubectl debug node/<node> -it --image=ubuntu,
# then run these under chroot /host)
timedatectl          # "System clock synchronized: yes"
chronyc tracking     # offset from the reference clock, if chrony is used
```

Managed node images usually run chrony against the cloud provider's time service. Alert on node clock offset with your node exporter (for example `node_timex_offset_seconds`) rather than discovering skew from failed handshakes.

---

## Summary: Part 2 Key Takeaways

- **Per-record HMAC exists only in legacy CBC suites.** TLS 1.2 GCM suites and all TLS 1.3 suites protect records with an AEAD; the hash in the suite name drives key derivation and the Finished MAC.
- **TLS 1.3's gains are the handshake**: 1-RTT, encrypted certificates, a smaller AEAD-only cipher set. Not cheaper record protection.
- **Pin the version in MeshConfig** (`meshMTLS.minProtocolVersion`); `PeerAuthentication` only sets the mTLS mode.
- **Failures are handshake failures**: expired or not-yet-valid certificates, SAN mismatches. They show up as 503 `UF` with a transport failure reason, not as "HMAC errors".
- **Debug with current tools**: `istioctl x describe pod`, `istioctl proxy-config secret`, Envoy `ssl.*` stats, istio-agent and istiod logs.
- **istiod is the CA by default**: workload certificates are 24h, issued over CSR and delivered via SDS. Monitor `citadel_server_*` metrics.
- **AES-NI speeds up AES-GCM, not HMAC**; ARMv8 has AES and SHA extensions; ChaCha20 helps only without AES hardware.
- **Measure overhead yourself**, with a documented, reproducible setup.

---

## What's Next

- [Part 1/2: HMAC Fundamentals and Istio mTLS](/blog/hmac-in-istio-part-1/)
- This Series 2/2: Operations, debugging and performance

For deeper dives:
- *[Istio Observability: Golden Signals for Security Policies](/blog/istio-observability-control-plane/)* - Monitor control plane and CA metrics
- *[mTLS Debugging Guide](/blog/mtls-debugging-guide/)* - Troubleshoot connection issues
- *[Post-Quantum mTLS in Istio](/blog/post-quantum-mtls-istio/)* - Key exchange, handshake captures and enforcement
