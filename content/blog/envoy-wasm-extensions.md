---
title: "Building Envoy WASM Filters: From Hello World to Production"
date: 2026-02-20
draft: false
tags: ["envoy", "wasm", "golang", "kubernetes", "istio"]
categories: ["traffic-management"]
author: "Service Mesh Blog"
description: "A practical guide to building, testing, and deploying WebAssembly extensions for Envoy Proxy — with real Go examples and production deployment patterns."
cover:
  image: ""
  alt: "Envoy WASM Filter Pipeline"
  caption: ""
  relative: false
ShowToc: true
TocOpen: false
---

## Why WASM for Envoy?

Envoy's native C++ extension points (HTTP filters, network filters, access loggers) are powerful but require recompiling Envoy itself. WebAssembly (WASM) changes this: compile your extension once, deploy it to any Envoy instance without rebuilding.

Use cases for WASM filters:
- Custom authentication (e.g., validating proprietary JWT claims)
- Request/response transformation (header manipulation, body rewriting)
- Custom rate limiting logic
- Request routing based on business rules
- Telemetry enrichment with business metadata

## The proxy-wasm ABI

WASM filters communicate with Envoy through the **proxy-wasm ABI** — a well-defined interface covering:
- HTTP lifecycle hooks (`onRequestHeaders`, `onRequestBody`, `onResponseHeaders`, etc.)
- Shared data stores (shared KV store accessible across filter instances)
- Timer callbacks
- gRPC calls to external services
- Metrics

For Go developers, the SDK is [`github.com/proxy-wasm/proxy-wasm-go-sdk`](https://github.com/proxy-wasm/proxy-wasm-go-sdk). It builds with the **upstream Go compiler (1.24+)**, targeting `wasip1`.

> **Using the old SDK?** `github.com/tetratelabs/proxy-wasm-go-sdk` (built with TinyGo) was archived in April 2025. The `proxy-wasm` org SDK is its successor. Your API code mostly carries over, but the import paths, the toolchain (upstream Go instead of TinyGo) and the build command change, and you need Envoy ≥ 1.33 on the host.

## Building a Custom Header Filter in Go

### Prerequisites

- **Go 1.24 or later** (upstream Go; TinyGo isn't needed)
- **An Envoy ≥ 1.33 host.** The SDK relies on host imports added in that release, so check which Envoy version your Istio release ships.
- **Optional: [`oras`](https://oras.land/)** if you want to push the module as an OCI artifact instead of building a container image

```bash
go version   # must report go1.24 or newer
go mod init example.com/my-wasm-filter
go get github.com/proxy-wasm/proxy-wasm-go-sdk
```

### Project Structure

```
my-wasm-filter/
├── main.go
├── go.mod
└── Makefile
```

### Writing the Filter

```go
// main.go
package main

import (
    "github.com/proxy-wasm/proxy-wasm-go-sdk/proxywasm"
    "github.com/proxy-wasm/proxy-wasm-go-sdk/proxywasm/types"
)

// With upstream Go's wasip1 reactor build, main() stays empty and
// contexts are registered in init().
func main() {}

func init() {
    proxywasm.SetVMContext(&vmContext{})
}

type vmContext struct {
    // Default no-op implementations for the VMContext methods we don't override.
    types.DefaultVMContext
}

func (*vmContext) NewPluginContext(contextID uint32) types.PluginContext {
    return &pluginContext{}
}

type pluginContext struct {
    // Provides OnPluginDone, OnQueueReady, OnTick, NewTcpContext, etc.
    // Without it, pluginContext doesn't implement types.PluginContext.
    types.DefaultPluginContext
}

func (*pluginContext) OnPluginStart(pluginConfigurationSize int) types.OnPluginStartStatus {
    // Read per-plugin settings here with proxywasm.GetPluginConfiguration()
    // if you pass pluginConfig in the WasmPlugin resource.
    return types.OnPluginStartStatusOK
}

func (*pluginContext) NewHttpContext(contextID uint32) types.HttpContext {
    return &httpContext{contextID: contextID}
}

type httpContext struct {
    types.DefaultHttpContext
    contextID uint32
}

// Called when request headers arrive
func (ctx *httpContext) OnHttpRequestHeaders(numHeaders int, endOfStream bool) types.Action {
    // Read an existing header
    userAgent, err := proxywasm.GetHttpRequestHeader("user-agent")
    if err != nil {
        proxywasm.LogWarnf("failed to get user-agent header: %v", err)
    }

    // Add a custom header
    if err := proxywasm.AddHttpRequestHeader("x-envoy-wasm-filter", "active"); err != nil {
        proxywasm.LogErrorf("failed to add header: %v", err)
        return types.ActionContinue
    }

    // Debug level: an info log on every request is noisy at scale.
    proxywasm.LogDebugf("processed request from user-agent: %s", userAgent)
    return types.ActionContinue
}

// Called when response headers arrive
func (ctx *httpContext) OnHttpResponseHeaders(numHeaders int, endOfStream bool) types.Action {
    // Remove a response header for security
    if err := proxywasm.RemoveHttpResponseHeader("server"); err != nil {
        proxywasm.LogWarnf("failed to remove server header: %v", err)
    }

    // Set security headers. Replace (rather than Add) so we don't create
    // duplicates when the upstream already sets the header.
    headers := [][2]string{
        {"x-content-type-options", "nosniff"},
        {"x-frame-options", "DENY"},
        // Browsers only honor HSTS over HTTPS.
        {"strict-transport-security", "max-age=31536000; includeSubDomains"},
    }
    for _, h := range headers {
        if err := proxywasm.ReplaceHttpResponseHeader(h[0], h[1]); err != nil {
            proxywasm.LogWarnf("failed to set %s: %v", h[0], err)
        }
    }

    return types.ActionContinue
}
```

We deliberately don't send `x-xss-protection: 1; mode=block`. That header is deprecated, and current guidance is to omit it or send `0`. If you want a `Content-Security-Policy`, set it per application, because a generic policy injected at the proxy can easily break pages.

### Building the WASM Binary

Note that the recipe lines in a Makefile must be indented with a **tab**, not spaces, or `make` fails with "missing separator".

```makefile
# Makefile
.PHONY: build test

build:
	GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o filter.wasm .

test:
	go test -v ./...
```

```bash
make build
ls -lh filter.wasm
```

### Unit Testing WASM Filters

The proxy-wasm Go SDK includes a host emulator (`proxytest`) that lets you unit test filters with plain `go test`, without Envoy or a Wasm build:

```go
// main_test.go
package main

import (
    "testing"
    "github.com/stretchr/testify/require"
    "github.com/proxy-wasm/proxy-wasm-go-sdk/proxywasm/proxytest"
    "github.com/proxy-wasm/proxy-wasm-go-sdk/proxywasm/types"
)

func TestOnHttpRequestHeaders(t *testing.T) {
    opt := proxytest.NewEmulatorOption().WithVMContext(&vmContext{})
    host, reset := proxytest.NewHostEmulator(opt)
    defer reset()

    // Initialize plugin
    require.Equal(t, types.OnPluginStartStatusOK, host.StartPlugin())

    // Create HTTP context
    id := host.InitializeHttpContext()

    // Simulate request headers
    hs := [][2]string{
        {":authority", "example.com"},
        {":method", "GET"},
        {":path", "/api/v1/resource"},
        {"user-agent", "curl/7.68.0"},
    }
    action := host.CallOnRequestHeaders(id, hs, false)
    require.Equal(t, types.ActionContinue, action)

    // Verify our header was added
    resultHeaders := host.GetCurrentRequestHeaders(id)
    found := false
    for _, h := range resultHeaders {
        if h[0] == "x-envoy-wasm-filter" && h[1] == "active" {
            found = true
        }
    }
    require.True(t, found, "x-envoy-wasm-filter header should be present")
}
```

## Deploying to Istio

### Store the WASM in an OCI Registry

Istio's image fetcher implements the [Wasm Image Specification](https://github.com/solo-io/wasm/blob/master/spec/README.md). The simplest compatible layout is the "compat" variant: a single-layer image whose layer contains the module as `plugin.wasm`. The image layout is what makes or breaks Istio's fetch, so here's the whole Dockerfile:

```dockerfile
# Dockerfile
FROM scratch
COPY filter.wasm ./plugin.wasm
```

```bash
# Build and push to an OCI registry (Docker Hub, GHCR, ECR, ...)
docker build -t ghcr.io/yourorg/header-filter:v1.0.0 \
  --label "org.opencontainers.image.title=header-filter" .
docker push ghcr.io/yourorg/header-filter:v1.0.0

# Record the digest. You'll pin to it below.
docker buildx imagetools inspect ghcr.io/yourorg/header-filter:v1.0.0
```

Alternatively, push a Wasm OCI artifact directly with [`oras`](https://oras.land/), using the spec's `application/vnd.module.wasm.content.layer.v1+wasm` layer media type.

### Apply via WasmPlugin CRD

```yaml
apiVersion: extensions.istio.io/v1alpha1
kind: WasmPlugin
metadata:
  name: security-headers
  namespace: production
spec:
  selector:
    matchLabels:
      app: frontend
  # Pin by digest. A tag is mutable: re-pushing v1.0.0 would silently change
  # the code in every sidecar, and pods that pulled at different times could
  # run different versions.
  url: oci://ghcr.io/yourorg/header-filter:v1.0.0
  sha256: <digest-from-the-push-step-without-the-sha256:-prefix>
  # Explicit failure policy. The default (FAIL_CLOSE) turns a fetch failure or
  # a panic into 5xx for every request to frontend.
  failStrategy: FAIL_OPEN
```

Some notes on the choices:

- **Digest pinning.** With `sha256` set (or an `@sha256:` digest in the `url`), Istio verifies the module it pulled, and `imagePullPolicy` no longer matters. Without it, the default `IfNotPresent` (or `Always` for `:latest`) means different pods can end up with different builds.
- **`failStrategy`.** This filter only adds hardening headers, so we judge a brief period without them to be less harmful than an outage, and choose `FAIL_OPEN`. Make the opposite choice (`FAIL_CLOSE`) for anything that enforces authentication or authorization. `FAIL_RELOAD` (recreate the VM after a runtime error) is a middle ground. See the [WasmPlugin reference](https://istio.io/latest/docs/reference/config/proxy_extensions/wasm-plugin/).
- **No `phase`.** The filter doesn't depend on other filters, so we leave `phase` unset (Istio places it just before the router). Istio's reference advises against setting a phase for independent plugins.
- **No `pluginConfig`.** This filter takes no configuration. If yours does, pass it in `pluginConfig` and read it in `OnPluginStart` with `proxywasm.GetPluginConfiguration()`.
- **Ambient mode.** `selector` is ignored for waypoint proxies. Use `targetRefs` (for example, pointing at a `Service` or `Gateway`) instead.

```bash
kubectl apply -f wasmplugin.yaml

# `kubectl get` only shows that the API server accepted the object...
kubectl get wasmplugin -n production

# ...so verify the filter was actually delivered to the proxy (via ECDS)
istioctl proxy-config ecds deploy/frontend -n production
istioctl proxy-status          # ECDS column should be SYNCED

# Check for fetch or load errors from istio-agent / Envoy
kubectl logs deploy/frontend -n production -c istio-proxy | grep -i wasm

# Optional: turn up Wasm logging while debugging
istioctl proxy-config log deploy/frontend -n production --level wasm:debug
```

## Performance Considerations

WASM filters have overhead vs. native C++ filters. For a small header filter, the overhead is in **microseconds**, not milliseconds. In our [native vs WASM benchmark](/blog/native-vs-wasm-filter-benchmark/) (a Rust filter, single Envoy, 10K RPS), the WASM filter added about 19µs at p50 and about 74µs at p99 compared with the same filter built natively. Those numbers come with caveats that are spelled out in that post, and they need re-running.

| Aspect | Native C++ | WASM |
|--------|-----------|------|
| Latency overhead | Lowest | Microseconds per request for a small header filter. Scales with the number of host calls and with body access (body bytes are copied into the sandbox) |
| Memory | No extra runtime | One VM per worker thread plus one on the main thread. Measure sidecar RSS at your real `concurrency` (the benchmark saw about +14.5 MB RSS at 2 workers) |
| Compile time | Slow (rebuild Envoy) | Fast (only the filter is compiled) |
| Deploy without restart | No | Yes |

For latency-sensitive paths, keep WASM filters lightweight and minimize host calls. Complex business logic is better off in an external `ext_authz` or `ext_proc` service.

## Common Pitfalls

1. **Blocking calls are not allowed** — WASM runs in Envoy's event loop. Never make synchronous HTTP calls. Use `DispatchHttpCall` for async external calls.
2. **Memory isn't capped by a config knob** — Envoy's `VmConfig` has no heap or memory-size field. A module's linear memory grows on demand up to the maximum the module itself declares, so memory-hungry filters (especially ones that buffer bodies) grow sidecar RSS. Keep allocations bounded and watch RSS.
3. **No filesystem access** — WASM is sandboxed. Read config from plugin config JSON, not files.
4. **Filter state is per-worker** — Envoy runs multiple workers, each with its own VM. Use the shared KV store API (process-wide, keyed by `vm_id`) for cross-worker state.
5. **A panic means 503s by default** — see `failStrategy` above.

## Conclusion

WASM filters hit a sweet spot between flexibility and performance. For teams using Istio, the `WasmPlugin` CRD makes deployment straightforward. Start with the `proxy-wasm` org Go SDK on upstream Go, write unit tests with the emulator, pin modules by digest, pick a failure strategy on purpose, and profile before deploying to latency-sensitive paths.

---

*Next: Using `ext_proc` for heavy-weight request processing that WASM can't handle.*
