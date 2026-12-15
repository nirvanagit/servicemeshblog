---
title: "Post-Quantum mTLS in Istio: What Changes, What It Costs, and How to Enforce It"
date: 2026-12-15
draft: false
tags: ["istio", "envoy", "mtls", "security", "post-quantum", "ml-kem", "tls"]
categories: ["security"]
author: "Service Mesh Blog"
description: "Hybrid X25519MLKEM768 key exchange is now a standard and ships in Envoy. Here's what it protects in a mesh, what it does not, how big the handshake gets, and how to verify and enforce it in sidecar and ambient mode."
ShowToc: true
TocOpen: false
---

## Why This Matters Now

Every mTLS connection in your mesh starts with a key exchange, and today that exchange is almost certainly X25519 or P-256. Both rest on elliptic-curve math that a large enough quantum computer could break.

Nobody can do that yet. The threat is that an attacker who **records encrypted traffic today** can decrypt it later, once that becomes possible. This is called *harvest now, decrypt later*. Payment records, health data and credentials crossing your network today may still be sensitive in ten years.

Three things changed in 2026 that make this a practical topic for mesh operators, not just a research one:

1. **The hybrid key exchange became a standard.** [RFC 10024](https://www.rfc-editor.org/rfc/rfc10024) (August 2026) defines `X25519MLKEM768` for TLS 1.3. It combines classical X25519 with ML-KEM-768, the NIST post-quantum KEM.
2. **Envoy offers it by default.** Envoy's BoringSSL build now includes `X25519MLKEM768` in its default ECDH curves for both downstream and upstream connections ([Envoy TLS docs](https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/security/ssl)).
3. **Istio can enforce it.** Recent Istio releases have a compliance policy that rejects classical-only handshakes across the dataplane ([Solo.io write-up](https://www.solo.io/blog/post-quantum-cryptography-istio-what-works-today-how-to-enforce)).

This post covers what post-quantum (PQ) mTLS protects in a mesh, what it costs on the wire, how to check what your proxies actually negotiate, and how to roll out enforcement without breaking clients.

---

## What "Hybrid" Means

A TLS 1.3 handshake does two separate cryptographic jobs:

| Job | Mechanism in mesh mTLS today | Quantum risk |
|---|---|---|
| **Key exchange**: agree on a session key | ECDHE (X25519 / P-256) | **Harvest now, decrypt later.** Recorded traffic can be decrypted in the future. |
| **Authentication**: prove who you are | Certificate signatures (RSA-2048 / ECDSA P-256) | Only matters *at the time of the handshake*. A future attacker cannot go back and impersonate a past connection. |

That is why the industry is fixing key exchange first. Post-quantum certificates (ML-DSA) are bigger, less mature in tooling, and solve a problem that does not exist until a quantum computer does.

The hybrid group runs **both** exchanges and feeds both secrets into the key schedule:

```mermaid
graph LR
    A["Client key_share<br/>X25519 pub (32 B)<br/>+ ML-KEM-768 encaps key (1184 B)"] --> C["Server"]
    C --> B["Server key_share<br/>X25519 pub (32 B)<br/>+ ML-KEM-768 ciphertext (1088 B)"]
    B --> D["Shared secret =<br/>ML-KEM secret ‖ X25519 secret<br/>(64 B) → TLS 1.3 key schedule"]
```

An attacker has to break **both** X25519 and ML-KEM to recover the session key. If ML-KEM turns out to have a flaw, you are no worse off than today. If a quantum computer arrives, ML-KEM still holds.

### Does east-west traffic really need this?

If all of your pod-to-pod traffic stays on one cluster network that you fully control, harvest-now-decrypt-later is a weaker threat, because an attacker must first get a tap inside your network. The case gets much stronger when mesh traffic:

- crosses clusters, regions or clouds through **east-west gateways**,
- runs over networks you don't own (managed Kubernetes, shared VPCs, inter-DC links),
- or arrives at an **ingress gateway** from the internet, which is the most exposed hop.

Many regulators and customers also now ask for a PQ migration plan. "The mesh already does it" is a strong answer.

---

## What It Costs: Handshake Size

The CPU cost of ML-KEM is small. It is fast compared with the signature checks that already happen in every handshake. The noticeable cost is **bytes**.

From RFC 10024:

| | X25519 | X25519MLKEM768 | Difference |
|---|---|---|---|
| Client key share | 32 B | 1216 B | +1184 B |
| Server key share | 32 B | 1120 B | +1088 B |

A typical classical ClientHello is a few hundred bytes and fits in one TCP segment. Adding 1.2 KB pushes it **past a 1460-byte MSS**, so it now spans two segments. In practice, that means:

- **No extra round trips.** TLS 1.3 is still 1-RTT. Both segments go out back to back.
- **Initial congestion window is not a problem.** Ten segments is plenty.
- **Middleboxes are the real risk.** Some load balancers, firewalls and DPI boxes assume the ClientHello fits in one packet and fail when it does not. Browser vendors hit this during their own rollouts. Inside a mesh, you usually own both ends, so this matters most at the **ingress gateway** and any **L4 load balancer in front of it**.

Mesh connections are long-lived and pooled, so the extra bytes are paid per *connection*, not per *request*. For most workloads, the overhead is lost in the noise. If you have short-lived connections, such as CronJobs, serverless-style scale-to-zero, or clients that don't reuse connections, measure it. The verification section below shows how.

---

## Step 1: Find Out What You Negotiate Today

Don't assume. The Envoy default can differ from what your Istio version programs, and the peer has a say too.

### At the ingress gateway

You need **OpenSSL 3.5 or later**, which knows the hybrid group:

```bash
# Offer only the hybrid group
openssl s_client -connect gateway.example.com:443 \
  -groups X25519MLKEM768 -brief </dev/null

# Look for:
#   Negotiated TLS1.3 group: X25519MLKEM768
```

```bash
# Offer only the classical group: shows whether fallback is still allowed
openssl s_client -connect gateway.example.com:443 \
  -groups X25519 -brief </dev/null
```

### Inside the mesh (sidecar mode)

Pod-to-pod mTLS needs a workload certificate, so `s_client` from outside is awkward. Capturing the handshake is simpler. The **ServerHello's `key_share` extension shows the group the server picked**:

```bash
# Ephemeral debug container sharing the pod's network namespace
kubectl debug -it deploy/reviews -n bookinfo \
  --image=nicolaka/netshoot --target=istio-proxy -- \
  tcpdump -i eth0 -s 0 -w /tmp/mtls.pcap 'tcp port 9080'
```

Generate some traffic, copy the file out, and filter on the hybrid group's codepoint, **4588 (0x11EC)**:

```bash
tshark -r mtls.pcap -Y 'tls.handshake.type == 2' \
  -T fields -e ip.src -e ip.dst -e tls.handshake.extensions_key_share_group
```

`4588` means hybrid. `29` (X25519) or `23` (P-256) means classical.

> **Tip:** connections are pooled, so restart the client pod (or wait for the idle timeout) before capturing. Otherwise you may see no handshakes at all.

### Ambient mode

In ambient mode, mTLS between nodes is done by **ztunnel** over HBONE on port **15008**. Capture there instead:

```bash
kubectl debug -it -n istio-system ds/ztunnel \
  --image=nicolaka/netshoot -- \
  tcpdump -i any -s 0 -w /tmp/hbone.pcap 'tcp port 15008'
```

ztunnel is not Envoy. It has its own TLS stack, so its defaults can differ from the sidecars'. Check it separately.

### When handshakes fail

Envoy records why in the access log. Add these fields to your log format if they aren't there already:

```text
%DOWNSTREAM_TRANSPORT_FAILURE_REASON%
%UPSTREAM_TRANSPORT_FAILURE_REASON%
```

A group mismatch usually shows up as a handshake failure alert from the side that couldn't find a common group.

---

## Step 2: Enforce It

Offering the hybrid group protects connections only when **both** sides support it. Otherwise they quietly fall back to X25519. To guarantee PQ protection, you have to *refuse* classical-only handshakes.

Istio does this with a compliance policy on istiod (and on ztunnel in ambient mode):

```bash
# Sidecar mode
istioctl install --set values.pilot.env.COMPLIANCE_POLICY=pqc

# Ambient mode: also set it on ztunnel
istioctl install --set profile=ambient \
  --set values.pilot.env.COMPLIANCE_POLICY=pqc \
  --set values.ztunnel.env.COMPLIANCE_POLICY=pqc
```

Per [Solo.io's write-up](https://www.solo.io/blog/post-quantum-cryptography-istio-what-works-today-how-to-enforce), `pqc` mode:

- **requires TLS 1.3**,
- **allows only `X25519MLKEM768`** for key exchange, so classical-only handshakes are rejected,
- applies to sidecar, waypoint and ztunnel mTLS, **both sides of gateways**, and istiod's xDS server.

The proxy configuration is set at startup, so existing sidecars keep their old settings until restarted:

```bash
kubectl rollout restart deployment -n <namespace>
```

> ⚠️ **Version check.** The value paths above and the minimum Istio version (1.27+ per Solo.io) come from vendor documentation, not upstream Istio docs. Confirm `COMPLIANCE_POLICY` in your Istio version's release notes before relying on it, and read [Red Hat's OpenShift Service Mesh 3.3 PQC docs](https://docs.redhat.com/en/documentation/red_hat_openshift_service_mesh/3.3/html/installing/ossm-pqc-install) if you run OSSM.

### What enforcement breaks

`pqc` mode at the ingress gateway rejects every client that can't do the hybrid group. Before turning it on, list your external clients. Known problems:

- **OpenSSL before 3.5**: curl, Python, Ruby, and older base images that link to it
- **Older Java runtimes**
- **Windows clients** where the hybrid group is not enabled by default
- **Middleboxes** in the path that choke on a two-segment ClientHello

Partners integrating machine-to-machine through your gateway are the most likely to break. Their HTTP client is often years old.

### A safer rollout

```mermaid
graph TD
    A["1. Observe<br/>Capture handshakes, list the groups<br/>actually negotiated per hop"] --> B["2. Upgrade<br/>Istio, base images, OpenSSL ≥ 3.5,<br/>JDKs, partner clients"]
    B --> C["3. Enforce inside the mesh<br/>COMPLIANCE_POLICY=pqc<br/>(you own both ends)"]
    C --> D["4. Enforce at east-west gateways<br/>cross-cluster / cross-cloud hops"]
    D --> E["5. Enforce at ingress last<br/>after external clients are confirmed"]
```

Ordering it this way means you get PQ protection on the hops you fully control first, and save the exposed-but-fragile ingress for last.

**Because `pqc` is a mesh-wide istiod setting, it doesn't stage per hop on its own.** If you need inside-the-mesh enforcement while the ingress still accepts classical clients, consider running the public ingress as a separately managed gateway, or terminating external TLS at a front proxy that you configure on its own.

---

## What PQ Key Exchange Does *Not* Cover

Be honest about the gaps in your threat model. They are also the follow-up work.

1. **Certificates are still classical.** Workload certificates stay RSA-2048 (sidecars) or ECDSA P-256 (ztunnel). That is fine for now, since signatures only need to hold at handshake time, but a stronger classical key is cheap insurance. Solo.io's guide shows `ECC_SIGNATURE_ALGORITHM: ECDSA` with `ECC_CURVE: P384` in `meshConfig.defaultConfig.proxyMetadata`, or `WORKLOAD_RSA_KEY_SIZE: "3072"`.
2. **FIPS conflicts.** If you run a FIPS-validated build, check its certification. At the time of writing, the BoringSSL FIPS module is not certified for any post-quantum algorithm, so "FIPS mode" and "PQ enforced" may not be possible together yet.
3. **Traffic outside the mesh.** Egress to external APIs, database connections that bypass the sidecar, and anything with `PERMISSIVE` mTLS or opt-out annotations are unaffected. Use your [mTLS debugging runbook](/blog/mtls-debugging-guide/) to find plaintext hops first. PQ doesn't help a connection that isn't encrypted at all.
4. **Data at rest.** Recorded TLS is one harvest target. Backups, message queues and object storage encrypted with classical KEKs are another.

---

## Checklist

- [ ] Capture handshakes at ingress, inside the mesh, and on ztunnel. Record the negotiated group for each hop.
- [ ] Upgrade Istio to a version with `COMPLIANCE_POLICY=pqc`, and confirm it in that version's release notes.
- [ ] Inventory external clients. Check OpenSSL, JDK and Windows versions, and partner integrations.
- [ ] Test the ingress path through every load balancer and firewall with a two-segment ClientHello.
- [ ] Enforce inside the mesh, then east-west gateways, then ingress.
- [ ] Restart workloads and re-capture to confirm `4588` is negotiated everywhere.
- [ ] Decide on your FIPS posture and certificate key sizes.
- [ ] Add transport failure reasons to access logs and alert on handshake failures after enforcing.

---

## References

- [RFC 10024: Post-Quantum Traditional (PQ/T) Hybrid Key Agreement Mechanisms for TLS 1.3](https://www.rfc-editor.org/rfc/rfc10024)
- [Envoy: TLS architecture overview (post-quantum key exchange)](https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/security/ssl)
- [Solo.io: Post-Quantum Cryptography in Istio: What Works Today and How to Enforce It](https://www.solo.io/blog/post-quantum-cryptography-istio-what-works-today-how-to-enforce)
- [Red Hat OpenShift Service Mesh 3.3: Post-quantum cryptography](https://docs.redhat.com/en/documentation/red_hat_openshift_service_mesh/3.3/html/installing/ossm-pqc-install)
