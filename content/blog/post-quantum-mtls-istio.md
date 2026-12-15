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

Three things make this a practical topic for mesh operators, not just a research one:

1. **The hybrid key exchange is a standard.** [RFC 10024](https://www.rfc-editor.org/rfc/rfc10024) (August 2026) defines `X25519MLKEM768` for TLS 1.3. It combines classical X25519 with ML-KEM-768, the NIST post-quantum KEM.
2. **Envoy offers it by default.** In current Envoy releases, the default `ecdh_curves` list starts with `X25519MLKEM768`, for both downstream and upstream connections, in regular and FIPS builds ([`TlsParameters` API reference](https://www.envoyproxy.io/docs/envoy/latest/api-v3/extensions/transport_sockets/tls/v3/common.proto), [TLS overview](https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/security/ssl)). Two caveats: older Istio releases ship older Envoys with older defaults, and **what counts is what Istio programs**. A compliance policy overrides the Envoy default everywhere. `meshConfig.tlsDefaults.ecdhCurves` can override it too, but only for non-mesh TLS (gateway `SIMPLE`/`MUTUAL` servers and DestinationRule `SIMPLE`/`MUTUAL` origination): the [MeshConfig reference](https://istio.io/latest/docs/reference/config/istio.mesh.v1alpha1/) says `tlsDefaults` covers all traffic except `ISTIO_MUTUAL`, and that mesh mTLS does not respect ECDH curves.
3. **Istio can enforce it.** Since [Istio 1.27](https://istio.io/latest/news/releases/1.27.x/announcing-1.27/change-notes/), `COMPLIANCE_POLICY=pqc` rejects classical-only handshakes across the dataplane. Every [currently supported release](https://istio.io/latest/docs/releases/supported-releases/) has it.

This post covers what post-quantum (PQ) mTLS protects in a mesh, what it costs on the wire, how to check what your proxies actually negotiate, and how to roll out enforcement without breaking clients.

---

## What "Hybrid" Means

A TLS 1.3 handshake does two separate cryptographic jobs:

| Job | Mechanism in mesh mTLS today | Quantum risk |
|---|---|---|
| **Key exchange**: agree on a session key | ECDHE (X25519 / P-256) | **Harvest now, decrypt later.** Recorded traffic can be decrypted in the future. |
| **Authentication**: prove who you are | Certificate signatures (RSA-2048 / ECDSA P-256) | Only matters *at the time of the handshake*. A future attacker cannot go back and impersonate a past connection. |

That is why the industry is fixing key exchange first. Post-quantum certificates (ML-DSA) are bigger, less mature in tooling, and solve a problem that does not exist until a quantum computer does.

The hybrid group runs **both** exchanges and feeds both secrets into the key schedule. For historical reasons, `X25519MLKEM768` puts the **ML-KEM part first** on the wire and in the shared secret:

```mermaid
graph LR
    A["Client key_share<br/>ML-KEM-768 encaps key (1184 B)<br/>‖ X25519 pub (32 B)"] --> C["Server"]
    C --> B["Server key_share<br/>ML-KEM-768 ciphertext (1088 B)<br/>‖ X25519 pub (32 B)"]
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

## What It Costs: Handshake Size (and Sometimes a Round Trip)

The CPU cost of ML-KEM is small. It is fast compared with the signature checks that already happen in every handshake. The noticeable cost is **bytes**.

From RFC 10024:

| | X25519 | X25519MLKEM768 | Difference |
|---|---|---|---|
| Client key share | 32 B | 1216 B | +1184 B |
| Server key share | 32 B | 1120 B | +1088 B |

A typical classical ClientHello is a few hundred bytes and fits in one TCP segment. Adding 1.2 KB pushes it **past a 1460-byte MSS**, so it now spans two segments. In practice, that means:

- **No extra round trip when the client sends the hybrid share up front.** TLS 1.3 stays 1-RTT, and both segments go out back to back. Envoy-to-Envoy connections inside the mesh fall in this case, because both sides list `X25519MLKEM768` first.
- **One extra round trip when it doesn't.** A client that *supports* the hybrid group but only sent an X25519 key share gets a **HelloRetryRequest** from a server that prefers or requires the hybrid group, which is exactly what `pqc` mode does. The client then resends its ClientHello with the right share, costing a full RTT. You will mostly see this from external clients at the ingress.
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

Pod-to-pod mTLS needs a workload certificate, so `s_client` from outside is awkward. Capturing the handshake is simpler. The **ServerHello's `key_share` extension shows the group the server picked**.

All containers in a pod share one network namespace, so an ephemeral debug container sees the same traffic as the sidecar. It does need packet-capture capabilities (`NET_ADMIN`/`NET_RAW`), which is what `--profile=netadmin` grants. Namespaces that enforce the **Baseline or Restricted** Pod Security Standard will reject it, and so will a policy engine such as Kyverno or Gatekeeper that blocks added capabilities. You may need a temporary exception, or a non-production cluster.

Pick the pod that **receives** the traffic you care about, then attach a long-running debug container with a known name:

```bash
POD=$(kubectl get pod -n bookinfo -l app=reviews -o jsonpath='{.items[0].metadata.name}')

kubectl debug -n bookinfo "$POD" --image=nicolaka/netshoot \
  --profile=netadmin --container=pcap -- sleep 3600
```

Then stream the capture straight to your machine. Don't pass `-t`: a TTY would corrupt the binary output. Without a TTY, Ctrl-C only stops your local `kubectl exec`, and tcpdump can keep running in the pod, so **bound the capture** with a time limit:

```bash
kubectl exec -n bookinfo "$POD" -c pcap -- \
  timeout 60 tcpdump -i eth0 -s 0 -U -w - 'tcp port 9080' > mtls.pcap
# generate some traffic, then wait for the 60 seconds to run out
```

Running `sleep 3600` as the container's main process keeps it alive between captures for up to an hour. If tcpdump were the main process, stopping it would end the container, and the capture would be lost with it. The one-hour limit is deliberate: the debug container stops on its own even if you forget to clean up. Once it has stopped, the name `pcap` stays taken on that pod, so a later capture needs a different `--container` name or a fresh pod.

**Clean up when you're done.** Ephemeral containers can't be removed from a pod, and you can't reliably stop this one from inside: `sleep` is the first process in its container, and Linux ignores signals to that process unless it has set a handler, which `sleep` hasn't. So `kill 1` does nothing. Delete the pod and let its Deployment recreate it:

```bash
kubectl delete pod -n bookinfo "$POD"
```

If you can't delete the pod, the container exits when the hour runs out. Check it has stopped:

```bash
kubectl get pod -n bookinfo "$POD" \
  -o jsonpath='{.status.ephemeralContainerStatuses[?(@.name=="pcap")].state}'
```

Filter the file on the hybrid group's codepoint, **4588 (0x11EC)**. Port 9080 isn't a port Wireshark associates with TLS, so tell tshark to decode it as TLS. Otherwise the filter can silently return nothing:

```bash
tshark -r mtls.pcap -d tcp.port==9080,tls -Y 'tls.handshake.type == 2' \
  -T fields -e ip.src -e ip.dst -e tls.handshake.extensions_key_share_group \
  -e tls.handshake.extensions_key_share_selected_group
```

`4588` means hybrid. `29` (X25519) or `23` (P-256) means classical.

A HelloRetryRequest is also handshake type 2, so this filter catches those too. An HRR's `key_share` carries only the group the server is asking for, so Wireshark puts it in the *selected group* field (the last column) and leaves the regular group column empty. The same server sending two type-2 messages on one connection means a retry happened. Counting retries is a useful signal on its own: it tells you which clients pay the extra round trip.

> **Tip:** connections are pooled, so restart the client pod (or wait for the idle timeout) before capturing. Otherwise you may see no handshakes at all.

### Ambient mode

In ambient mode, mTLS between nodes is done by **ztunnel** over HBONE on port **15008**. Ambient uses in-pod traffic redirection (the default since Istio 1.21), so ztunnel opens its HBONE sockets **inside each workload pod's network namespace**, not in its own. A capture taken in the ztunnel pod will not show mesh traffic.

Capture port 15008 on the **workload pod** instead, using the same debug-container steps as above:

```bash
kubectl exec -n bookinfo "$POD" -c pcap -- \
  timeout 60 tcpdump -i eth0 -s 0 -U -w - 'tcp port 15008' > hbone.pcap

# decode HBONE's port as TLS when filtering
tshark -r hbone.pcap -d tcp.port==15008,tls -Y 'tls.handshake.type == 2' \
  -T fields -e ip.src -e ip.dst -e tls.handshake.extensions_key_share_group \
  -e tls.handshake.extensions_key_share_selected_group
```

Clean up the debug container afterwards, as in the sidecar section.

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

[Istio 1.27 added](https://istio.io/latest/news/releases/1.27.x/announcing-1.27/change-notes/) a `pqc` value for `COMPLIANCE_POLICY`. 1.27 itself is now out of support, so use a [supported release](https://istio.io/latest/docs/releases/supported-releases/). In ambient mode it must be set on **both istiod and ztunnel**.

**Prerequisite: every client of this istiod must be PQ-capable first.** `pqc` also applies to istiod's own xDS server. Once istiod enforces it, any proxy or ztunnel whose TLS stack can't offer `X25519MLKEM768` loses its xDS connection, and with it config updates. That includes older data-plane revisions left behind during a canary upgrade, and proxies in remote clusters (primary-remote or multi-primary) that connect to this istiod. Check versions before flipping the switch:

```bash
# The VERSION column shows the proxy version of every connected proxy and ztunnel
istioctl proxy-status
```

Then enable it:

```bash
# Sidecar mode
istioctl install --set values.pilot.env.COMPLIANCE_POLICY=pqc

# Ambient mode: also set it on ztunnel
istioctl install --set profile=ambient \
  --set values.pilot.env.COMPLIANCE_POLICY=pqc \
  --set values.ztunnel.env.COMPLIANCE_POLICY=pqc
```

Per the Istio change notes, `pqc` mode:

- **requires TLS 1.3**, with only the `TLS_AES_128_GCM_SHA256` and `TLS_AES_256_GCM_SHA384` cipher suites,
- **allows only `X25519MLKEM768`** for key exchange, so classical-only handshakes are rejected,
- applies to mTLS between Envoy proxies and ztunnels, **regular TLS on both sides of Envoy proxies** (gateways included), and istiod's xDS server.

The proxy configuration is set at startup, so existing proxies keep their old settings until restarted. Restart **every** workload type that runs a proxy, not just Deployments:

```bash
kubectl rollout restart deployment -n <namespace>
kubectl rollout restart statefulset -n <namespace>
kubectl rollout restart daemonset -n <namespace>
```

Don't forget gateways in their own namespaces (for example `istio-ingress`), ambient **waypoints** (Deployments created for a `Gateway` resource with the `istio-waypoint` class), and, in ambient mode, the ztunnel DaemonSet itself. Re-run the captures from Step 1 afterwards rather than assuming.

For walkthroughs, see [Solo.io's write-up](https://www.solo.io/blog/post-quantum-cryptography-istio-what-works-today-how-to-enforce) and, on OpenShift Service Mesh, [Red Hat's OSSM 3.3 PQC docs](https://docs.redhat.com/en/documentation/red_hat_openshift_service_mesh/3.3/html/installing/ossm-pqc-install).

### What enforcement breaks

`pqc` mode at the ingress gateway rejects every client that can't do the hybrid group. Before turning it on, list your external clients. Known problems:

- **Java on any current LTS (17, 21, 25).** JSSE gets `X25519MLKEM768` only in **JDK 27** ([JEP 527](https://openjdk.org/jeps/527)). Most Java clients in production today will be rejected.
- **Go before 1.24.** From 1.24, `crypto/tls` offers `X25519MLKEM768` by default.
- **Anything that links OpenSSL before 3.5**: curl, Python, Node.js, Ruby, and older base images. Their support depends on the OpenSSL they link, not the language version.
- **Windows clients** where the hybrid group is not enabled by default
- **Middleboxes** in the path that choke on a two-segment ClientHello

Partners integrating machine-to-machine through your gateway are the most likely to break. Their HTTP client is often years old.

### A safer rollout

**The constraint comes first: `COMPLIANCE_POLICY` is an istiod-wide setting.** Turning on `pqc` enforces it on every proxy that istiod configures, **gateways included**, in the same step. You can't stage it hop by hop with that one switch. If you need the mesh enforced while the public edge still accepts classical clients, you have to separate the edge first:

- **Terminate external TLS in front of the mesh.** A front proxy or cloud load balancer that you configure separately takes classical TLS from clients and opens PQ connections into the mesh. This is the simplest option. Its **upstream** (backend) TLS to the gateway must itself offer `X25519MLKEM768`, or an enforcing gateway rejects it. Some load balancers support PQ on the client-facing listener before the backend side, so check your provider's docs and confirm with a capture on the gateway pod, as in Step 1.
- **Run the public ingress under a separate control-plane revision** without `pqc`. Its connections into an enforcing mesh only work if its Envoy still *offers* the hybrid group. The gateway-to-mesh hop is `ISTIO_MUTUAL`, which `meshConfig.tlsDefaults.ecdhCurves` doesn't touch, so this depends only on that revision's Envoy defaults: it must be new enough to include `X25519MLKEM768`. If it isn't, the mesh rejects gateway traffic. Verify with a capture before relying on it, since you are deliberately running mixed policies.

```mermaid
graph TD
    A["1. Observe<br/>Capture handshakes, list the groups<br/>actually negotiated per hop"] --> B["2. Upgrade<br/>Every proxy, ztunnel and remote cluster<br/>to a supported Istio (1.27+), base images, OpenSSL ≥ 3.5,<br/>Go ≥ 1.24, JDK 27, partner clients"]
    B --> C["3. Decide the edge<br/>Front proxy or separate gateway revision<br/>if external clients still need classical TLS"]
    C --> D["4. Enforce in the mesh<br/>COMPLIANCE_POLICY=pqc<br/>(applies to every istiod-managed proxy)"]
    D --> E["5. Tighten the edge<br/>Require PQ at the front proxy, or move the<br/>gateway onto the pqc revision, once<br/>external clients are confirmed"]
```

If every external client is already PQ-capable, skip step 3 and enforce everything at once.

---

## What PQ Key Exchange Does *Not* Cover

Be honest about the gaps in your threat model. They are also the follow-up work.

1. **Certificates are still classical.** Workload certificates stay RSA-2048 (sidecars) or ECDSA P-256 (ztunnel). That is fine for now, since signatures only need to hold at handshake time. You can raise the classical margin, for example with `ECC_SIGNATURE_ALGORITHM: ECDSA` and `ECC_CURVE: P384`, or `WORKLOAD_RSA_KEY_SIZE: "3072"` in `meshConfig.defaultConfig.proxyMetadata`. Be clear about what that buys: **P-384 and RSA-3072 fall to a quantum computer just like the defaults.** They add classical strength only. The real PQ follow-up is ML-DSA certificates. Also, `proxyMetadata` configures istio-agent (sidecars and gateways), so it does **not** change ztunnel's certificate requests in ambient mode.
2. **FIPS conflicts.** `fips-140-2` and `pqc` are separate `COMPLIANCE_POLICY` values, so you pick one, and `pqc` allows only `X25519MLKEM768`. Red Hat documents that PQC is **not available on OpenShift clusters running in FIPS mode**. If you need both, check your platform's current certification status. Note that RFC 10024 also defines `SecP256r1MLKEM768`, built on a NIST curve, which is often seen as an easier fit for FIPS. Istio's `pqc` mode does not allow it.
3. **Traffic outside the mesh.** Egress to external APIs, database connections that bypass the sidecar, and anything with `PERMISSIVE` mTLS or opt-out annotations are unaffected. Use your [mTLS debugging runbook](/blog/mtls-debugging-guide/) to find plaintext hops first. PQ doesn't help a connection that isn't encrypted at all.
4. **Data at rest.** Recorded TLS is one harvest target. Backups, message queues and object storage encrypted with classical KEKs are another.

---

## Checklist

- [ ] Capture handshakes at ingress, inside the mesh, and on HBONE (port 15008, in the workload pod). Record the negotiated group for each hop.
- [ ] Upgrade to a supported Istio release (1.27+ for `pqc`). Confirm with `istioctl proxy-status` that every proxy, ztunnel and remote cluster connected to istiod runs it.
- [ ] Inventory external clients. Check JDK, Go, OpenSSL and Windows versions, and partner integrations.
- [ ] Test the ingress path through every load balancer and firewall with a two-segment ClientHello.
- [ ] Decide how the edge handles classical clients *before* enabling `pqc`, since it applies to gateways too.
- [ ] Enforce, restart every proxy-bearing workload (Deployments, StatefulSets, DaemonSets, gateways, waypoints, ztunnel), and re-capture to confirm `4588` is negotiated everywhere.
- [ ] Decide on your FIPS posture, and plan for ML-DSA certificates.
- [ ] Add transport failure reasons to access logs and alert on handshake failures after enforcing.

---

## References

- [RFC 10024: Post-Quantum Traditional (PQ/T) Hybrid Key Agreement Mechanisms for TLS 1.3](https://www.rfc-editor.org/rfc/rfc10024)
- [Istio 1.27.0 change notes (`COMPLIANCE_POLICY=pqc`)](https://istio.io/latest/news/releases/1.27.x/announcing-1.27/change-notes/)
- [Envoy `TlsParameters` API reference (`ecdh_curves` defaults)](https://www.envoyproxy.io/docs/envoy/latest/api-v3/extensions/transport_sockets/tls/v3/common.proto)
- [Envoy: TLS architecture overview](https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/security/ssl)
- [JEP 527: Post-Quantum Hybrid Key Exchange for TLS 1.3](https://openjdk.org/jeps/527)
- [Solo.io: Post-Quantum Cryptography in Istio: What Works Today and How to Enforce It](https://www.solo.io/blog/post-quantum-cryptography-istio-what-works-today-how-to-enforce)
- [Red Hat OpenShift Service Mesh 3.3: Post-quantum cryptography](https://docs.redhat.com/en/documentation/red_hat_openshift_service_mesh/3.3/html/installing/ossm-pqc-install)
