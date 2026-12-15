---
title: "Tamper Detection at the Istio Gateway Layer"
date: 2026-04-11
draft: false
tags: ["tamper-detection", "security", "gateway", "istio", "validation", "jwt", "mtls"]
categories: ["security"]
author: "Service Mesh Blog"
description: "Learn how to detect and prevent tampering of incoming traffic at the Istio Gateway layer using mTLS, JWT validation, signed requests via ext_authz, and authorization policies — with a realistic threat model."
ShowToc: true
TocOpen: false
---

## What is Tamper Detection?

**Tamper detection** is the ability to identify when data has been modified, either by an attacker or accidentally. At the Istio Gateway, it means verifying that the things a request *claims* are true: its token, its signature, its headers. Only then do they get to influence what your services do.

### Start With the Right Threat Model

It's tempting to picture an attacker sitting on the wire, rewriting requests in flight. Between a client and your gateway, **TLS already prevents that**. Every TLS 1.3 record, and every TLS 1.2 record with a modern cipher suite, is protected with an AEAD cipher. An on-path attacker who flips a bit gets a failed record and a torn-down connection, not a modified request.

The adversaries that matter at the gateway are different:

1. **The client itself.** It can be authenticated or anonymous, malicious or compromised. It holds a valid TLS session and can send *any* bytes it wants: forged claims, headers your backends trust, replayed requests, edited bodies.
2. **Anything that terminates TLS before your gateway.** CDNs, external load balancers, API proxies and partner integrations see plaintext. If a request crosses one of them, TLS between the client and you no longer proves the payload is what the client sent.
3. **Stolen artifacts.** Leaked tokens, and captured signed requests that get replayed later.

So gateway "tamper detection" is really about **end-to-end integrity and authenticity of application-level artifacts**: tokens signed by your IdP, requests signed by the client, nonces that can only be used once. Plus the discipline of **never trusting client-controlled input as if it came from you**.

```
Internet Traffic
      ↓ (untrusted client; TLS protects the pipe, not the intent)
┌─────────────────┐
│ Istio Gateway   │ ← Verify tokens, signatures, nonces; strip trust headers
│ (EntryPoint)    │
└────────┬────────┘
         ↓
┌─────────────────┐
│ Internal Mesh   │ ← Protected by mTLS only if PeerAuthentication is STRICT
│ Services        │   (the default is PERMISSIVE, which also accepts plaintext)
└─────────────────┘
```

**Key benefits of gateway-level checks:**

1. **Reject forged or replayed requests early**, before they reach business logic
2. **One enforcement point** for cross-cutting checks instead of re-implementing them in every service
3. **Consistent logging** of rejected requests for detection and forensics
4. **Compliance**: many standards require integrity controls at entry points

> **Version note:** YAML uses `networking.istio.io/v1` and `security.istio.io/v1`. Examples target the classic `istio: ingressgateway` deployment via `selector`. For a Gateway API `Gateway`, attach the same policies with `targetRefs`.

---

## Tamper Detection Mechanisms

Istio provides several mechanisms, each protecting against a different attack.

### 1. mTLS with Client Certificates

**What it does:** Authenticates the *client* during the TLS handshake, before any HTTP is processed. Only clients holding a private key for a certificate issued by your CA can connect.

```
Client with cert          Istio Gateway
   │                            │
   │ TLS ClientHello            │
   ├───────────────────────────>│
   │                            │
   │ ServerHello + Cert         │
   │<───────────────────────────│
   │                            │
   │ ClientCertificate          │
   │ + CertificateVerify        │
   ├───────────────────────────>│ ← Gateway validates chain, validity, SAN, CRL
   │                            │
   │ Handshake complete         │
   │                            │
   │ Encrypted request          │
   ├───────────────────────────>│ (AEAD-protected records)
```

**Gateway Configuration with mTLS:**

```yaml
apiVersion: networking.istio.io/v1
kind: Gateway
metadata:
  name: api-gateway
  namespace: istio-system
spec:
  selector:
    istio: ingressgateway
  servers:
  - port:
      number: 443
      name: https
      protocol: HTTPS
    tls:
      mode: MUTUAL               # Require client certificates
      credentialName: api-gateway-mtls
      # Only accept client certs with one of these SANs (requires MUTUAL)
      subjectAltNames:
      - "spiffe://partner.example.com/payments-client"
      - "payments-client.partner.example.com"
    hosts:
    - "api.example.com"
```

**What the `credentialName` secret must contain.** For `MUTUAL`, the secret needs the server certificate and key **and** the CA used to verify clients. Optionally it also holds a certificate revocation list. The secret lives in the gateway's namespace:

```bash
kubectl create -n istio-system secret generic api-gateway-mtls \
  --from-file=tls.crt=server.crt \
  --from-file=tls.key=server.key \
  --from-file=ca.crt=client-ca.crt \
  --from-file=ca.crl=client-ca.crl      # optional: revoked client certs
```

Alternatively, put the CA in a separate secret named `<credentialName>-cacert`. Without a CA, there is nothing to verify client certificates against.

The gateway then checks:
1. The client cert chains to a CA in `ca.crt`
2. The cert is within its validity period
3. Its SAN matches `subjectAltNames`, if set. Without this, *any* cert from that CA is accepted.
4. It is not listed in `ca.crl`, if provided. Without a CRL, a stolen client cert stays valid until it expires, so keep client cert lifetimes short.

**Attack Prevention:**

```
Attacker without valid cert:
┌─────────────┐         ┌──────────────┐
│ Attacker    │         │ Istio Gate   │
│ (no cert)   │         │              │
└──────┬──────┘         └──────┬───────┘
       │ TLS ClientHello       │
       ├──────────────────────>│
       │                       │
       │ ServerHello           │
       │<──────────────────────│
       │                       │
       │ ClientCertificate     │
       │ (self-signed, fake)   │
       ├──────────────────────>│
       │                       │ Verify cert:
       │                       │ ✗ Not signed by trusted CA
       │                       │
       │ TLS Alert             │
       │<──────────────────────│ (connection rejected)
```

**Limitations:**

- Requires all clients to have certificates, which is difficult for browsers and many third-party integrations
- Certificate issuance, rotation and revocation overhead
- It proves *who* connected, not that the request content is legitimate, and it doesn't survive a TLS-terminating proxy in front of the gateway

---

### 2. JWT Signature Validation with RequestAuthentication

**What it does:** Verifies that a JWT was issued by your identity provider and that its header and payload haven't been modified since.

```
Client                    Istio Gateway
   │                            │
   │ HTTP Request               │
   │ + JWT token                │
   ├───────────────────────────>│
   │                            │ RequestAuthentication:
   │                            │ 1. Extract JWT from header
   │                            │ 2. Look up the key by "kid" in the JWKS
   │                            │ 3. Verify signature with the PUBLIC key
   │                            │ 4. Check iss, aud, exp/nbf
   │                            │
   │ If valid: claims become    │
   │ request.auth.* attributes  │
```

**Gateway Configuration with JWT:**

```yaml
apiVersion: security.istio.io/v1
kind: RequestAuthentication
metadata:
  name: jwt-auth
  namespace: istio-system  # Gateway namespace
spec:
  selector:
    matchLabels:
      istio: ingressgateway  # Apply to ingress gateway
  jwtRules:
  - issuer: "https://auth.example.com"
    jwksUri: "https://auth.example.com/.well-known/jwks.json"
    audiences:
    - "api.example.com"
```

**How JWT Detects Tampering:**

Tokens validated against a public `jwksUri` use an **asymmetric** algorithm: RS256 (RSA with SHA-256), PS256, or ES256 (ECDSA P-256 with SHA-256).

```
Normal JWT:
base64url(header).base64url(payload).base64url(signature)

Issuer (signing):
  signature = Sign(issuer_PRIVATE_key, header.payload)     e.g. RS256 / ES256

Gateway (verification):
  1. Take the received header.payload bytes
  2. Verify(issuer_PUBLIC_key from JWKS, header.payload, signature)
  3. Any change to header or payload → verification fails → 401

Why can't the attacker forge a signature?
- Creating a valid signature requires the issuer's PRIVATE key
- The JWKS only publishes PUBLIC keys, which can verify but not sign
```

> **Don't confuse this with HS256.** HS256 is HMAC-SHA256, a *symmetric* MAC: the same secret both creates and verifies the tag, so whoever can verify can also forge. HS* tokens must never be verified with a key from a public JWKS. If an `oct` (symmetric) key were ever published at your `jwksUri`, anyone could mint valid tokens. Also watch for **algorithm confusion**: a verifier that trusts the token's `alg` header could be tricked into treating an RSA public key as an HMAC secret. Make sure your IdP publishes only asymmetric keys (`kty: RSA` / `EC`) with an explicit `alg`, and reject HS* tokens wherever a public JWKS is used.

**Example Attack and Prevention:**

```
Original JWT (header decodes to {"alg":"RS256","typ":"JWT","kid":"key-2026-04"}):
eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCIsImtpZCI6ImtleS0yMDI2LTA0In0.
eyJzdWIiOiJhbGljZSIsInJvbGUiOiJ2aWV3ZXIifQ.          ← {"sub":"alice","role":"viewer"}
<RS256 signature>

Attacker edits the payload and re-encodes it:
eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCIsImtpZCI6ImtleS0yMDI2LTA0In0.
eyJzdWIiOiJhbGljZSIsInJvbGUiOiJhZG1pbiJ9.            ← {"sub":"alice","role":"admin"}
<same RS256 signature>  ← Old signature, still there

Gateway verification:
1. RSA-verify(public key "key-2026-04", header.modified_payload, signature)
2. ✗ Verification fails → 401 Unauthorized
3. ✗ Privilege escalation prevented
```

**Limitations:**

- Requires clients to obtain JWTs from a trusted issuer
- Protects the token's claims only. It says nothing about the request body, path or other headers.
- A *stolen* token is still valid until `exp`. Signatures detect modification, not theft.
- Clock skew can cause false rejections

---

### 3. AuthorizationPolicy with Claim Validation

**What it does:** After RequestAuthentication has verified the token, AuthorizationPolicy enforces rules on its claims.

```yaml
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: api-authz
  namespace: istio-system
spec:
  selector:
    matchLabels:
      istio: ingressgateway
  action: ALLOW
  rules:
  - from:
    - source:
        requestPrincipals: ["https://auth.example.com/*"]  # Verified JWT from this issuer
    to:
    - operation:
        methods: ["GET"]
        paths: ["/api/v1/data"]
    when:
    - key: request.auth.claims[role]
      values: ["viewer", "editor"]  # Only these roles allowed
    - key: request.auth.claims[org]
      values: ["acme-corp"]  # Only this org
```

Some notes on what *not* to put here:

- **Don't add `request.auth.claims[exp]`, `iat` or other numeric claims.** Claim matching only supports claims of type string or list of string, so a numeric claim is not something you can reliably match, and the rule may simply never match. Expiry is already enforced by RequestAuthentication.
- **Don't add `request.auth.claims[aud]`.** RequestAuthentication's `audiences` already rejects tokens for other audiences.
- **Require `requestPrincipals`.** RequestAuthentication accepts requests *without* a token (they just have no identity). It's this `from.source.requestPrincipals` that turns "no token" into a 403.

Claim conditions are an authorization control, not a tamper-detection one. A modified token never gets this far, because it fails signature verification with a 401. What claim rules add is limiting what a *legitimately signed* token may do.

---

### 4. Custom Validation with ext_authz

**What it does:** For integrity checks that go beyond the token, such as signed request bodies or one-time nonces, delegate the decision to an external authorization server.

Register the provider in your **install configuration**, either IstioOperator `spec.meshConfig` or the istiod Helm chart's `meshConfig` values. Istio reads mesh config from the `istio` ConfigMap (or `istio-<revision>`), and the installer regenerates that ConfigMap, so manual edits to it are lost on the next upgrade.

```yaml
apiVersion: install.istio.io/v1alpha1
kind: IstioOperator
spec:
  meshConfig:
    extensionProviders:
    - name: signed-request-authz
      envoyExtAuthzGrpc:
        service: signed-request-authz.tamper-authz.svc.cluster.local
        port: 9000
        timeout: 2s
        failOpen: false
        statusOnError: "503"
        includeRequestBodyInCheck:   # without this, the auth server sees NO body
          maxRequestBytes: 65536     # larger bodies → 413
          allowPartialMessage: false # never authorize on a truncated body
          packAsBytes: true          # exact bytes in raw_body (needed for HMAC)
```

```yaml
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: ext-authz-policy
  namespace: istio-system
spec:
  selector:
    matchLabels:
      istio: ingressgateway
  action: CUSTOM
  provider:
    name: signed-request-authz
  rules:
  - to:
    - operation:
        paths: ["/api/v1/*"]
```

The body is only sent if `includeRequestBodyInCheck` is configured; otherwise `HttpRequest.body` is empty. Response-header options like `headersToDownstreamOnDeny` exist only on the HTTP provider (`envoyExtAuthzHttp`). With gRPC, your `CheckResponse` sets headers directly.

**Custom Tamper Detection Logic** (Go, abridged):

```go
// Request signature scheme: the client sends
//   X-Client-Id:  identifies which shared secret was used
//   X-Timestamp:  unix seconds
//   X-Nonce:      random, single-use
//   X-Signature:  hex(HMAC-SHA256(client_secret, canonical))
// where canonical = method + "\n" + path + "\n" + timestamp + "\n" + nonce + "\n" + hex(SHA256(body))
func (s *Server) Check(ctx context.Context, req *authv3.CheckRequest) (*authv3.CheckResponse, error) {
    hr := req.GetAttributes().GetRequest().GetHttp()
    h := hr.GetHeaders()                         // keys are lowercased
    clientID := h["x-client-id"]                 // selects the per-client secret

    sig, ts, nonce := h["x-signature"], h["x-timestamp"], h["x-nonce"]
    if sig == "" || ts == "" || nonce == "" || clientID == "" { // signature is MANDATORY
        return deny(401, "missing request signature"), nil
    }

    // 1. Freshness: reject anything outside a ±5 minute window
    t, err := strconv.ParseInt(ts, 10, 64)
    if err != nil || abs(time.Now().Unix()-t) > 300 {
        return deny(401, "stale or invalid timestamp"), nil
    }

    // 2. Integrity + authenticity: recompute the MAC over method, path, timestamp,
    //    nonce and the exact body bytes (raw_body because packAsBytes: true)
    //    (path is the request target as sent, including any query string)
    secret, ok := s.secretFor(clientID)
    if !ok {
        return deny(401, "unknown client"), nil
    }
    bodyHash := sha256.Sum256(hr.GetRawBody())
    canonical := strings.Join([]string{hr.GetMethod(), hr.GetPath(), ts, nonce,
        hex.EncodeToString(bodyHash[:])}, "\n")
    mac := hmac.New(sha256.New, secret)
    mac.Write([]byte(canonical))
    expected := hex.EncodeToString(mac.Sum(nil))
    if !hmac.Equal([]byte(sig), []byte(expected)) {   // constant-time compare
        return deny(401, "request signature invalid"), nil
    }

    // 3. Replay: claim the nonce atomically (see Scenario 4). Only after the MAC
    //    verified, so attackers can't burn other clients' nonces.
    if res := s.claimNonce(ctx, clientID, nonce); res != nonceFresh {
        return res.denyResponse(), nil
    }

    return allow(), nil
}
```

Points worth calling out:

- **The signature is mandatory.** A check like `if signature != "" { verify }` can be bypassed by deleting the header.
- **The MAC covers method, path, timestamp and nonce**, not just the body. Otherwise an attacker can replay a signed body against another endpoint, or swap in a fresh nonce.
- **`hmac.Equal`** compares in constant time. `!=` on strings leaks how many leading bytes matched.
- **No Content-Length checks.** Envoy's HTTP codec already enforces message framing, and the client chooses Content-Length anyway, so comparing it with the body proves nothing.
- Pattern matching for SQL injection or XSS is a WAF concern, not tamper detection, so it doesn't belong in this check.

---

## Real-World Attack Scenarios and Prevention

### Scenario 1: Client-Supplied Trust Headers

The real risk here isn't an attacker *injecting* headers into someone else's request in flight; TLS prevents that. The risk is that **any client can send any header**. If a backend grants privileges because it sees `X-Admin: true`, `X-User-Id: 42` or `X-Forwarded-User: alice`, then every client is an admin.

#### Gateway Enforcement Configuration

The fix has two parts:

1. **Backends derive privilege only from verified identity**: the JWT (verified at the gateway or again in the backend), or headers the gateway itself sets *after* verification.
2. **The gateway strips internal trust headers** from every incoming request, so a client-sent copy never reaches a backend.

```yaml
# Step 1: Define Gateway
apiVersion: networking.istio.io/v1
kind: Gateway
metadata:
  name: secure-gateway
  namespace: istio-system
spec:
  selector:
    istio: ingressgateway
  servers:
  - port:
      number: 443
      name: https
      protocol: HTTPS
    tls:
      mode: SIMPLE
      credentialName: gateway-cert
    hosts:
    - "api.example.com"

---
# Step 2: Route traffic, stripping internal trust headers on EVERY route
apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: api-routes
  namespace: istio-system
spec:
  hosts:
  - "api.example.com"
  gateways:
  - secure-gateway
  http:
  - headers:
      request:
        remove:
        - x-admin
        - x-user-id
        - x-forwarded-user
        - x-auth-user
        - x-jwt-payload
    route:
    - destination:
        host: api-service.default.svc.cluster.local
        port:
          number: 8080
```

`headers.request.remove` applies per HTTP route, so repeat it on every route in every VirtualService bound to the gateway. If you add routes often, enforce this with a policy check in CI. Keep the list in sync with whatever headers your backends and ext_authz servers treat as trusted.

**Optional tripwire.** You can additionally *deny* requests carrying these headers. This is a **denylist**, not a control: any header name you forgot gets through. Its value is as a detection signal, since legitimate clients never send these headers, so a hit is worth an alert.

```yaml
# Step 3 (optional): Tripwire — reject and log requests that try to set trust headers
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: trust-header-tripwire
  namespace: istio-system
spec:
  selector:
    matchLabels:
      istio: ingressgateway
  action: DENY
  rules:
  - when:
    - key: request.headers[x-admin]
      values: ["*"]
  - when:
    - key: request.headers[x-user-id]
      values: ["*"]
  - when:
    - key: request.headers[x-forwarded-user]
      values: ["*"]
```

#### How It Works at Gateway

```mermaid
graph TD
    A["Client request<br/>POST /api/users<br/>X-Admin: true ← client-controlled"] --> B["TLS termination<br/>at ingressgateway:443"]
    B --> C["AuthorizationPolicy (DENY tripwire)<br/>optional"]
    C -->|"trust header present"| F["🚫 403 + alert"]
    C -->|"no trust header"| D["JWT verification<br/>+ ALLOW policies"]
    D --> E["VirtualService route<br/>remove: x-admin, x-user-id, ..."]
    E --> G["Backend sees only<br/>verified identity"]

    style A fill:#ff6b6b
    style F fill:#ff6b6b
    style B fill:#4ecdc4
    style C fill:#4ecdc4
    style D fill:#4ecdc4
    style E fill:#4ecdc4
    style G fill:#51cf66
```

```
Client sends:
POST /api/users HTTP/1.1
Authorization: Bearer eyJhbGc...
X-Admin: true               ← set by the client itself
Content-Type: application/json

{"name": "John", "email": "john@example.com"}


At the gateway:
1. JWT is verified (RequestAuthentication) and required (AuthorizationPolicy)
2. Tripwire (if enabled) sees X-Admin → 403, alert fires
3. Without the tripwire, the route removes X-Admin before forwarding
4. Backend authorizes based on the verified JWT subject/claims only

Prevention: ✓ Client-supplied trust headers never reach the backend
```

### Scenario 2: JWT Token Modification

#### Gateway Enforcement Configuration

```yaml
# Step 1: Define Gateway
apiVersion: networking.istio.io/v1
kind: Gateway
metadata:
  name: jwt-gateway
  namespace: istio-system
spec:
  selector:
    istio: ingressgateway
  servers:
  - port:
      number: 443
      name: https
      protocol: HTTPS
    tls:
      mode: SIMPLE
      credentialName: gateway-cert
    hosts:
    - "api.example.com"

---
# Step 2: Validate JWT signature at Gateway
apiVersion: security.istio.io/v1
kind: RequestAuthentication
metadata:
  name: jwt-signature-validation
  namespace: istio-system
spec:
  selector:
    matchLabels:
      istio: ingressgateway  # Applies to gateway
  jwtRules:
  - issuer: "https://auth.example.com"
    jwksUri: "https://auth.example.com/.well-known/jwks.json"   # asymmetric keys only
    audiences:
    - "api.example.com"   # aud is enforced here

---
# Step 3: Require a verified token and enforce claims — ONE rule, so from/to/when are AND'd
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: jwt-claims-validation
  namespace: istio-system
spec:
  selector:
    matchLabels:
      istio: ingressgateway  # Applies only to gateway
  action: ALLOW
  rules:
  - from:
    - source:
        requestPrincipals: ["https://auth.example.com/*"]
    to:
    - operation:
        paths: ["/api/v1/*"]
    when:
    - key: request.auth.claims[role]
      values: ["viewer", "editor"]  # Only these roles allowed
    - key: request.auth.claims[org]
      values: ["acme-corp"]  # Only this organization

---
# Step 4: Route to backend
apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: api-routes
  namespace: istio-system
spec:
  hosts:
  - "api.example.com"
  gateways:
  - jwt-gateway
  http:
  - route:
    - destination:
        host: api-service.default.svc.cluster.local
        port:
          number: 8080
```

#### How It Works at Gateway

```mermaid
graph TD
    A["Request with JWT<br/>payload edited: role: admin<br/>original RS256 signature"] --> B["TLS termination<br/>at Gateway"]
    B --> C["Extract JWT<br/>from Authorization Header"]
    C --> D["RequestAuthentication"]
    D --> E["Select public key<br/>by kid from JWKS"]
    E --> G["RSA/ECDSA verify<br/>(public key, header.payload, signature)"]
    G --> H{"Signature<br/>valid?"}
    H -->|NO| I["🚫 401 Unauthorized<br/>Stop at Gateway"]
    H -->|YES| J["Claims available<br/>as request.auth.claims"]
    J --> L["AuthorizationPolicy<br/>Claims Validation"]
    L --> M{"role in<br/>[viewer,<br/>editor]?"}
    M -->|NO| K["🚫 403 Forbidden"]
    M -->|YES| O{"org ==<br/>acme-corp?"}
    O -->|NO| K
    O -->|YES| Q["✓ Route to Backend"]

    style A fill:#ff6b6b
    style I fill:#ff6b6b
    style K fill:#ff6b6b
    style D fill:#4ecdc4
    style L fill:#4ecdc4
    style Q fill:#51cf66
```

**Attack Description:**

```
Original token payload:
{
  "sub": "12345",
  "role": "viewer",
  "org": "acme-corp",
  "iat": 1712859600,
  "exp": 1712863200
}

Signature: RS256-Sign(issuer_private_key, header.payload)

Attacker's modification:
{
  "sub": "99999",          ← Changed!
  "role": "admin",         ← Privilege escalation
  "org": "acme-corp",
  "iat": 1712859600,
  "exp": 2000000000        ← Extended expiry!
}

Signature: <unchanged>     ← Attacker reuses old signature


Gateway Detection:
1. RequestAuthentication verifies the signature with the issuer's PUBLIC key
   over the received (modified) header.payload
2. ✗ Verification fails → 401 Unauthorized, request never reaches AuthorizationPolicy

Why can't attacker forge new signature?
- Signing requires the issuer's PRIVATE key (only the IdP has it)
- The JWKS endpoint publishes PUBLIC keys, which can only verify
- (This is exactly why HS256 / "oct" keys must never be served from a public JWKS)
```

### Scenario 3: Request Body Tampering

When does body tampering actually happen if TLS protects the pipe? When there is **a party between the signer and your gateway that sees plaintext**: a partner's integration platform, a CDN or API proxy, a message relay, or a compromised client-side component. A client-side signature over the request lets the gateway verify that the body is exactly what the key holder signed.

#### Gateway Enforcement Configuration

The auth server runs in its **own sidecar-injected namespace**, not in `istio-system`. `istio-system` is a privileged control-plane namespace that is usually not injected, so gateway→authz traffic, which carries bodies and credentials, would travel in plaintext.

```yaml
# Step 1: Define Gateway
apiVersion: networking.istio.io/v1
kind: Gateway
metadata:
  name: payment-gateway
  namespace: istio-system
spec:
  selector:
    istio: ingressgateway
  servers:
  - port:
      number: 443
      name: https
      protocol: HTTPS
    tls:
      mode: SIMPLE
      credentialName: gateway-cert
    hosts:
    - "api.example.com"

---
# Step 2: Register the provider in your IstioOperator / Helm meshConfig
# (shown in "Custom Validation with ext_authz" above):
#   name: signed-request-authz
#   envoyExtAuthzGrpc:
#     service: signed-request-authz.tamper-authz.svc.cluster.local
#     port: 9000
#     timeout: 2s
#     failOpen: false
#     statusOnError: "503"
#     includeRequestBodyInCheck:
#       maxRequestBytes: 65536
#       allowPartialMessage: false
#       packAsBytes: true

---
# Step 3: Dedicated, injected namespace for the auth server
apiVersion: v1
kind: Namespace
metadata:
  name: tamper-authz
  labels:
    istio-injection: enabled
---
apiVersion: security.istio.io/v1
kind: PeerAuthentication
metadata:
  name: default
  namespace: tamper-authz
spec:
  mtls:
    mode: STRICT

---
# Step 4: Deploy the ext_authz server
apiVersion: apps/v1
kind: Deployment
metadata:
  name: signed-request-authz
  namespace: tamper-authz
spec:
  replicas: 2
  selector:
    matchLabels:
      app: signed-request-authz
  template:
    metadata:
      labels:
        app: signed-request-authz
    spec:
      serviceAccountName: signed-request-authz
      containers:
      - name: authz
        image: registry.example.com/signed-request-authz:1.0.0
        ports:
        - containerPort: 9000
        env:
        - name: CLIENT_KEYS_FILE          # per-client HMAC secrets, mounted from a Secret
          value: /etc/authz/keys.json
        - name: REDIS_ADDR
          value: "redis-nonce.tamper-authz.svc.cluster.local:6379"
        - name: REDIS_PASSWORD
          valueFrom:
            secretKeyRef:
              name: redis-nonce-auth
              key: password
        volumeMounts:
        - name: client-keys
          mountPath: /etc/authz
          readOnly: true
      volumes:
      - name: client-keys
        secret:
          secretName: signed-request-client-keys
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: signed-request-authz
  namespace: tamper-authz

---
# Step 5: Service for ext_authz
apiVersion: v1
kind: Service
metadata:
  name: signed-request-authz
  namespace: tamper-authz
spec:
  selector:
    app: signed-request-authz
  ports:
  - name: grpc
    port: 9000
    targetPort: 9000

---
# Step 6: Only the ingress gateway may call the auth server
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: allow-gateway-only
  namespace: tamper-authz
spec:
  selector:
    matchLabels:
      app: signed-request-authz
  action: ALLOW
  rules:
  - from:
    - source:
        # adjust to your gateway's service account
        principals: ["cluster.local/ns/istio-system/sa/istio-ingressgateway-service-account"]
    to:
    - operation:
        ports: ["9000"]

---
# Step 7: Enforce signature verification at the gateway.
# Prefix matches (trailing *) and NO method restriction: /api/payment, /api/payment/,
# /api/payment/v2, /api/payments and PUT/PATCH/DELETE are all checked.
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: signed-request-protection
  namespace: istio-system
spec:
  selector:
    matchLabels:
      istio: ingressgateway  # Applies to gateway
  action: CUSTOM
  provider:
    name: signed-request-authz
  rules:
  - to:
    - operation:
        paths: ["/api/transfer*", "/api/payment*"]

---
# Step 8: Route to backend
apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: payment-routes
  namespace: istio-system
spec:
  hosts:
  - "api.example.com"
  gateways:
  - payment-gateway
  http:
  - match:
    - uri:
        prefix: "/api/payment"
    - uri:
        prefix: "/api/transfer"
    route:
    - destination:
        host: payment-service.payments.svc.cluster.local
        port:
          number: 8080
```

**Scope the CUSTOM policy at least as wide as the routes.** A request that no CUSTOM policy matches is **not checked at all**. If the policy covered only an exact `POST /api/payment` while the route used `prefix: /api/payment`, then `/api/payment/v2`, `/api/payments`, a trailing `/`, or a `PUT` would all reach the backend unsigned. Using `*` prefix matches with no method filter makes the policy a superset of the routes. If *every* mutating API must be signed, go further: `paths: ["/*"]` with a short list of exact `notPaths`. Paths are matched after Istio's path normalization, which does not change case, so `/API/payment` doesn't match. Make sure your backend doesn't serve it case-insensitively either.

#### How It Works at Gateway

```mermaid
graph TD
    A["POST /api/transfer<br/>amount: 10000 ← modified after signing<br/>X-Signature, X-Timestamp, X-Nonce"] --> B["TLS termination<br/>at Gateway"]
    B --> C["AuthorizationPolicy<br/>action: CUSTOM (path matches)"]
    C --> D["Envoy buffers body<br/>(≤ maxRequestBytes, else 413)"]
    D --> E["CheckRequest to ext_authz<br/>in tamper-authz (mTLS)"]
    E --> F{"Signature headers<br/>present?"}
    F -->|NO| L["🚫 401<br/>missing signature"]
    F -->|YES| G["Recompute HMAC over<br/>method, path, ts, nonce, SHA256(body)"]
    G --> K{"hmac.Equal?"}
    K -->|NO| N["🚫 401<br/>signature invalid"]
    K -->|YES| M["✓ Allow<br/>(then nonce check, Scenario 4)"]

    style A fill:#ff6b6b
    style L fill:#ff6b6b
    style N fill:#ff6b6b
    style C fill:#4ecdc4
    style D fill:#4ecdc4
    style E fill:#4ecdc4
    style M fill:#51cf66
```

**Attack Description:**

```
Original request (signed by the client):
POST /api/transfer HTTP/1.1
X-Timestamp: 1712859600
X-Nonce: 7f9c2ba4e88f827d
X-Signature: hex(HMAC-SHA256(key, "POST\n/api/transfer\n1712859600\n7f9c2ba4e88f827d\n" + hex(SHA256(body))))

{"amount": 100, "destination": "account-123"}


Intermediary modifies the amount:
POST /api/transfer HTTP/1.1
X-Timestamp: 1712859600
X-Nonce: 7f9c2ba4e88f827d
X-Signature: <unchanged>

{"amount": 10000, "destination": "account-123"}   ← Tampered!


ext_authz Detection:
1. All three signature headers present ✓
2. Recompute HMAC with the tampered body → different value
3. hmac.Equal(received, computed) == false
4. ✗ 401 — request rejected at the gateway

If the attacker strips X-Signature instead:
1. Signature is mandatory → ✗ 401 "missing request signature"
```

### Scenario 4: Replay Attack

A captured, validly signed request can be resent as-is: the signature still verifies. Replay protection needs **freshness** (timestamp) and **uniqueness** (nonce), and both must be covered by the signature. Otherwise the attacker just replaces them with fresh values.

This lives in the **same** ext_authz server as Scenario 3, because the nonce check has to happen *after* the signature check on the same request. Doing it in one provider also avoids depending on support for multiple CUSTOM providers on one workload, which older Istio releases lacked.

#### Gateway Enforcement Configuration

```yaml
# Step 1: Redis for nonce storage, in the same injected namespace, with AUTH
apiVersion: apps/v1
kind: Deployment
metadata:
  name: redis-nonce
  namespace: tamper-authz
spec:
  replicas: 1      # demo only — see "Availability" below
  selector:
    matchLabels:
      app: redis-nonce
  template:
    metadata:
      labels:
        app: redis-nonce
    spec:
      serviceAccountName: redis-nonce
      containers:
      - name: redis
        image: redis:7-alpine
        ports:
        - containerPort: 6379
        env:
        - name: REDIS_PASSWORD
          valueFrom:
            secretKeyRef:
              name: redis-nonce-auth
              key: password
        command: ["sh", "-c", "exec redis-server --appendonly yes --requirepass \"$REDIS_PASSWORD\""]
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: redis-nonce
  namespace: tamper-authz
---
apiVersion: v1
kind: Service
metadata:
  name: redis-nonce
  namespace: tamper-authz
spec:
  selector:
    app: redis-nonce
  ports:
  - name: tcp-redis
    port: 6379

---
# Step 2: Only the auth server may talk to Redis (mTLS identity, STRICT namespace)
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: redis-allow-authz-only
  namespace: tamper-authz
spec:
  selector:
    matchLabels:
      app: redis-nonce
  action: ALLOW
  rules:
  - from:
    - source:
        principals: ["cluster.local/ns/tamper-authz/sa/signed-request-authz"]
    to:
    - operation:
        ports: ["6379"]

# Step 3: The CUSTOM policy and routes from Scenario 3 already cover
# /api/transfer* and /api/payment* — no second provider is needed.
```

Traffic between the auth server and Redis is encrypted by the mesh (STRICT mTLS in `tamper-authz`), and Redis requires a password. If Redis lives outside the mesh, for example a managed service, enable Redis TLS and AUTH instead.

#### How It Works at Gateway

**Attack Description:**

```
Attacker captures a valid signed request:

POST /api/payment HTTP/1.1
X-Timestamp: 1712859600
X-Nonce: 3d1f8c0e9a7b4f21
X-Signature: <valid HMAC over method, path, timestamp, nonce, body hash>
Authorization: Bearer eyJhbGc...

{"amount": 50, "recipient": "store-xyz"}

Attacker replays the same request to:
- Charge the customer multiple times
- Create duplicate orders
- Drain an account


Gateway Detection (ext_authz, after the signature has verified):
1. Timestamp within ±5 minutes?            otherwise ✗ 401 (stale)
2. Atomically claim the nonce:
     SET nonce:<client-id>:3d1f8c0e9a7b4f21 1 NX EX 600
   → OK    : first use → allow
   → nil   : already used → ✗ 409/401 "replay detected"
   → error : Redis unavailable → ✗ 503 (fail CLOSED)

Changing the nonce or timestamp doesn't help the attacker:
both are inside the signed canonical string, so the HMAC no longer verifies.
```

```go
func (s *Server) claimNonce(ctx context.Context, clientID, nonce string) nonceResult {
    // One atomic command — no check-then-set race between concurrent replays.
    // TTL must be >= the timestamp acceptance window (here 2 × 300s).
    ok, err := s.redis.SetNX(ctx, "nonce:"+clientID+":"+nonce, 1, 600*time.Second).Result()
    switch {
    case err != nil:
        return nonceUnavailable // → deny with 503: fail closed
    case !ok:
        return nonceReplayed    // → deny: replay
    default:
        return nonceFresh
    }
}
```

Why these details matter:

- **Atomicity.** `EXISTS` followed by `SETEX` is a race. Two concurrent copies of the same request can both see "not exists" and both pass. `SET ... NX EX` checks and stores in one step.
- **Signed nonce and timestamp.** If they're not in the MAC, they're just headers the attacker can change.
- **Fail closed.** If Redis is down, the server cannot know whether a nonce was used, so it denies with 503 (combined with `failOpen: false` and `statusOnError: "503"` on the provider). Decide this deliberately; failing open turns a Redis outage into a replay window.
- **Availability.** A single Redis replica is a single point of failure. With fail-closed, a Redis outage blocks payments. With persistence lost on restart, replays inside the window become possible again. For production, use a replicated or managed Redis, and keep the timestamp window short so the nonce store stays small.
- **RequestAuthentication can't do this.** It validates JWTs. It has no notion of request nonces or timestamps, and no shared state. Replay detection needs ext_authz (or the backend).

---

## Implementation Guide

### Step 1: Enable mTLS at Gateway

```yaml
apiVersion: networking.istio.io/v1
kind: Gateway
metadata:
  name: secure-gateway
  namespace: istio-system
spec:
  selector:
    istio: ingressgateway
  servers:
  - port:
      number: 443
      name: https
      protocol: HTTPS
    tls:
      mode: MUTUAL
      credentialName: api-gateway-mtls   # tls.crt, tls.key, ca.crt (+ optional ca.crl)
      subjectAltNames:
      - "payments-client.partner.example.com"
    hosts:
    - "api.example.com"
---
apiVersion: networking.istio.io/v1
kind: VirtualService
metadata:
  name: secure-routes
  namespace: istio-system
spec:
  hosts:
  - "api.example.com"
  gateways:
  - secure-gateway
  http:
  - match:
    - uri:
        prefix: "/api/v1"
    headers:
      request:
        remove: ["x-admin", "x-user-id", "x-forwarded-user", "x-auth-user", "x-jwt-payload"]
    route:
    - destination:
        host: api-service.default.svc.cluster.local
        port:
          number: 8080
```

This is the same `api-gateway-mtls` secret created in [mTLS with Client Certificates](#1-mtls-with-client-certificates). Unlike the `SIMPLE` examples' `gateway-cert`, it must also include the client CA.

### Step 2: Add JWT Validation

```yaml
apiVersion: security.istio.io/v1
kind: RequestAuthentication
metadata:
  name: jwt-auth
  namespace: istio-system
spec:
  selector:
    matchLabels:
      istio: ingressgateway
  jwtRules:
  - issuer: "https://auth.example.com"
    jwksUri: "https://auth.example.com/.well-known/jwks.json"
    audiences:
    - "api.example.com"
```

### Step 3: Enforce Authorization with Claims

Put everything in **one rule**. ALLOW rules are OR'd. A second rule with only a `when` block and no `from`/`to` would allow *any* path and method for any token that satisfies it, which defeats the first rule.

```yaml
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: api-authz
  namespace: istio-system
spec:
  selector:
    matchLabels:
      istio: ingressgateway
  action: ALLOW
  rules:
  - from:
    - source:
        requestPrincipals: ["https://auth.example.com/*"]   # verified JWT required
    to:
    - operation:
        methods: ["GET", "POST"]
        paths: ["/api/v1/*"]
    when:
    - key: request.auth.claims[org]
      values: ["acme-corp"]
```

`aud` is enforced by RequestAuthentication's `audiences`, and `exp` by JWT validation itself, so neither appears here.

### Step 4: Test Tampering Detection

```bash
# Helpers: base64url without padding
b64url_decode() { local s; s=$(tr '_-' '/+'); while [ $(( ${#s} % 4 )) -ne 0 ]; do s="$s="; done; printf '%s' "$s" | base64 -d; }
b64url_encode() { base64 | tr '+/' '-_' | tr -d '=\n'; }

# Valid request with JWT
curl -s -o /dev/null -w '%{http_code}\n' https://api.example.com/api/v1/data \
  -H "Authorization: Bearer $VALID_TOKEN"
# 200

# Tampered JWT: decode the payload, change the role, re-encode, keep the old signature.
# (A plain `sed s/viewer/admin/` on the token does nothing — the payload is base64url-encoded.)
IFS=. read -r H P S <<< "$VALID_TOKEN"
P2=$(printf '%s' "$P" | b64url_decode | jq -c '.role = "admin"' | b64url_encode)
curl -s -o /dev/null -w '%{http_code}\n' https://api.example.com/api/v1/data \
  -H "Authorization: Bearer $H.$P2.$S"
# 401 — signature verification failed (RequestAuthentication)

# Request without JWT
curl -s -o /dev/null -w '%{http_code}\n' https://api.example.com/api/v1/data
# 403 — no request principal, so no ALLOW rule matches

# Client-supplied trust header
curl -s -o /dev/null -w '%{http_code}\n' https://api.example.com/api/v1/data \
  -H "Authorization: Bearer $VALID_TOKEN" -H "X-Admin: true"
# 403 if the tripwire DENY policy is installed; otherwise 200 and the backend never sees X-Admin

# Bypass tests for the signed-request policy: every one of these must be rejected (401)
for p in /api/payment /api/payment/ /api/payment/v2 /api/payments; do
  for m in POST PUT PATCH; do
    printf '%s %s -> ' "$m" "$p"
    curl -s -o /dev/null -w '%{http_code}\n' -X "$m" "https://api.example.com$p" \
      -H "Authorization: Bearer $VALID_TOKEN" -d '{"amount":1}'
  done
done
```

Run the same requests from your CI against a staging gateway whenever policies change. A policy that silently stops matching is the most common way these controls fail.

---

## Monitoring and Alerting

**Scraping.** Don't scrape port 15000. That's the Envoy **admin** port, which should never be exposed. Istio's default setup annotates pods so Prometheus scrapes the merged endpoint on **15020** (`/stats/prometheus`: Envoy, agent and app metrics). To scrape Envoy alone, use **15090** at `/stats/prometheus`.

**Include the Envoy stats you need.** Istio exports only a subset of Envoy's own stats by default. Add the TLS, ext_authz and RBAC families to the gateway with `proxyStatsMatcher`, e.g. on the gateway pod template:

```yaml
metadata:
  annotations:
    proxy.istio.io/config: |
      proxyStatsMatcher:
        inclusionRegexps:
        - ".*ssl.*"
        - ".*ext_authz.*"
        - ".*rbac.*"
```

The stats that matter:

| Envoy stat | What it tells you |
|------------|-------------------|
| `listener.<addr>.ssl.fail_verify_error` | Client cert failed CA verification (unknown CA, expired, revoked) |
| `listener.<addr>.ssl.fail_verify_san` | Client cert valid but SAN not in `subjectAltNames` |
| `listener.<addr>.ssl.fail_verify_no_cert` | Client presented no certificate on a MUTUAL listener |
| `listener.<addr>.ssl.connection_error` | Handshake failures of any kind |
| `cluster.<route target cluster>.ext_authz.denied` / `.error` | Signature/replay denials, and auth server failures |
| `http.<stat_prefix>.rbac.denied` | AuthorizationPolicy denials |

Check the exact names on your gateway before writing queries:

```bash
kubectl exec deploy/istio-ingressgateway -n istio-system -- \
  pilot-agent request GET stats | grep -E 'ssl\.(fail_verify|connection_error)|ext_authz\.|rbac\.'
kubectl exec deploy/istio-ingressgateway -n istio-system -- \
  curl -s localhost:15090/stats/prometheus | grep -E 'ssl|ext_authz|rbac' | head
```

**Alert on the breakdown, not the raw 403 rate.** Most 403s are ordinary authorization denials, such as a user hitting an endpoint their role doesn't cover. They aren't attacks. Split by response code and response flags:

```yaml
- alert: GatewayJwtRejectionsSpike        # 401: invalid/forged/expired tokens
  expr: sum(rate(istio_requests_total{source_workload="istio-ingressgateway", response_code="401"}[5m])) > 1
  for: 5m
  annotations:
    summary: "Spike in rejected tokens at the gateway"

- alert: GatewayExtAuthzDenials           # UAEX = denied by the external authorization service
  expr: sum(rate(istio_requests_total{source_workload="istio-ingressgateway", response_flags="UAEX"}[5m])) > 0.5
  for: 5m
  annotations:
    summary: "Signed-request / replay checks are rejecting requests"```

Ordinary AuthorizationPolicy denials (403 with no `UAEX` flag) are worth a dashboard, not a tamper alert. Tripwire hits can't be told apart from them in `istio_requests_total`. Alert on them from the access logs instead, matching `rbac_access_denied_matched_policy[...]` entries that name the `trust-header-tripwire` policy.

For per-request detail, enable gateway access logs with `%RESPONSE_CODE_DETAILS%`. It distinguishes `rbac_access_denied_matched_policy[...]` (which policy denied), JWT authentication failures, and ext_authz denials. Adjust the `source_workload` label to match your gateway deployment's name.

---

## Best Practices

1. **Defense in Depth**
   - Combine mTLS + JWT + AuthorizationPolicy, and add signed requests where an intermediary could see plaintext
   - Don't rely on a single mechanism
   - Strip client-supplied trust headers at the gateway; derive privilege only from verified identity

2. **Certificate Management**
   - Keep gateway certificates valid and rotated (cert-manager can manage the `credentialName` secrets)
   - Include `ca.crt` for MUTUAL, use `subjectAltNames` to pin which clients are accepted, and publish a CRL or keep client certs short-lived
   - Monitor certificate expiry

3. **JWT Best Practices**
   - Use asymmetric algorithms (RS256/PS256/ES256) with a JWKS endpoint; never publish symmetric (`oct`) keys
   - Validate audience (`audiences`) and issuer
   - Require a verified token in AuthorizationPolicy (`requestPrincipals`)
   - Publish new signing keys in the JWKS before using them

4. **Scope CUSTOM Policies Defensively**
   - Prefer `/*` with narrow `notPaths`, or prefix matches that cover every route, and no method filter
   - Test bypass variants (trailing slash, sub-paths, other methods)

5. **Run Auth Infrastructure in the Mesh**
   - Dedicated, injected namespace with STRICT mTLS
   - ALLOW only the gateway identity to reach ext_authz, and only ext_authz to reach its datastore
   - Fail closed, and return 503 on auth-infrastructure errors so outages are distinguishable from denials

6. **Logging and Monitoring**
   - Access-log `%RESPONSE_CODE_DETAILS%` for every rejected request
   - Alert on 401s and ext_authz denials separately from ordinary 403s
   - Track TLS verification failures

7. **Clock Synchronization**
   - Ensure all nodes have synchronized clocks (NTP)
   - JWT expiry and request timestamps depend on accurate time
   - Clock skew causes false rejections

---

## Summary

Tamper detection at the Istio Gateway is about verifying what clients present, not about the wire (TLS already protects that):

- **mTLS with client certificates**: cryptographically authenticates the client (with the right CA, SAN pinning, and revocation)
- **JWT signature validation**: proves token claims came from your IdP, unmodified (asymmetric keys only)
- **AuthorizationPolicy**: requires a verified identity and limits what it may do
- **Custom ext_authz**: verifies request signatures and single-use nonces

Each mechanism addresses a different risk:
- Client-supplied trust headers → strip at the gateway; backends trust verified identity only
- Token modification → JWT signature validation (401)
- Request body tampering by an intermediary → mandatory HMAC over method, path, timestamp, nonce and body via ext_authz
- Replay attacks → signed timestamp + atomic nonce claim via ext_authz, failing closed

Implement defense in depth, test the bypass cases, and monitor the specific rejection signals rather than raw 403 rates.

---

*Related posts:*
- *[HMAC in Istio: Series 1/2 - Understanding HMAC and mTLS](/blog/hmac-in-istio-part-1/)*
- *[HMAC in Istio: Series 2/2 - Advanced Scenarios, Debugging, and Performance](/blog/hmac-in-istio-part-2/)*
- *[Building a Custom ext_authz Server for Istio](/blog/istio-ext-authz-guide/)*
- *[Using Custom JWT Claims for Authorization in Istio Gateway](/blog/custom-claims-authorization-istio/)*
