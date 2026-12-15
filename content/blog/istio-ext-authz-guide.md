---
title: "Building a Custom ext_authz Server for Istio: From Code to Production"
date: 2026-03-20
draft: false
tags: ["istio", "envoy", "security", "authorization", "golang"]
categories: ["security"]
author: "Service Mesh Blog"
description: "How Envoy's ext_authz protocol works, why it's the right approach for custom authorization in Istio, and a complete walkthrough of building and deploying a gRPC ext_authz server."
ShowToc: true
TocOpen: false
---

## The Problem: Custom Auth at the Gateway

You're running Istio. Traffic enters through the Ingress Gateway. You need to enforce authentication — maybe Basic Auth, maybe API keys, maybe a custom token scheme that your organization uses internally.

Istio gives you `RequestAuthentication` for JWT validation and `AuthorizationPolicy` for RBAC. But what if your auth logic doesn't fit neatly into JWT claims or RBAC rules? What if you need to:

- Validate credentials against an internal user database
- Check API keys against a rate-limiting backend
- Implement a custom token format that predates your service mesh
- Apply business-specific authorization rules that change frequently

This is where **ext_authz** comes in.

---

## What is ext_authz?

`ext_authz` is a built-in Envoy filter that delegates authorization decisions to an **external service**. Instead of encoding auth logic in Envoy's configuration, Envoy sends the request metadata to your service, your service says "allow" or "deny", and Envoy enforces the decision.

```mermaid
sequenceDiagram
    participant Client
    participant Gateway as Istio Gateway<br/>(Envoy)
    participant AuthZ as ext_authz<br/>Server
    participant Upstream as Backend<br/>Service

    Client->>Gateway: GET /api/data<br/>Authorization: Basic dXNlcjpwYXNz

    Gateway->>AuthZ: CheckRequest<br/>(method, path, headers)

    alt Credentials Valid
        AuthZ->>Gateway: OK (200)<br/>+ inject x-auth-user header
        Gateway->>Upstream: GET /api/data<br/>x-auth-user: admin
        Upstream->>Gateway: 200 OK
        Gateway->>Client: 200 OK
    else Credentials Invalid
        AuthZ->>Gateway: Denied (403)<br/>{"error": "Invalid credentials"}
        Gateway->>Client: 403 Forbidden<br/>{"error": "Invalid credentials"}
    end
```

The key insight: **Envoy never forwards the request to the upstream if ext_authz denies it.** The denied response goes directly back to the client from the gateway.

---

## ext_authz Protocol: gRPC vs HTTP

Envoy supports two modes for ext_authz:

### gRPC (Recommended)

Your auth server implements the `envoy.service.auth.v3.Authorization` gRPC service. Envoy sends a `CheckRequest` protobuf message, and your server returns a `CheckResponse`.

**Advantages:**
- Strongly typed — protobuf contract between Envoy and your server
- Full request metadata available (headers, path, method, source IP, SNI, etc.)
- Can inject/remove headers on both allow and deny responses
- Better performance — gRPC uses HTTP/2, persistent connections, binary encoding

### HTTP

Your auth server is a plain HTTP endpoint. Envoy forwards selected request headers to your server. If your server returns 200, the request is allowed. Any other status code means denied.

**Advantages:**
- Simpler to implement — any HTTP server works
- Easier to test with `curl`

**Disadvantages:**
- Less control over what request metadata you receive: only the headers you list in `includeRequestHeadersInCheck` (plus a few defaults) are forwarded
- Header handling is driven by allowlists in the mesh config (`headersToUpstreamOnAllow`, `headersToDownstreamOnDeny`, `headersToDownstreamOnAllow`) rather than by a typed response
- Text-based HTTP/1.1 overhead

Both work in production. The HTTP provider is a good fit when you already have an HTTP auth service, such as `oauth2-proxy`, and its `headersToUpstreamOnAllow` can pass identity headers to the backend. **We recommend gRPC for new servers you write yourself**: the protobuf contract, the full `AttributeContext`, and per-response header add/remove make the server easier to get right.

---

## The gRPC Protocol in Detail

The ext_authz gRPC interface is defined in Envoy's protobuf spec. Here's what matters:

### CheckRequest — What Envoy Sends

When a request arrives at the gateway, Envoy constructs a `CheckRequest` and sends it to your server. Here is a trimmed view of the messages that matter. Field numbers are omitted; see [`attribute_context.proto`](https://www.envoyproxy.io/docs/envoy/latest/api-v3/service/auth/v3/attribute_context.proto) and [`external_auth.proto`](https://www.envoyproxy.io/docs/envoy/latest/api-v3/service/auth/v3/external_auth.proto) for the full definitions:

```protobuf
message CheckRequest {
  AttributeContext attributes;
}

message AttributeContext {
  Peer source;          // sender of the last hop (address, principal, ...)
  Peer destination;     // the Envoy proxy that received the request
  Request request;      // wrapper: {time, http}
  map<string, string> context_extensions;
  // ... metadata_context, route_metadata_context, tls_session
}

message Request {
  google.protobuf.Timestamp time;
  HttpRequest http;     // hence req.GetAttributes().GetRequest().GetHttp() in Go
}

message HttpRequest {
  string id;
  string method;
  map<string, string> headers;  // lowercased keys
  // header_map               // used instead of headers when encode_raw_headers is set
  string path;                  // request target AS SENT, including the query string
  string host;
  string scheme;
  string query;
  string fragment;
  int64 size;
  string protocol;
  string body;                  // empty unless includeRequestBodyInCheck is configured
  bytes raw_body;
}
```

Two details bite people:

- **`path` includes the query string.** `/health?x=1` is not equal to `/health`, so strip the query before you match.
- **`source.address` is the previous hop, not necessarily the client.** At an ingress gateway it is usually the load balancer or node IP. To see the real client IP you need `externalTrafficPolicy: Local`, PROXY protocol, or `X-Forwarded-For` handling with the right `numTrustedProxies` in the gateway's proxy config.

With those caveats, your auth server receives what it needs to make a decision: method, path, host, all headers (including `Authorization`, cookies, API keys), and peer information.

### CheckResponse — What Your Server Returns

Your server returns one of two responses:

**Allow:**

```protobuf
CheckResponse {
  status: OK
  ok_response: {
    // Headers to ADD to the request before forwarding upstream
    headers: [
      {key: "x-auth-user", value: "admin"},
      {key: "x-auth-roles", value: "editor,viewer"}
    ]
  }
}
```

**Deny:**

```protobuf
CheckResponse {
  status: PERMISSION_DENIED
  denied_response: {
    status: {code: 403}
    headers: [
      {key: "content-type", value: "application/json"}
    ]
    body: '{"error": "Invalid credentials"}'
  }
}
```

The deny response is powerful — you control the exact HTTP status code, headers, and body that the client receives. No generic "RBAC: access denied" messages.

---

## Building the ext_authz Server

Let's build a gRPC ext_authz server in Go that implements Basic Auth. It's a teaching sample, but it avoids the classic mistakes (spoofable identity headers, prefix-match bypasses, plaintext passwords) so you can use it as a starting point. Before production you would still add things like rate limiting on failed logins, metrics, and a real user store. The complete source is in the [`ext-authz-app/`](https://github.com/nirvanagit/servicemeshblog/tree/main/ext-authz-app) directory of this blog's repo.

### Project Structure

```
ext-authz-app/
├── main.go              # gRPC server + auth logic
├── go.mod
├── Dockerfile           # Multi-stage distroless build
└── k8s/
    ├── deployment.yaml  # Kubernetes deployment + service + secret
    └── istio.yaml       # AuthorizationPolicy + mesh config
```

### The Core: Implementing the Check RPC

The heart of the server is the `Check` method. Envoy calls this for every request:

```go
// identityHeaders are request headers whose values this server asserts.
// The backend trusts them, so a client must never be able to set them itself.
var identityHeaders = []string{"x-auth-user"}

func (s *AuthServer) Check(
    _ context.Context,
    req *auth.CheckRequest,
) (*auth.CheckResponse, error) {

    httpReq := req.GetAttributes().GetRequest().GetHttp()
    path := httpReq.GetPath()       // includes the query string
    headers := httpReq.GetHeaders()

    // 1. Public paths: exact match, or segment-aware prefix for entries ending in "/".
    //    Strip any client-supplied identity headers before letting the request through.
    if isAllowedPath(path, s.config.AllowedPaths) {
        return allowResponse("allowed-path"), nil // sets HeadersToRemove: identityHeaders
    }

    // 2. Extract the Authorization header
    authHeader, exists := headers["authorization"]
    if !exists {
        return deniedResponse(401, "Authorization header required"), nil
    }

    // 3. Parse Basic auth credentials
    username, password, ok := parseBasicAuth(authHeader)
    if !ok {
        return deniedResponse(401, "Malformed Basic auth"), nil
    }

    // 4. Verify against the stored bcrypt hash. Unknown users are checked against
    //    a dummy hash so they take as long as a wrong password.
    hash, userExists := s.config.Users[username]
    if !userExists {
        hash = string(dummyHash)
    }
    if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil || !userExists {
        return deniedResponse(403, "Invalid credentials"), nil
    }

    // 5. Allowed — set the identity header for the upstream. In OkHttpResponse,
    //    append defaults to false, so this OVERWRITES any x-auth-user the client sent.
    return &auth.CheckResponse{
        Status: &status.Status{Code: int32(codes.OK)},
        HttpResponse: &auth.CheckResponse_OkResponse{
            OkResponse: &auth.OkHttpResponse{
                Headers: []*core.HeaderValueOption{
                    {Header: &core.HeaderValue{Key: "x-auth-user", Value: username}},
                    {Header: &core.HeaderValue{Key: "x-auth-decision", Value: "allowed"}},
                },
            },
        },
    }, nil
}

// isAllowedPath matches the path (query stripped) exactly, or by prefix only when
// the allowed entry ends in "/". So "/health" does NOT match "/healthz-admin",
// and "/public/" does NOT match "/publicadmin".
func isAllowedPath(rawPath string, allowed []string) bool {
    path := rawPath
    if i := strings.IndexAny(path, "?#"); i >= 0 {
        path = path[:i]
    }
    for _, a := range allowed {
        if a == "" {
            continue
        }
        if strings.HasSuffix(a, "/") {
            if strings.HasPrefix(path, a) {
                return true
            }
        } else if path == a {
            return true
        }
    }
    return false
}
```

**Key design decisions:**

1. **Public paths are matched exactly, or by prefix only on a `/` boundary.** A naive `strings.HasPrefix(path, "/health")` also matches `/healthz-admin` and `/health-internal/...`, and since `path` contains the query string, an exact comparison without stripping it is wrong too. Keep the gateway's path normalization on (the default) so `/./health` or `/%2e/health` tricks are normalized before they reach you. Better still, exclude truly public paths **in the AuthorizationPolicy** (`notPaths`) and keep this list short.
2. **Identity headers can't be spoofed.** On an authenticated allow, the server *overwrites* `x-auth-user`. On a public-path allow, it returns `headers_to_remove: ["x-auth-user"]`. Requests that never reach ext_authz (paths excluded by `notPaths`) need the same treatment at the route level. See [Step 3](#step-3-apply-the-authorizationpolicy).
3. **Passwords are stored as bcrypt hashes.** `USERS_JSON` (from a Kubernetes Secret) maps usernames to bcrypt hashes, never plaintext. `bcrypt.CompareHashAndPassword` does the comparison in constant time. A plain `!=` on strings leaks timing. The server refuses to start without `USERS_JSON` or with a value that isn't a bcrypt hash, and `ext-authz-server hash-password` generates a hash from stdin.
4. **On failure, we return structured JSON**, not a plain text error.

Backends should still trust `x-auth-user` **only on traffic that came through the gateway**. Enforce that with an AuthorizationPolicy on the backend that admits only the gateway's service account, so no other workload in the mesh can call it directly with a forged header.

### Building the Deny Response

When you deny a request, you control the full response the client sees:

```go
func deniedResponse(httpStatus int, message string) *auth.CheckResponse {
    return &auth.CheckResponse{
        Status: &status.Status{
            Code: int32(codes.PermissionDenied),
        },
        HttpResponse: &auth.CheckResponse_DeniedResponse{
            DeniedResponse: &auth.DeniedHttpResponse{
                Status: &envoy_type.HttpStatus{
                    Code: envoy_type.StatusCode(httpStatus),
                },
                Headers: []*core.HeaderValueOption{
                    {Header: &core.HeaderValue{Key: "x-auth-decision", Value: "denied"}},
                    {Header: &core.HeaderValue{Key: "content-type", Value: "application/json"}},
                },
                Body: fmt.Sprintf(`{"error": "%s"}`, message),
            },
        },
    }
}
```

(The oneof wrapper in the Go bindings is `CheckResponse_DeniedResponse`, whose field holds a `DeniedHttpResponse`.)

The client then gets a JSON error with the status and headers you chose. Abridged, with other response headers omitted:

```bash
$ curl -i https://api.example.com/api/data
HTTP/2 401
x-auth-decision: denied
content-type: application/json

{"error": "Authorization header required"}
```

---

## Deploying to Kubernetes + Istio

### Step 1: Deploy the ext_authz Server

```bash
# Create the namespace and deploy
kubectl apply -f ext-authz-app/k8s/deployment.yaml

# Create the credentials Secret: username -> bcrypt hash (never plaintext)
HASH=$(printf '%s' "$ADMIN_PASSWORD" | (cd ext-authz-app && go run . hash-password))
kubectl -n auth create secret generic ext-authz-users \
  --from-literal=users.json="{\"admin\":\"$HASH\"}"

# Verify it's running
kubectl get pods -n auth
# NAME                         READY   STATUS    RESTARTS   AGE
# ext-authz-6d4f8b7c9-x2k4p   2/2     Running   0          30s
# ext-authz-6d4f8b7c9-m8n3q   2/2     Running   0          30s
```

The deployment includes:
- **2 replicas** for high availability
- **Resource limits** (200m CPU, 128Mi memory) — ext_authz servers are lightweight
- **Health probes** on the HTTP health endpoint (port 8080)
- **Credentials in a Kubernetes Secret** as bcrypt hashes, created out of band rather than committed with the manifests
- **Sidecar injection** on the `auth` namespace, so the gateway→auth-server hop is mTLS (see [Securing the Auth Server](#securing-the-auth-server))

### Step 2: Register the Provider in Istio's Mesh Config

Istio needs to know about your ext_authz service. Add it under `meshConfig.extensionProviders` **in your install configuration**, so it survives upgrades. Editing the `istio` ConfigMap by hand (`kubectl edit configmap istio -n istio-system`) works for a quick experiment, but the next `istioctl install` or Helm upgrade overwrites it.

With IstioOperator:

```yaml
apiVersion: install.istio.io/v1alpha1
kind: IstioOperator
spec:
  meshConfig:
    extensionProviders:
    - name: "ext-authz-grpc"
      envoyExtAuthzGrpc:
        service: "ext-authz.auth.svc.cluster.local"
        port: 9001
        timeout: 3s
        failOpen: false
        statusOnError: "503"
```

With Helm, put the same `meshConfig:` block in the `istiod` chart's values file and run `helm upgrade`.

No istiod restart is needed: istiod watches the mesh configuration. The official [ext_authz task](https://istio.io/latest/docs/tasks/security/authorization/authz-custom/) has no restart step either. Restarting the control plane just to pick up the change adds needless disruption.

**Configuration explained:**

| Field | Value | Why |
|-------|-------|-----|
| `service` | `ext-authz.auth.svc.cluster.local` | Full DNS name of the auth service |
| `port` | `9001` | gRPC port |
| `timeout` | `3s` | Max time to wait for an auth decision (the default is 600s, far too long) |
| `failOpen` | `false` | If the auth server is unreachable or errors, **reject** the request. Set to `true` only if availability > security |
| `statusOnError` | `"503"` | Status returned when the auth server can't be reached. The default is `403`, which looks exactly like a real denial; `503` makes outages visible in dashboards and retryable by clients |

### Step 3: Apply the AuthorizationPolicy

Now tell Istio **where** to enforce ext_authz:

```yaml
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: ext-authz-gateway
  namespace: istio-system
spec:
  selector:
    matchLabels:
      istio: ingressgateway
  action: CUSTOM
  provider:
    name: ext-authz-grpc
  rules:
  - to:
    - operation:
        paths: ["/*"]
        notPaths: ["/healthz", "/readyz"]
```

```bash
kubectl apply -f ext-authz-app/k8s/istio.yaml
```

**What this does:**
- Applies to the **Istio Ingress Gateway** (`istio: ingressgateway`)
- Uses the `CUSTOM` action, which delegates to the named provider
- Applies to all paths **except** the two exact health-check paths
- The `notPaths` exclusion happens at the Envoy level — these requests never hit your auth server

Because excluded requests never reach ext_authz, nothing strips a client-supplied `x-auth-user` from them. If those paths route to a backend that reads the header, remove it on the route:

```yaml
# VirtualService route for paths excluded from ext_authz
  http:
  - match:
    - uri:
        exact: /healthz
    headers:
      request:
        remove: ["x-auth-user"]
    route:
    - destination:
        host: api.default.svc.cluster.local
```

**Gateway API and ambient.** If your ingress is a Gateway API `Gateway`, attach the same policy with `targetRefs` (`kind: Gateway`, `group: gateway.networking.k8s.io`) instead of `selector`. In ambient mode, ztunnel only enforces L4 policy, so a `CUSTOM` policy for in-mesh services must target a **waypoint** with `targetRefs`.

### Step 4: Test It

```bash
Basic credentials are only base64-encoded, so **always send them over HTTPS**. The examples assume the gateway serves `api.example.com` with TLS:

```bash
GATEWAY_IP=$(kubectl -n istio-system get svc istio-ingressgateway \
  -o jsonpath='{.status.loadBalancer.ingress[0].ip}')
RESOLVE="--resolve api.example.com:443:$GATEWAY_IP"

# No credentials — should get 401
curl -i $RESOLVE https://api.example.com/api/data
# 401, body: {"error": "Authorization header required"}

# Wrong credentials — should get 403
curl -i $RESOLVE -u wronguser:wrongpass https://api.example.com/api/data
# 403, body: {"error": "Invalid credentials"}

# Valid credentials — should get 200
curl -i $RESOLVE -u "admin:$ADMIN_PASSWORD" https://api.example.com/api/data
# 200 — the response comes from your backend

# Spoofing attempt on a public path — the header must not reach the backend
curl -i $RESOLVE -H 'x-auth-user: admin' https://api.example.com/public/info
```

`x-auth-user` is added to the **upstream request**, not to the response, so you won't see it in curl's output. To confirm what the backend receives, point a test route at an echo service such as Istio's `httpbin` sample and request `/headers`. The authenticated call should show `X-Auth-User: admin`. The spoofing attempt should show no `X-Auth-User` at all.

---

## How ext_authz Maps to Envoy Config

When you apply the `AuthorizationPolicy` with `action: CUSTOM`, Istio translates it into an Envoy `ext_authz` HTTP filter in the gateway's listener config. You can inspect it:

```bash
istioctl proxy-config listener deploy/istio-ingressgateway \
  -n istio-system -o json | jq '
    .[].filterChains[].filters[]
    | select(.name == "envoy.filters.network.http_connection_manager")
    | .typedConfig.httpFilters[]
    | select(.name == "envoy.filters.http.ext_authz")
  '
```

Output (abridged; the exact set of fields varies by Istio version):

```json
{
  "name": "envoy.filters.http.ext_authz",
  "typedConfig": {
    "@type": "type.googleapis.com/envoy.extensions.filters.http.ext_authz.v3.ExtAuthz",
    "grpcService": {
      "envoyGrpc": {
        "clusterName": "outbound|9001||ext-authz.auth.svc.cluster.local",
        "authority": "ext-authz.auth.svc.cluster.local"
      },
      "timeout": "3s"
    },
    "failureModeAllow": false,
    "transportApiVersion": "V3"
  }
}
```

There is no `withRequestBody` block here, because this provider doesn't set `includeRequestBodyInCheck`. Envoy therefore doesn't buffer the body, and `HttpRequest.body` is empty in the `CheckRequest`.

The ext_authz filter is inserted **before** the router filter in the HTTP filter chain. This means auth is evaluated before any routing or upstream connection happens.

---

## Architecture: Where ext_authz Fits in the Request Path

```mermaid
graph LR
    subgraph Gateway["Istio Ingress Gateway (Envoy)"]
        direction LR
        L["Listener<br/>:443"] --> TLS["TLS<br/>Termination"]
        TLS --> HCM["HTTP Connection<br/>Manager"]
        HCM --> EXT["1. CUSTOM<br/>ext_authz filter"]
        EXT --> DENY["2. DENY<br/>policies (RBAC)"]
        DENY --> ALLOW["3. ALLOW<br/>policies (RBAC)"]
        ALLOW --> ROUTER["Router<br/>Filter"]
    end

    Client(("Client")) --> L
    ROUTER --> Upstream["Backend<br/>Service"]
    EXT -.->|"gRPC Check"| AuthZ["ext_authz<br/>Server"]

    style EXT fill:#fff3e0,stroke:#e65100,stroke-width:2px
    style AuthZ fill:#e8f5e9,stroke:#2e7d32,stroke-width:2px
    style Gateway fill:#e3f2fd,stroke:#1565c0,stroke-width:2px
```

**Evaluation order matters.** The [AuthorizationPolicy reference](https://istio.io/latest/docs/reference/config/security/authorization-policy/) is explicit: "the CUSTOM action is evaluated first, then the DENY action, and finally the ALLOW action."

1. **CUSTOM (ext_authz)**: your auth server is called for every request the CUSTOM policy's rules match. If it denies, the request stops here.
2. **DENY policies**: evaluated next. A match rejects the request.
3. **ALLOW policies**: evaluated last. If any ALLOW policy applies to the workload, the request must match one of them.
4. **Router**: reached only if all of the above pass.

One consequence: a `DENY` policy (say, an IP blocklist) does **not** spare your auth server any work. ext_authz has already been called, and paid for, by the time the DENY rule rejects the request. If you need to shed load before ext_authz, narrow the CUSTOM policy's rules so those requests don't match it. Use something cheap upstream of the gateway, such as a WAF or a rate limit, for volumetric attacks.

## Performance Considerations

ext_authz adds a **network round-trip** to every request that triggers it. Here's how to minimize the impact:

### 1. Keep the Auth Server Close

Deploy ext_authz pods in the **same cluster and ideally the same node pool** as your gateway. Cross-zone latency adds up.

```yaml
# Prefer scheduling near the gateway
affinity:
  podAffinity:
    preferredDuringSchedulingIgnoredDuringExecution:
    - weight: 100
      podAffinityTerm:
        labelSelector:
          matchLabels:
            istio: ingressgateway
        topologyKey: kubernetes.io/hostname
```

### 2. Use notPaths for Static Assets, Not an Allowlist of Protected Paths

To skip auth checks on static assets, health probes or public endpoints, **match everything and carve out narrow exceptions**:

```yaml
rules:
- to:
  - operation:
      paths: ["/*"]
      notPaths: ["/healthz", "/readyz", "/static/*"]
```

Avoid the inverse, listing only the paths you want protected (`paths: ["/api/*", "/admin/*"]`). **A request that no CUSTOM policy matches is not checked at all.** With an allowlist, `/api` without the trailing slash, a differently-cased `/API/x`, or any route added later goes straight to the backend without authentication. In other words, it fails open by default. With `/*` plus exact `notPaths`, a new route is protected until you deliberately exempt it.

### 3. Set Aggressive Timeouts

If the auth server is slow or down, don't let it block all traffic:

```yaml
envoyExtAuthzGrpc:
  timeout: 1s        # Fail fast
  failOpen: false     # But still deny on timeout (secure default)
```

### 4. Measure the Overhead

Measure it in your own environment. Run a load generator in a pod you deploy for the purpose (the Istio `sleep`/`curl` samples don't ship one; `fortio` or a pod with `wrk` both work). Send **the same request, with the same credentials, in both runs**, and toggle only the CUSTOM policy:

```bash
# Run 1: CUSTOM policy removed
kubectl delete authorizationpolicy ext-authz-gateway -n istio-system
kubectl exec deploy/loadgen -- wrk -t2 -c10 -d30s \
  -H "Authorization: Basic $CREDS" https://api.example.com/api/test

# Run 2: CUSTOM policy applied
kubectl apply -f ext-authz-app/k8s/istio.yaml
kubectl exec deploy/loadgen -- wrk -t2 -c10 -d30s \
  -H "Authorization: Basic $CREDS" https://api.example.com/api/test
```

Compare p50 and p99 latency, not just the average. As an illustrative order of magnitude, not a benchmark: a gRPC ext_authz server in the same cluster typically adds well under a millisecond at p50 for a cheap decision. Your auth logic's own cost dominates beyond that. bcrypt, for example, is deliberately slow (tens of milliseconds at the default cost), so a real Basic-auth deployment should cache successful verifications briefly or move to tokens.

---

## ext_authz vs Other Istio Auth Approaches

| Approach | Best For | Limitation |
|----------|----------|-----------|
| **RequestAuthentication** (JWT) | Standard JWT/OIDC tokens | Only validates JWT — can't do custom token formats or database lookups |
| **AuthorizationPolicy** (RBAC) | Path/method/header-based rules | Static rules — can't call external systems for decisions |
| **EnvoyFilter** (inline basic auth) | Simplest possible basic auth | Credentials in Envoy config, no external validation, hard to update |
| **ext_authz (gRPC)** | Custom auth logic, external lookups, dynamic rules | Adds network latency, requires deploying/maintaining a service |
| **ext_authz (HTTP)** | Quick prototyping | Less control than gRPC, no typed contract |
| **WASM filter** | Auth logic that must run in-process | Sandbox limitations, debugging difficulty, memory overhead |
| **ext_proc** | Auth that needs request/response body inspection | Higher latency, more complex protocol |

**Rule of thumb:** Start with `RequestAuthentication` + `AuthorizationPolicy` if your tokens are JWTs. Use ext_authz when you outgrow those.

---

## Debugging ext_authz

### Check if the Filter is Applied

```bash
# Verify the ext_authz filter exists in the gateway config
istioctl proxy-config listener deploy/istio-ingressgateway \
  -n istio-system -o json | grep ext_authz
```

### Enable Debug Logging

```bash
# On the gateway
istioctl proxy-config log deploy/istio-ingressgateway \
  -n istio-system --level ext_authz:debug

# Watch the gateway logs
kubectl logs deploy/istio-ingressgateway -n istio-system -f | grep ext_authz
```

### Check the Auth Server Logs

```bash
kubectl logs deploy/ext-authz -n auth -f
# [ext-authz] GET /api/data
# [ext-authz] ALLOWED: user=admin on GET /api/data
```

### Common Failure Modes

| Symptom | Cause | Fix |
|---------|-------|-----|
| All requests return 403 (or your `statusOnError`) | Auth server unreachable + `failOpen: false`. With the default `statusOnError` of 403, an outage looks identical to a denial | Set `statusOnError: "503"`; check service DNS, port, mTLS/authorization on the auth namespace, and the `ext_authz.error` stat |
| Auth server never receives requests | `extensionProvider` name mismatch | Verify the name in `AuthorizationPolicy.provider` matches `meshConfig.extensionProviders[].name` |
| Auth works but upstream gets no `x-auth-user` header | Header injection not configured | Ensure `ok_response.headers` is set in `CheckResponse` |
| Intermittent 503s (with `statusOnError: "503"`) | Auth server pod restarts or overload: Check calls error or time out | Increase resource limits, add replicas, set a PodDisruptionBudget |
| Requests hang for 3 seconds then fail | Auth server is slow, hitting timeout | Profile the auth server, optimize DB lookups |

### Alert on ext_authz Errors

The ext_authz filter keeps counters under `cluster.<route target cluster>.ext_authz.`: `ok`, `denied`, `error`, `failure_mode_allowed`, among others. Alert on a non-zero rate of `error`. If you ever run with `failOpen: true`, also alert on `failure_mode_allowed`, because each increment is a request that skipped authentication. These stats may need to be included via `proxyStatsMatcher` (for example `inclusionRegexps: [".*ext_authz.*"]` in the gateway's proxy config) before they are exported to Prometheus. You can always read them directly:

```bash
kubectl exec deploy/istio-ingressgateway -n istio-system -- \
  pilot-agent request GET stats | grep ext_authz
```

### Securing the Auth Server

Every `CheckRequest` carries the client's credentials: the `Authorization` header, cookies, API keys. Treat the gateway→auth-server hop as sensitive:

- **Keep the auth server in the mesh** (sidecar-injected `auth` namespace) with **STRICT** mTLS, so credentials never cross the network in plaintext.
- **Allow only the gateway's identity** to call it. Otherwise any workload in the mesh can use it as a password oracle.

```yaml
apiVersion: security.istio.io/v1
kind: PeerAuthentication
metadata:
  name: default
  namespace: auth
spec:
  mtls:
    mode: STRICT
---
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: ext-authz-allow-gateway
  namespace: auth
spec:
  selector:
    matchLabels:
      app: ext-authz
  action: ALLOW
  rules:
  - from:
    - source:
        # adjust to your gateway's service account
        principals: ["cluster.local/ns/istio-system/sa/istio-ingressgateway-service-account"]
    to:
    - operation:
        ports: ["9001"]
```

Kubelet probes on port 8080 are unaffected: Istio rewrites them to go through the sidecar agent.

Don't reach for a `PERMISSIVE` PeerAuthentication to "make it work". PeerAuthentication configures the *server-side sidecar*, so it has no effect on an auth server without a sidecar. With auto mTLS, the gateway already sends plaintext to endpoints that have no sidecar. On an injected auth server, PERMISSIVE only weakens security. If you do run the auth server outside the mesh, you have to protect that hop yourself, for example with TLS on the gRPC server and a DestinationRule with `tls.mode: SIMPLE`.

As for client IPs: the auth server gets the request's source from `CheckRequest.attributes.source`, not from the TCP connection it receives. See the client-IP caveat in [CheckRequest — What Envoy Sends](#checkrequest--what-envoy-sends).

---

## Going Beyond Basic Auth

The ext_authz pattern is not limited to Basic Auth. The same gRPC interface supports:

- **API key validation** — read `x-api-key` header, validate against a database
- **OAuth2 token introspection** — call your OAuth provider's introspection endpoint
- **Custom HMAC signatures** — validate request signatures for webhook endpoints
- **Multi-tenant isolation** — check that the authenticated tenant can access the requested path
- **Feature flags** — allow/deny based on feature flag state from LaunchDarkly or similar
- **Request rate limiting** — combine auth with per-user rate limit checks in a single call

The ext_authz server is your code, your logic, your language. Envoy just delegates the decision.

---

## Conclusion

ext_authz is the escape hatch when Istio's built-in auth primitives aren't enough. The gRPC protocol gives you full access to request metadata, typed responses, and header injection. The operational cost is one additional service to deploy — but for teams that need custom auth logic, it's far simpler than maintaining WASM filters or forking Envoy.

Start with the [sample ext_authz server](https://github.com/nirvanagit/servicemeshblog/tree/main/ext-authz-app) in this blog's repo, swap the Basic Auth logic for your own, and deploy it alongside your Istio gateway.

---

*Related posts:*
- *[mTLS Debugging Guide](/blog/mtls-debugging-guide/)*
- *[How WebAssembly Actually Works Inside Envoy Proxy](/blog/how-wasm-works-in-envoy/)*
- *[Envoy Config Dump Explained](/blog/envoy-config-dump-explained/)*
