---
title: "Using Custom JWT Claims for Authorization in Istio Gateway"
date: 2026-03-28
draft: false
tags: ["istio", "jwt", "authorization", "security", "authorizationpolicy"]
categories: ["security"]
author: "Service Mesh Blog"
description: "How to extract custom claims from JWT tokens and use them for fine-grained authorization in Istio Gateway. Complete examples with audience claims, tenant IDs, roles, and permissions — and the pitfalls that turn claim-based policies into open doors."
ShowToc: true
TocOpen: false
---

## The Problem: Beyond Role-Based Access Control

Role-based access control (RBAC) works fine when your authorization model is simple: "admins can do X, users can do Y". But real-world authorization is messier:

- Multi-tenant systems need to ensure users can only access their tenant's data
- APIs need to enforce audience claims (this token is only valid for *this* service)
- Fine-grained permissions (read, write, delete) change per user
- Custom business logic (users in department X can only access resources created on Mondays)

Istio's `AuthorizationPolicy` can handle role-based rules, but it requires hardcoding roles into policies. **Custom JWT claims** let your authorization decisions follow the token — no policy changes needed when a user's permissions change.

The flip side: because the permissions travel *with the token*, a permission you revoke at the identity provider stays valid in every already-issued token until it expires. Keep access-token lifetimes short (minutes, not days), and for revocation-sensitive actions (payments, admin operations) add an online check — token introspection via [ext_authz](/blog/istio-ext-authz-guide/) or in the backend.

> **Version note:** All YAML uses `security.istio.io/v1` (stable since Istio 1.22). Examples attach policies to a classic `istio: ingressgateway` deployment with `selector`. If your ingress is a **Gateway API** `Gateway`, attach the same policies with `targetRefs` instead (see [Gateway API ingress](#gateway-api-ingress) below).

---

## How Custom Claims Flow Through Istio

When a client makes a request with a JWT token:

```mermaid
sequenceDiagram
    participant Client
    participant Gateway as Istio Gateway<br/>(Envoy)
    participant Auth as RequestAuthentication<br/>(jwt_authn filter)
    participant AuthZ as AuthorizationPolicy<br/>(RBAC filter)
    participant Upstream as Backend<br/>Service

    Client->>Gateway: GET /api/data<br/>Authorization: Bearer eyJhbG...

    Gateway->>Auth: Validate token (if present)

    alt Token present but invalid (bad signature, expired, wrong iss/aud)
        Auth->>Client: 401 Unauthorized
    else Token valid
        Auth->>AuthZ: request.auth.principal + request.auth.claims[...]<br/>(optional: outputPayloadToHeader / outputClaimToHeaders)
    else No token (presence: OPTIONAL, the default)
        Auth->>AuthZ: request continues with NO authenticated identity
    end

    alt A rule matches (e.g. requestPrincipals + claim conditions)
        AuthZ->>Upstream: Forward request
        Upstream->>Client: 200 OK
    else No ALLOW rule matches
        AuthZ->>Client: 403 Forbidden (RBAC: access denied)
    end
```

Two things to take away from this diagram:

1. **JWT claims become request attributes** (`request.auth.claims[...]`) that AuthorizationPolicy can match on. They are *not* turned into headers unless you ask for it.
2. **RequestAuthentication alone never rejects a request that has no token.** With the default `presence: OPTIONAL`, a tokenless request "will be accepted but will not have any authenticated identity". Rejection of tokenless requests comes from an AuthorizationPolicy that requires `requestPrincipals` (403), or from `presence: REQUIRED` on the JWT rule (401). If you rely on RequestAuthentication alone, you are fail-open.

---

## Part 1: JWT Validation with RequestAuthentication

Before you can use claims for authorization, the token must be validated. This is the job of `RequestAuthentication`.

### Setup: Configure the OIDC Provider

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
  - issuer: "https://accounts.example.com"
    jwksUri: "https://accounts.example.com/.well-known/jwks.json"
    audiences: ["api.example.com"]
    # Optional: forward the verified payload (base64url) to the backend
    outputPayloadToHeader: "x-jwt-payload"
    # Optional: copy individual claims into headers
    outputClaimToHeaders:
    - header: "x-jwt-tenant"
      claim: "tenant_id"
    - header: "x-jwt-sub"
      claim: "sub"
    forwardOriginalToken: true
```

**What each field does:**

| Field | Purpose |
|-------|---------|
| `issuer` | The JWT issuer URL (must match the `iss` claim in tokens) |
| `jwksUri` | JWKS endpoint to fetch public keys for signature verification |
| `audiences` | A **list** of accepted audiences. A token is accepted if its `aud` contains any of them |
| `outputPayloadToHeader` | After verification, send the payload (base64url-encoded) upstream in this header |
| `outputClaimToHeaders` | After verification, copy individual claims (string, int or bool) into upstream headers. Marked experimental in the reference |
| `forwardOriginalToken` | Keep the original `Authorization` header on the upstream request (default `false`) |

Other `JWTRule` fields you may need: `fromHeaders` / `fromParams` / `fromCookies` (where to look for the token), `timeout` (JWKS fetch timeout), `spaceDelimitedClaims` (split claims such as `scope` on spaces so each value can be matched), and — in recent releases — `presence` (`OPTIONAL` or `REQUIRED`). There is **no** `rules` field; per-path requirements belong in AuthorizationPolicy. Check the [RequestAuthentication reference](https://istio.io/latest/docs/reference/config/security/request_authentication/) for your Istio version.

### A warning about claim headers

Neither `x-jwt-payload` nor per-claim headers are added by default — you only get them if you configure `outputPayloadToHeader` / `outputClaimToHeaders`. And once backends start trusting those headers, you have a new attack surface. On any route where a JWT is **not** verified (public endpoints like `/signup` or `/login`, or any path your AuthorizationPolicy lets through without `requestPrincipals`), a client can simply send its own `x-jwt-payload` or `x-jwt-tenant` header.

Mitigations, from strongest to weakest:

- Have backends verify the forwarded token themselves (`forwardOriginalToken: true`) rather than trusting derived headers.
- Require a valid JWT on **every** route to a backend that trusts these headers.
- Strip the headers on routes that don't verify a JWT, e.g. in the VirtualService for public paths:

```yaml
  http:
  - match:
    - uri:
        prefix: "/signup"
    headers:
      request:
        remove: ["x-jwt-payload", "x-jwt-tenant", "x-jwt-sub"]
    route:
    - destination:
        host: signup.default.svc.cluster.local
```

### Testing JWT Validation

Generate a test JWT with custom claims:

```bash
# Get a test token (in practice, your OIDC provider issues it)
TOKEN=$(curl -s -X POST https://accounts.example.com/token \
  -d 'client_id=test&client_secret=secret&grant_type=client_credentials&audience=api.example.com' \
  | jq -r '.access_token')

# JWT segments are base64url without padding; convert to standard base64 before decoding
b64url_decode() { local s; s=$(tr '_-' '/+'); while [ $(( ${#s} % 4 )) -ne 0 ]; do s="$s="; done; printf '%s' "$s" | base64 -d; }

# Decode the payload to see the claims
echo -n "$TOKEN" | cut -d. -f2 | b64url_decode | jq .
# {
#   "iss": "https://accounts.example.com",
#   "sub": "user123",
#   "aud": "api.example.com",
#   "tenant_id": "acme",
#   "roles": ["editor", "viewer"],
#   "permissions": ["read", "write"],
#   "department": "engineering",
#   "exp": 1711632000,
#   "iat": 1711545600
# }

# Make a request through the gateway
curl -i -H "Authorization: Bearer $TOKEN" \
  https://api.example.com/api/data
```

---

## Part 2: Authorization with Custom Claims

Once the token is validated, `AuthorizationPolicy` can match its claims via `request.auth.claims[<name>]`.

### Use `requestPrincipals`, not `principals`

This is the most common mistake in claim-based policies. The two source fields sound similar but come from completely different places:

| Field | Comes from | Requires |
|-------|-----------|----------|
| `principals` | The **peer certificate** (`cluster.local/ns/<ns>/sa/<sa>`) | mTLS from a mesh workload |
| `requestPrincipals` | The **JWT** (`<iss>/<sub>`) | RequestAuthentication |

External clients hitting the ingress gateway don't present a mesh certificate, so a rule with `principals: ["*"]` **never matches** at the gateway. Every JWT rule in this post therefore uses `requestPrincipals`. Pin it to your issuer (`"https://accounts.example.com/*"`) rather than `"*"` if you have more than one issuer configured.

### Rules are OR'd — keep their scopes disjoint

Within an ALLOW policy, a request is allowed if **any** rule matches. Inside a single rule, `from`, `to` and `when` are AND'd. So a broad rule silently overrides every narrower rule it overlaps with. A viewer rule like `GET paths: ["/*"]` also lets viewers `GET /admin/users`, no matter how strict your admin rule is.

Design rules so their path scopes don't overlap, using `notPaths` to carve out the sensitive areas:

```yaml
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: claim-based-authz
  namespace: istio-system
spec:
  selector:
    matchLabels:
      istio: ingressgateway
  action: ALLOW
  rules:
  # Admins: /admin/*
  - from:
    - source:
        requestPrincipals: ["https://accounts.example.com/*"]
    to:
    - operation:
        paths: ["/admin/*"]
    when:
    - key: request.auth.claims[roles]
      values: ["admin"]

  # Viewers: read-only, everywhere EXCEPT /admin and tenant data
  - from:
    - source:
        requestPrincipals: ["https://accounts.example.com/*"]
    to:
    - operation:
        methods: ["GET", "HEAD"]
        paths: ["/*"]
        notPaths: ["/admin/*", "/api/tenants/*"]
    when:
    - key: request.auth.claims[roles]
      values: ["viewer"]
```

If a constraint must hold across *all* rules (for example "nobody without `mfa=true` may touch `/admin`"), express it as a separate `DENY` policy. DENY is evaluated before ALLOW, so it can't be bypassed by an overlapping ALLOW rule:

```yaml
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: admin-requires-mfa
  namespace: istio-system
spec:
  selector:
    matchLabels:
      istio: ingressgateway
  action: DENY
  rules:
  - to:
    - operation:
        paths: ["/admin/*"]
    when:
    - key: request.auth.claims[mfa]
      notValues: ["true"]
```

(A request with no `mfa` claim at all also matches `notValues`, so it is denied too. Test that this holds in your version before relying on it.)

---

## Example: Multi-Tenant SaaS Gateway

Here's a worked example for a SaaS platform.

### JWT Token Example

```json
{
  "iss": "https://auth.example.com",
  "sub": "user@acme.com",
  "aud": "api.example.com",
  "tenant_id": "acme",
  "org_id": "org_acme_123",
  "roles": ["editor", "viewer"],
  "permissions": ["read", "write", "delete"],
  "department": "engineering",
  "created_at": 1711545600,
  "exp": 1711632000
}
```

### RequestAuthentication

```yaml
apiVersion: security.istio.io/v1
kind: RequestAuthentication
metadata:
  name: saas-jwt
  namespace: istio-system
spec:
  selector:
    matchLabels:
      istio: ingressgateway
  jwtRules:
  - issuer: "https://auth.example.com"
    jwksUri: "https://auth.example.com/.well-known/jwks.json"
    audiences: ["api.example.com"]
    forwardOriginalToken: true
```

### Tenant isolation: tie the claim to the path

The tempting rule — "path is under `/api/tenants/`, and `tenant_id` is one of acme/globex/initech" — is a **cross-tenant hole**. It checks that the caller belongs to *some* allowed tenant. It never checks that the caller's tenant matches the tenant **in the URL**, so a token with `tenant_id: acme` can read `/api/tenants/globex/invoices`.

AuthorizationPolicy **cannot compare a claim value to a path segment**. You have two correct options:

1. **One rule per tenant** that pairs the path with the claim (shown below). This is fine for a modest, slowly-changing tenant list; generate the policy from your tenant registry.
2. **Enforce the tenant/path match in code**: in the backend, or in an [ext_authz](/blog/istio-ext-authz-guide/) server that compares `tenant_id` with the path segment. This is the right choice for hundreds or thousands of tenants.

Paths use `{*}` (exactly one segment) and `{**}` (zero or more segments, must be last) templates. A `*` in the middle of a path such as `/api/tenants/*/` is **not** a wildcard: plain `*` only works as a prefix, suffix or presence match.

### AuthorizationPolicy

```yaml
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: saas-authz
  namespace: istio-system
spec:
  selector:
    matchLabels:
      istio: ingressgateway
  action: ALLOW
  rules:
  # Public endpoints (no auth required).
  # Backends behind these routes must NOT trust x-jwt-* headers (see above).
  - to:
    - operation:
        paths: ["/health", "/readyz", "/signup", "/login"]

  # Tenant data: the tenant in the path must equal the tenant in the token.
  - from:
    - source:
        requestPrincipals: ["https://auth.example.com/*"]
    to:
    - operation:
        paths: ["/api/tenants/acme/{**}"]
    when:
    - key: request.auth.claims[tenant_id]
      values: ["acme"]
  - from:
    - source:
        requestPrincipals: ["https://auth.example.com/*"]
    to:
    - operation:
        paths: ["/api/tenants/globex/{**}"]
    when:
    - key: request.auth.claims[tenant_id]
      values: ["globex"]
  # ... one rule per tenant, generated from your tenant registry

  # Admin panel: only for users with "admin" role
  - from:
    - source:
        requestPrincipals: ["https://auth.example.com/*"]
    to:
    - operation:
        paths: ["/admin/*"]
    when:
    - key: request.auth.claims[roles]
      values: ["admin"]

  # Engineering department only: /internal endpoints
  - from:
    - source:
        requestPrincipals: ["https://auth.example.com/*"]
    to:
    - operation:
        paths: ["/internal/*"]
    when:
    - key: request.auth.claims[department]
      values: ["engineering"]

  # Write operations on the shared API require "editor" or "admin".
  # Tenant data is excluded so the per-tenant rules above stay authoritative.
  - from:
    - source:
        requestPrincipals: ["https://auth.example.com/*"]
    to:
    - operation:
        methods: ["POST", "PUT", "PATCH", "DELETE"]
        paths: ["/api/*"]
        notPaths: ["/api/tenants/*"]
    when:
    - key: request.auth.claims[roles]
      values: ["editor", "admin"]

  # Read-only access on the shared API
  - from:
    - source:
        requestPrincipals: ["https://auth.example.com/*"]
    to:
    - operation:
        methods: ["GET", "HEAD"]
        paths: ["/api/*"]
        notPaths: ["/api/tenants/*"]
    when:
    - key: request.auth.claims[roles]
      values: ["viewer", "editor", "admin"]
```

Note that the per-tenant rules grant *all methods* on that tenant's data to *any* user of the tenant. If roles matter inside a tenant too, add the role condition to each tenant rule (conditions in one rule are AND'd), or move the logic to the backend.

### Test matrix (including the negative cases)

Policies like this fail silently, so test the requests that should be **denied**, not just the happy path:

| Request | Token | Expected |
|---------|-------|----------|
| `GET /api/tenants/acme/invoices` | `tenant_id: acme` | 200 |
| `GET /api/tenants/globex/invoices` | `tenant_id: acme` | **403** (cross-tenant) |
| `GET /api/tenants/acme/invoices` | none | **403** (no request principal) |
| `GET /admin/users` | `roles: [viewer]` | **403** |
| `POST /api/orders` | `roles: [viewer]` | **403** |
| `POST /api/orders` | `roles: [editor]` | 200 |
| `GET /api/orders` | expired / bad signature | **401** (RequestAuthentication) |
| `GET /signup` with `x-jwt-tenant: globex` | none | 200, but the header must be stripped before the backend |

---

## Debugging Custom Claims Authorization

### 1. Verify JWT Validation

Turn up the JWT and RBAC loggers on the gateway (and turn them back down afterwards):

```bash
istioctl proxy-config log deploy/istio-ingressgateway -n istio-system \
  --level jwt:debug,rbac:debug

kubectl logs deploy/istio-ingressgateway -n istio-system -f | grep -iE 'jwt|rbac'
```

At debug level, the RBAC filter logs `enforced allowed, matched policy ...` or `enforced denied, matched policy ...`, which tells you which policy decided.

### 2. See What the Backend Receives

`x-jwt-payload` and `outputClaimToHeaders` headers are added to the **upstream request**. They are never returned to the client, so you can't see them with `curl` against the gateway. Route a test path to an echo backend that reflects request headers (for example Istio's `httpbin` sample, `/headers`) and look there:

```bash
# httpbin returns each header as a list of values
curl -s -H "Authorization: Bearer $TOKEN" https://api.example.com/headers \
  | jq -r '.headers["X-Jwt-Payload"] | if type == "array" then .[0] else . end' \
  | b64url_decode | jq .    # base64url: use the helper above, plain `base64 -d` can fail
```

### 3. Log Denials in the Access Log

The access log is the reliable record of authorization decisions. With access logging enabled (for example via the Telemetry API), `%RESPONSE_CODE_DETAILS%` tells you *why* a request was rejected:

- `rbac_access_denied_matched_policy[...]` — an AuthorizationPolicy denied it, with the policy name
- a `jwt_authn_access_denied{...}` detail — RequestAuthentication rejected the token (the 401 case)

Prefer this to raising the Envoy log level in production. Also, don't change the gateway with `kubectl set env` if it was installed by Helm or istioctl: the next upgrade reverts it. Put such settings in your install values.

### 4. Use `istioctl analyze` to Check Config

```bash
istioctl analyze -n istio-system
```

The analyzer catches structural problems such as references to missing resources. It does **not** tell you whether a rule is logically too broad or too narrow — only the test matrix above does that. (The CRD schema will also reject invalid fields like a string `audiences` or a `rules:` block on apply.)

### 5. Test with curl

```bash
# Without token — RequestAuthentication lets it through without identity,
# then no rule with requestPrincipals matches:
curl -i https://api.example.com/api/data
# Expected: 403 Forbidden (RBAC: access denied)
# (401 instead if you set presence: REQUIRED on the JWT rule)

# With invalid token
curl -i -H "Authorization: Bearer invalid" \
  https://api.example.com/api/data
# Expected: 401 Unauthorized (JWT validation failed)

# With valid token but insufficient claims
TOKEN=$(create_jwt_with_claims '{"roles": ["viewer"]}')
curl -i -H "Authorization: Bearer $TOKEN" \
  -X POST https://api.example.com/api/data
# Expected: 403 Forbidden (AuthorizationPolicy denies)

# With valid token and correct claims
TOKEN=$(create_jwt_with_claims '{"roles": ["editor"]}')
curl -i -H "Authorization: Bearer $TOKEN" \
  -X POST https://api.example.com/api/data
# Expected: 200 OK (allowed)
```

(`create_jwt_with_claims` stands for whatever your test IdP or token-minting script provides.)

---

## Advanced: Claim Arrays and String Matching

JWT claims can be arrays (like `roles: ["editor", "viewer"]`). AuthorizationPolicy checks if **any value in the claim array matches** any value in the policy's `values` list:

```yaml
# Token has:
# "roles": ["viewer", "editor"]

# Policy with:
when:
- key: request.auth.claims[roles]
  values: ["admin"]
# Result: no match

# Policy with:
when:
- key: request.auth.claims[roles]
  values: ["editor"]  # "editor" is in the token's roles array
# Result: match
```

For string claims (like `tenant_id: "acme"`), the match is exact (or prefix/suffix if you use `*`):

```yaml
# Token has:
# "tenant_id": "acme"

when:
- key: request.auth.claims[tenant_id]
  values: ["acme", "globex"]
# Result: match

when:
- key: request.auth.claims[tenant_id]
  values: ["other"]
# Result: no match
```

Nested claims are supported by chaining brackets:

```yaml
# Token has: {"user": {"department": "engineering"}}
when:
- key: request.auth.claims[user][department]
  values: ["engineering"]
```

For space-delimited claims such as OAuth `scope: "read write"`, list the claim in `spaceDelimitedClaims` on the JWT rule so each scope can be matched individually.

---

## Best Practices

### 1. Always Validate Audience Claims

Ensure tokens are intended for your service:

```yaml
jwtRules:
- issuer: "https://auth.example.com"
  jwksUri: "..."
  audiences: ["api.example.com"]   # ← Critical, and it's a list
```

A token issued for service A shouldn't work on service B. RequestAuthentication enforces `audiences` itself, so you don't need to repeat an `aud` condition in AuthorizationPolicy.

### 2. Bind the Tenant in the Token to the Tenant in the URL

Trusting either one alone is wrong:

```yaml
# ❌ WRONG: only checks the URL — anyone can type any tenant
when:
- key: request.path
  values: ["/api/tenants/acme/"]

# ❌ ALSO WRONG: only checks the token — an acme user can still read /api/tenants/globex/...
when:
- key: request.auth.claims[tenant_id]
  values: ["acme", "globex"]

# ✅ CORRECT: path scope AND matching claim in the same rule (one rule per tenant)
- from:
  - source:
      requestPrincipals: ["https://auth.example.com/*"]
  to:
  - operation:
      paths: ["/api/tenants/acme/{**}"]
  when:
  - key: request.auth.claims[tenant_id]
    values: ["acme"]
```

The token is signed by your auth provider and can't be forged. The URL is chosen by the client, so it must be *checked against* the token, not trusted on its own. If you have too many tenants for per-tenant rules, do this comparison in the backend or in ext_authz.

### 3. Use Deny-by-Default Rules

Once any ALLOW policy applies to a workload, requests that match no ALLOW rule are denied. Make sure:

- every rule requires `requestPrincipals` unless it is deliberately public;
- rule scopes don't overlap in ways that widen access (see "Rules are OR'd");
- cross-cutting constraints are DENY policies.

### 4. Plan for Signing-Key Rotation

Key rotation is your identity provider's job, but how fast the gateway picks up new keys is Istio's. By default **istiod** fetches the `jwksUri` and pushes the keys to proxies. It refetches every `PILOT_JWT_PUB_KEY_REFRESH_INTERVAL` (default 20m). `PILOT_JWT_ENABLE_REMOTE_JWKS` only chooses *who* fetches (istiod, Envoy, or hybrid). The JWT rule's `timeout` only bounds a single fetch. Neither sets a cache duration.

The operational rule that follows: **publish a new key (new `kid`) in the JWKS well before the IdP starts signing with it** — at least one refresh interval, plus margin. Keep the old key published until every token signed with it has expired. Sign with a key the gateway hasn't fetched yet and you'll see a burst of 401s.

### 5. Log Authorization Decisions

Enable access logging for the gateway and include `%RESPONSE_CODE_DETAILS%` (see Debugging §3), and alert on spikes in 401/403 broken down by that detail. `ENVOY_LOG_DEFAULT` controls Envoy's *debug log* verbosity. It is not an audit log, so don't use it as one.

### 6. Keep Tokens Short-Lived

See the revocation caveat at the top: the policy can only see what's in the token. Short `exp` plus refresh tokens, or online introspection for sensitive paths, closes the gap.

---

## Gateway API Ingress

If your ingress is a Kubernetes Gateway API `Gateway` (deployed by Istio), attach RequestAuthentication and AuthorizationPolicy to it with `targetRefs` instead of `selector`. A policy may set one or the other, not both:

```yaml
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: saas-authz
  namespace: ingress          # namespace of the Gateway resource
spec:
  targetRefs:
  - kind: Gateway
    group: gateway.networking.k8s.io
    name: public-gateway
  action: ALLOW
  rules:
  # ... same rules as above
```

---

## Limitations

### 1. Only String and List-of-String Claims

Claim matching supports only claims of type **string or list of string**. You can't match numbers or booleans directly, and there are no comparisons (no "`exp` is within 7 days", no "`level` ≥ 3"). Nested objects *are* reachable via `request.auth.claims[a][b]`, but the leaf still has to be a string or list of strings.

**Workaround:** Have the IdP emit the decision as a string claim (`"tier": "gold"`), or use [ext_authz](/blog/istio-ext-authz-guide/) for real logic.

### 2. No Cross-Attribute Comparisons

A policy can't say "claim X equals path segment Y" or "claim X equals header Z". Every value you match against must be written in the policy. This is why tenant isolation needs per-tenant rules or code.

### 3. Point-in-Time Permissions

Claims reflect the user's permissions **when the token was issued**. Revocations take effect only when the token expires (see Best Practice 6).

---

## When to Use Custom Claims vs ext_authz

| Use Case | Custom Claims | ext_authz |
|----------|---------------|-----------|
| Simple role checks | ✅ Use this | Overkill |
| Tenant isolation, few tenants | ✅ Per-tenant rules | Works |
| Tenant isolation, many tenants | ❌ Can't compare claim to path | ✅ Use this |
| Complex business logic | ❌ Can't do | ✅ Use this |
| Database lookups / revocation checks | ❌ Can't do | ✅ Use this |
| Numeric comparisons on claims | ❌ Can't do | ✅ Use this |
| Per-user rate limiting | ❌ Can't do | ✅ Use this |
| Static claim matching | ✅ Use this | Works, but slower |

---

## Conclusion

Custom JWT claims let you move authorization data into the token. `RequestAuthentication` validates the token. `AuthorizationPolicy` makes decisions on its claims, using `requestPrincipals` and rules with non-overlapping scopes.

For simple cases this is powerful and lightweight: role-based access, a handful of tenants, audience restrictions. Remember its edges: tokenless requests aren't rejected unless a policy requires a principal, claims can't be compared to the URL, and permissions live until the token expires. For anything beyond that, use an external [ext_authz service](/blog/istio-ext-authz-guide/).

---

*Related posts:*
- *[Building a Custom ext_authz Server for Istio](/blog/istio-ext-authz-guide/)*
- *[mTLS Debugging Guide](/blog/mtls-debugging-guide/)*
- *[Istio Observability: Golden Signals for Security Policies](/blog/istio-observability-control-plane/)*
