---
title: "How WebAssembly Actually Works Inside Envoy Proxy"
date: 2026-03-15
draft: false
tags: ["envoy", "wasm", "proxy-wasm", "istio", "architecture"]
categories: ["operations"]
author: "Service Mesh Blog"
description: "A deep dive into how WASM is integrated into Envoy — the proxy-wasm ABI, the sandbox model, runtimes, memory isolation, failure policies, and the real limitations you'll hit in production."
ShowToc: true
TocOpen: false
---

## The Problem WASM Solves in Envoy

Envoy is written in C++. Historically, if you wanted to add custom logic — a custom auth check, a header transformation, a proprietary rate limiter — you had two options:

1. **Write a native C++ filter** and build your own Envoy binary. You don't have to fork the repo (out-of-tree builds such as [envoy-filter-example](https://github.com/envoyproxy/envoy-filter-example) link your filter against upstream Envoy), but you still own a custom Bazel build and must rebuild and redistribute it on every Envoy release.
2. **Use Lua filters** — Envoy's embedded Lua scripting. Each worker thread runs its own Lua state, so it isn't a cross-thread bottleneck, but the API surface is limited, there's no type safety, and debugging is poor.

Today there are more options than those two:

- **External processing**: `ext_authz` and `ext_proc` call out to a separate gRPC/HTTP service, at the cost of a network hop.
- **The Envoy Go filter** (`envoy.filters.http.golang`): native Go code loaded as a shared library.
- **[Dynamic modules](https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/advanced/dynamic_modules)**: native shared libraries (with official C++, Go and Rust SDKs) loaded at runtime through a C ABI that Envoy commits not to break. They run at native speed but are **not sandboxed**. Envoy treats them as fully trusted code in its own address space.

WASM's niche among these is the combination of **no custom Envoy build**, **in-process execution** and **a sandbox**.

WebAssembly provides this by providing a sandboxed, portable execution environment that runs inside Envoy's process. You write your filter in Rust, Go, C++, or AssemblyScript, compile it to a `.wasm` binary, and Envoy loads it at runtime.

But how does this actually work under the hood?

---

## Architecture: Where WASM Sits Inside Envoy

When Envoy processes a request, it passes through a **filter chain** — an ordered list of filters that each get a chance to inspect, modify, or reject the request and response.

```mermaid
graph LR
    Client["Client Request"] --> F1

    subgraph Envoy["Envoy Proxy"]
        F1["Native Filter 1\n(Router)"] --> WF
        subgraph Sandbox["WASM Sandbox"]
            WF["WASM Filter"]
            VM["WASM VM\n(V8 in stock Envoy)"]
            MOD[".wasm module"]
            WF --- VM --- MOD
        end
        WF --> F2["Native Filter 2\n(RBAC)"]
    end

    F2 --> Upstream["Upstream\nService"]

    style Sandbox fill:#e8eaf6,stroke:#3949ab,stroke-width:2px
    style Envoy fill:#f5f5f5,stroke:#616161,stroke-width:2px
    style WF fill:#5c6bc0,color:#fff,stroke:#283593
    style VM fill:#7986cb,color:#fff,stroke:#3949ab
    style MOD fill:#9fa8da,color:#1a237e,stroke:#3949ab
    style F1 fill:#fff,stroke:#616161
    style F2 fill:#fff,stroke:#616161
```

A WASM filter sits in the same filter chain as native C++ filters. From Envoy's perspective, it's just another filter. The difference is that the WASM filter's logic runs inside a **virtual machine** (V8 in official Envoy and Istio builds) that enforces strict memory isolation.

Key architectural properties:

- The WASM module runs **in-process** with Envoy — no IPC, no network hops
- Each worker thread gets its **own WASM VM instance** — no cross-thread contention
- The WASM module has **zero direct access** to Envoy's memory, file system, or network. It does, however, see every header and body it's attached to, and it can make outbound calls through the host (see [What the Sandbox Does NOT Prevent](#what-the-sandbox-does-not-prevent))
- All interaction between the WASM module and Envoy happens through a strictly defined ABI

---

## The proxy-wasm ABI: The Contract Between WASM and Envoy

The most important concept to understand is the **proxy-wasm ABI** (Application Binary Interface). This is the formal contract that defines how a WASM module communicates with the host proxy (Envoy).

### Who Controls the ABI?

The proxy-wasm ABI is defined in the [proxy-wasm/spec](https://github.com/proxy-wasm/spec) repository. It is a **community-driven specification** originally initiated by Google and now maintained by the proxy-wasm community. The spec is **not owned by Envoy or Istio** — it's designed to be proxy-agnostic. In theory, any proxy that implements the host side of the ABI can run proxy-wasm modules (MOSN and OpenResty also have implementations).

The spec defines two sides of the interface:

### Host Functions (Proxy → WASM)

These are functions that **Envoy exposes** to the WASM module. The WASM module calls these to interact with the outside world:

```mermaid
graph LR
    subgraph Host["Host Functions — Envoy Provides to WASM"]
        direction TB
        H1["**Header Manipulation**\nproxy_get_header_map_value\nproxy_add_header_map_value\nproxy_replace_header_map_value\nproxy_remove_header_map_value\nproxy_get_header_map_pairs"]
        H2["**Body Access**\nproxy_get_buffer_bytes\nproxy_set_buffer_bytes"]
        H3["**HTTP Calls**\nproxy_dispatch_http_call\nproxy_dispatch_grpc_call"]
        H4["**Shared State**\nproxy_get_shared_data\nproxy_set_shared_data"]
        H5["**Metrics**\nproxy_define_metric\nproxy_increment_metric\nproxy_record_metric\nproxy_get_metric"]
        H6["**Logging & Misc**\nproxy_log\nproxy_set_tick_period\nproxy_get_current_time_nanoseconds\nproxy_get_property"]
    end

    style Host fill:#e8f5e9,stroke:#2e7d32,stroke-width:2px
    style H1 fill:#fff,stroke:#43a047,text-align:left
    style H2 fill:#fff,stroke:#43a047
    style H3 fill:#fff,stroke:#43a047
    style H4 fill:#fff,stroke:#43a047
    style H5 fill:#fff,stroke:#43a047
    style H6 fill:#fff,stroke:#43a047
```

When your WASM filter wants to read a request header, it doesn't access Envoy's memory directly. Instead, it calls `proxy_get_header_map_value`, and Envoy copies the header value into the WASM module's linear memory.

### Callbacks (WASM → Proxy)

These are functions that the **WASM module exports** for Envoy to call at specific lifecycle points:

```mermaid
graph LR
    subgraph Callbacks["Callbacks — WASM Module Exports to Envoy"]
        direction TB
        C1["**VM Lifecycle**\nproxy_on_vm_start\nproxy_on_configure"]
        C2["**HTTP Lifecycle**\nproxy_on_request_headers\nproxy_on_request_body\nproxy_on_request_trailers\nproxy_on_response_headers\nproxy_on_response_body\nproxy_on_response_trailers"]
        C3["**Stream Lifecycle**\nproxy_on_new_connection\nproxy_on_downstream_data\nproxy_on_upstream_data"]
        C4["**Async Callbacks**\nproxy_on_http_call_response\nproxy_on_grpc_receive\nproxy_on_tick\nproxy_on_queue_ready"]
        C5["**Cleanup**\nproxy_on_log\nproxy_on_done\nproxy_on_delete"]
    end

    style Callbacks fill:#fff3e0,stroke:#e65100,stroke-width:2px
    style C1 fill:#fff,stroke:#fb8c00
    style C2 fill:#fff,stroke:#fb8c00
    style C3 fill:#fff,stroke:#fb8c00
    style C4 fill:#fff,stroke:#fb8c00
    style C5 fill:#fff,stroke:#fb8c00
```

When a request arrives, Envoy calls `proxy_on_request_headers` on your WASM module. Your filter processes the headers and returns an action (`Continue`, `Pause`, or `StopIteration`) to tell Envoy what to do next.

### How a Request Flows Through a WASM Filter

Here's the actual sequence of calls for a single HTTP request:

```mermaid
sequenceDiagram
    participant E as Envoy
    participant W as WASM Module

    E->>W: proxy_on_request_headers()
    W->>E: proxy_get_header_map_value("x-request-id")
    E-->>W: copies value to WASM linear memory
    W->>E: proxy_add_header_map_value("x-custom", "value")
    W-->>E: return Continue

    E->>W: proxy_on_request_body()
    W-->>E: return Continue

    Note over E: Request forwarded upstream

    E->>W: proxy_on_response_headers()
    W-->>E: return Continue

    E->>W: proxy_on_log()
    E->>W: proxy_on_done()
```

Every data exchange goes through copy operations. The WASM module never directly reads Envoy's internal data structures.

---

## The Sandbox: How WASM Isolation Works

WASM in Envoy provides a true *memory* sandbox. This isn't just "we made it hard to escape" — the isolation is enforced by the WASM specification itself at the instruction level. Keep in mind that memory isolation isn't data isolation: the sandbox stops a filter from corrupting Envoy, not from reading or forwarding the traffic you hand it.

### Linear Memory Model

Each WASM module gets a **linear memory** — a contiguous byte array that starts at 0 and grows upward. This is the only memory the WASM module can access.

```mermaid
graph LR
    subgraph Process["Envoy Process Memory"]
        direction LR
        subgraph Core["🔒 Envoy Core Memory"]
            A1["Config"]
            A2["Clusters"]
            A3["Listeners"]
        end
        subgraph VM["WASM VM Instance"]
            subgraph Linear["✅ Linear Memory (WASM accessible)"]
                B1["0x0000 Stack"] --> B2["Heap"] --> B3["Data"] --> B4["0xFFFF End"]
            end
        end
    end

    Core -.-x|"WASM cannot access"| VM

    style Process fill:#f5f5f5,stroke:#616161,stroke-width:2px
    style Core fill:#ffcdd2,stroke:#c62828,stroke-width:2px
    style VM fill:#e8eaf6,stroke:#3949ab,stroke-width:2px
    style Linear fill:#c8e6c9,stroke:#2e7d32,stroke-width:2px
    style A1 fill:#ffcdd2,stroke:#c62828
    style A2 fill:#ffcdd2,stroke:#c62828
    style A3 fill:#ffcdd2,stroke:#c62828
    style B1 fill:#a5d6a7,stroke:#2e7d32
    style B2 fill:#a5d6a7,stroke:#2e7d32
    style B3 fill:#a5d6a7,stroke:#2e7d32
    style B4 fill:#a5d6a7,stroke:#2e7d32
```

The WASM instruction set enforces this boundary. Every memory access in WASM is a relative offset within the linear memory. There is no instruction in WASM that lets you compute an arbitrary pointer to host memory. The runtime (V8 or Wasmtime) performs bounds checking on every memory access.

### What the Sandbox Prevents

| Threat | Prevention |
|--------|-----------|
| Buffer overflow into host | Linear memory bounds checking — every access is validated |
| Arbitrary syscalls | WASM has no syscall instructions — only host-imported functions |
| File system access | No filesystem ABI exposed by proxy-wasm |
| Network access | Only via `proxy_dispatch_http_call` — Envoy controls the connection |
| Reading other WASM modules' memory | Each VM instance has its own isolated linear memory |
| Stack overflow | WASM has a fixed, bounded call stack enforced by the runtime. Overflow traps (and the VM is then marked failed, see below) |

### What the Sandbox Does NOT Prevent

- **Infinite loops and CPU exhaustion** — Envoy has no execution timeout or watchdog for Wasm code, and no per-module CPU quota. A tick timer (`proxy_set_tick_period`) is a callback the module asks for. It can't interrupt a module that's already running. A stuck loop pins that worker's event loop and stalls **every connection on that worker**. Keep loops bounded, review for them, and load-test.
- **Memory growth** — The WASM module can grow its linear memory up to the module's declared maximum, which pressures the host process.
- **Slow responses** — A filter that calls `proxy_dispatch_http_call` and doesn't handle timeouts can stall the request.
- **Data exfiltration** — A filter sees every header and body it's attached to: bearer tokens, cookies, PII. `proxy_dispatch_http_call` can reach any cluster the proxy knows about, which in an Istio sidecar means every outbound service and sometimes external hosts. The real security boundary is **trust in the module's supply chain**. Pin modules by digest (`sha256` on the `WasmPlugin`, or `@sha256:` in the `url`), sign the artifacts, and control who can push to the registry.
- **Host-side bugs** — The sandbox protects Envoy from the guest, not from bugs in the host side (V8, proxy-wasm-cpp-host). Those can still crash the process.

---

## WASM Runtimes: V8 vs Wasmtime vs wamr

Envoy's code base supports multiple WASM runtimes. The runtime is the engine that actually compiles and executes the `.wasm` binary.

> **What you actually get:** according to Envoy's [Wasm API reference](https://www.envoyproxy.io/docs/envoy/latest/api-v3/extensions/wasm/v3/wasm.proto), Wasmtime and WAMR are **not enabled in the official Envoy build**, and Istio's proxy doesn't ship them either. In stock Envoy and Istio, **V8 is the only sandboxed runtime available**. Using Wasmtime or WAMR means building a custom Envoy, which undercuts the "no custom build" argument for choosing WASM in the first place.

### V8 (Default)

V8 is Google's JavaScript and WebAssembly engine — the same engine that powers Chrome and Node.js. It's the **default runtime in Envoy** and in Istio's sidecar proxy.

```
envoy.wasm.runtime.v8
```

- **Compilation strategy**: JIT (Just-In-Time) by default, can also AOT compile
- **Maturity**: Extremely battle-tested — runs billions of WASM modules in Chrome
- **Performance**: Excellent — V8's optimizing compiler (TurboFan) produces highly optimized native code
- **Binary size impact**: V8 adds ~20MB to the Envoy binary
- **Limitations**: Higher startup time due to JIT compilation of the WASM module

### Wasmtime

Wasmtime is the [Bytecode Alliance](https://bytecodealliance.org/)'s standalone WASM runtime, built on the Cranelift compiler backend. Requires a custom Envoy build (see above).

```
envoy.wasm.runtime.wasmtime
```

- **Compilation strategy**: AOT-focused, with strong Cranelift codegen
- **Maturity**: Production-ready, used by Fastly and others
- **Performance**: Comparable to V8 for most workloads
- **Binary size impact**: Smaller than V8
- **Advantage**: Better suited for AOT compilation workflows

### wamr (WebAssembly Micro Runtime)

```
envoy.wasm.runtime.wamr
```

- **Availability**: Requires a custom Envoy build (see above)
- **Target**: Resource-constrained environments
- **Compilation strategy**: Interpreter mode or AOT
- **Performance**: Slower than V8/Wasmtime in JIT mode but very lightweight
- **Use case**: Edge/IoT deployments where memory is tight

### Null Runtime (for testing)

```
envoy.wasm.runtime.null
```

This compiles your WASM filter as native C++ code linked directly into Envoy. It's used for **development and testing only** — it gives you native performance with the proxy-wasm programming model, but without any sandboxing.

---

## The Context Hierarchy: VM, Plugin, and Stream

WASM in Envoy uses a three-level context hierarchy that controls how state is shared and isolated:

```mermaid
graph TD
    VM["VM Context\n(One per WASM module)\nGlobal config · Module-level state"]

    VM --> PC1["Plugin Context 1\n(Config instance A)"]
    VM --> PC2["Plugin Context 2\n(Config instance B)"]

    PC1 --> S1["Stream Ctx 1\n(per request)"]
    PC1 --> S2["Stream Ctx 2\n(per request)"]
    PC2 --> S3["Stream Ctx 3\n(per request)"]
    PC2 --> S4["Stream Ctx 4\n(per request)"]

    style VM fill:#4527a0,color:#fff,stroke:#311b92,stroke-width:2px
    style PC1 fill:#5c6bc0,color:#fff,stroke:#3949ab
    style PC2 fill:#5c6bc0,color:#fff,stroke:#3949ab
    style S1 fill:#9fa8da,color:#1a237e,stroke:#5c6bc0
    style S2 fill:#9fa8da,color:#1a237e,stroke:#5c6bc0
    style S3 fill:#9fa8da,color:#1a237e,stroke:#5c6bc0
    style S4 fill:#9fa8da,color:#1a237e,stroke:#5c6bc0
```

- **VM Context**: Created once when the WASM module is loaded. Use it for one-time initialization.
- **Plugin Context**: Created for each unique configuration instance. If you apply the same WASM module to multiple listeners with different configs, each gets its own Plugin Context.
- **Stream Context (HTTP or TCP)**: Created for **every request/connection**. This is where your per-request logic lives. It is destroyed when the request completes.

In your SDK code (Go example), these map to:

```go
type vmContext struct{}      // → VM Context: proxy_on_vm_start
type pluginContext struct{}  // → Plugin Context: proxy_on_configure
type httpContext struct{}    // → Stream Context: proxy_on_request_headers, etc.
```

Understanding this hierarchy matters because it controls memory lifetime and state sharing. A common mistake is storing per-request state in the Plugin Context, which persists across requests and leads to memory leaks or stale data.

---

## How Envoy Loads a WASM Module

When Envoy starts or when a new WASM configuration is pushed via xDS, it goes through this sequence:

```mermaid
flowchart TD
    A["1. Fetch .wasm binary\n(local file, HTTP URL, or OCI registry)"] --> B["2. Validate WASM binary\n✓ Valid bytecode\n✓ Required proxy-wasm exports"]
    B --> C["3. Create WASM VM\nInstantiate V8/Wasmtime\nImport host functions"]
    C --> D["4. proxy_on_vm_start\nPass VM-level configuration"]
    D --> E["5. proxy_on_configure\nPass plugin configuration JSON"]
    E --> F["6. Register in filter chain\nCreate Stream Context per request"]

    F -.->|"xDS config update"| G["7. Hot Reload"]
    G --> G1["Load new .wasm binary"]
    G1 --> G2["Create new VM alongside old"]
    G2 --> G3["Drain old VM\n(in-flight requests complete)"]
    G3 --> G4["Zero-downtime swap ✅"]

    style A fill:#e3f2fd,stroke:#1565c0
    style B fill:#e3f2fd,stroke:#1565c0
    style C fill:#e3f2fd,stroke:#1565c0
    style D fill:#e3f2fd,stroke:#1565c0
    style E fill:#e3f2fd,stroke:#1565c0
    style F fill:#c8e6c9,stroke:#2e7d32,stroke-width:2px
    style G fill:#fff3e0,stroke:#e65100,stroke-width:2px
    style G1 fill:#fff3e0,stroke:#e65100
    style G2 fill:#fff3e0,stroke:#e65100
    style G3 fill:#fff3e0,stroke:#e65100
    style G4 fill:#c8e6c9,stroke:#2e7d32
```

The last point is crucial — Envoy can **hot-reload** WASM modules without restarting. This is one of the primary advantages over native C++ filters.

---

## Shared Data and Cross-Filter Communication

WASM modules are isolated by default, but the proxy-wasm ABI provides controlled mechanisms for sharing state:

### Shared Key-Value Store

```go
// Writer filter
err := proxywasm.SetSharedData("rate_limit_count", []byte("42"), 0)

// Reader filter (can be a different WASM module)
value, cas, err := proxywasm.GetSharedData("rate_limit_count")
```

The shared KV store uses **compare-and-swap (CAS)** for thread safety. Each value has a CAS token — if the value was modified since you last read it, your write will fail, and you must retry.

**Scope**: The shared KV store is **process-local and keyed by `vm_id`**. Every worker thread and every plugin in the same Envoy process that uses the same `vm_id` sees the same data. That's why it works as a cross-worker mechanism. A *different* module can read it only if it's configured with the same `vm_id`. It is **not shared across Envoy instances**: with 10 Envoy pods, you have 10 independent stores and no built-in distributed state.

### Shared Queues

```go
// Register a queue
queueID, err := proxywasm.RegisterSharedQueue("my_queue")

// Enqueue data
err = proxywasm.EnqueueSharedQueue(queueID, []byte("message"))

// Dequeue (in proxy_on_queue_ready callback)
data, err := proxywasm.DequeueSharedQueue(queueID)
```

Shared queues enable producer-consumer patterns between filters within the same Envoy instance.

---

## Advantages of WASM Filters

### 1. No Envoy Fork Required

This is the headline advantage. Maintaining a custom Envoy build (whether a fork or an out-of-tree build) is operationally expensive. You track upstream releases, fix breakage in Envoy's internal C++ APIs, maintain CI/CD pipelines for the custom binary, and distribute it. WASM avoids all of this. (Dynamic modules also avoid the custom build, but without a sandbox.)

### 2. Language Flexibility

You're not limited to C++. The proxy-wasm ecosystem supports:

| Language | SDK | Maturity |
|----------|-----|----------|
| Rust | proxy-wasm-rust-sdk | Production-ready |
| Go | [proxy-wasm/proxy-wasm-go-sdk](https://github.com/proxy-wasm/proxy-wasm-go-sdk) (upstream Go 1.24+, `wasip1`) | Production use reported; requires Envoy ≥ 1.33 |
| C++ | proxy-wasm-cpp-sdk | Production-ready |
| AssemblyScript | proxy-wasm-assemblyscript-sdk | Experimental |

### 3. Hot-Reloadable

Push a new `.wasm` binary via xDS, and Envoy loads it without restart. In-flight requests drain on the old filter, new requests use the new filter. This enables canary deployments of filter logic.

### 4. Safety Through Isolation

A bug in a native C++ filter can segfault Envoy, crash the process, and take down every connection on that proxy. A memory-safety bug in a WASM filter is contained within the sandbox: Envoy itself keeps running.

**But "Envoy keeps running" doesn't mean "traffic keeps flowing."** When a module traps or panics, its VM is marked failed, and what happens next depends on the failure policy:

| Envoy `failure_policy` | Istio `WasmPlugin.failStrategy` | After a VM failure |
|---|---|---|
| `UNSPECIFIED` (default) = `FAIL_CLOSED` | `FAIL_CLOSE` | **Every subsequent request through that plugin gets a 503** until the VM is replaced |
| `FAIL_OPEN` | `FAIL_OPEN` | The plugin is bypassed and the filter chain continues |
| `FAIL_RELOAD` | `FAIL_RELOAD` | A new VM is created for the next request, with backoff (runtime errors only; other failures fall back to fail-closed) |

So with the defaults, a panicking filter turns into a 503 outage for that filter's traffic. Choose the policy deliberately. `FAIL_OPEN` is fine for an optional enrichment filter, but **never use it for authentication or authorization filters**: a crash would silently disable the check. (Sources: Envoy [`wasm.proto`](https://www.envoyproxy.io/docs/envoy/latest/api-v3/extensions/wasm/v3/wasm.proto), Istio [WasmPlugin reference](https://istio.io/latest/docs/reference/config/proxy_extensions/wasm-plugin/).) And as noted above, host-side bugs can still crash the process.

### 5. Portable Across Proxies

Because proxy-wasm is a specification (not an Envoy feature), your WASM module can theoretically run on any proxy that implements the spec. This includes Envoy, MOSN, and experimental implementations in other proxies.

### 6. Distribution via OCI Registries

WASM binaries can be stored in OCI-compatible registries (Docker Hub, GHCR, ECR). Istio's `WasmPlugin` CRD pulls from these registries, making WASM filters first-class artifacts in your container workflow.

---

## Disadvantages of WASM Filters

### 1. Performance Overhead

Every interaction between the WASM module and Envoy is a **host call** across the sandbox boundary, usually with **memory copies**. A host call is a function call through a runtime trampoline, not a kernel-level context switch, but it's still far more work than a pointer dereference. Reading a header requires:
1. WASM calls `proxy_get_header_map_value`
2. Envoy looks up the header value
3. Envoy copies the value into WASM linear memory
4. Control returns to WASM

For a native C++ filter, this is a direct pointer dereference. Each host call is cheap on its own, but the cost adds up in filters that make many ABI calls per request or touch bodies. Measure it for your filter rather than relying on a per-call rule of thumb. See our [benchmark post](/blog/native-vs-wasm-filter-benchmark/) for end-to-end numbers on a small header filter.

### 2. Limited API Surface

The proxy-wasm ABI exposes a subset of Envoy's capabilities. You **cannot**:
- Access the cluster manager directly
- Modify listener configurations
- Interact with Envoy's admin interface
- Use Envoy's built-in circuit breaker or outlier detection APIs
- Access connection-level TLS details beyond what `proxy_get_property` exposes

If you need capabilities outside the ABI, you're stuck.

### 3. Debugging is Painful

WASM debugging tools are immature compared to native C++ debugging:
- No `gdb` / `lldb` attach to WASM modules running inside Envoy
- Stack traces from WASM panics are often opaque (numeric function indices, not symbol names)
- Logging via `proxy_log` is your primary debugging tool

### 4. Go Toolchain Constraints (for Go SDK)

The original `tetratelabs/proxy-wasm-go-sdk` was **archived in April 2025**. Its successor, [`github.com/proxy-wasm/proxy-wasm-go-sdk`](https://github.com/proxy-wasm/proxy-wasm-go-sdk), targets the **upstream Go compiler (1.24+)** using Go's WASI reactor support, and it needs a host with matching support (Envoy ≥ 1.33):

```bash
GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o plugin.wasm .
```

Even with upstream Go, the sandbox still constrains you. There are no sockets, so `net/http` clients and database drivers don't work and outbound calls go through `proxywasm.DispatchHttpCall`. Each VM is single-threaded, so goroutines give you no parallelism (see [Thread Model Constraints](#6-thread-model-constraints)). Check the SDK's [OVERVIEW](https://github.com/proxy-wasm/proxy-wasm-go-sdk/blob/main/doc/OVERVIEW.md) for current caveats.

> **Legacy note for TinyGo users:** if you're still on the archived TinyGo-based SDK, you'll recognize its limits: an incomplete standard library (reflection-based `encoding/json`, `net/http` and `os` don't work as expected) and its own compiler quirks. That's a good reason to migrate.

### 5. Memory Overhead

Each WASM VM instance consumes memory for the runtime plus the module's linear memory. Envoy creates one VM per **distinct (`vm_id`, module code) pair**, not per filter: plugins that share a `vm_id` and the same code share a VM. That VM exists once on the main thread (where config is loaded) and is cloned once per worker thread:

```
Memory per sidecar ≈ Σ over distinct (vm_id, code) pairs:
                       (per-VM runtime overhead + linear memory) × (workers + 1)
```

The per-VM overhead depends on the runtime, the module and its heap usage, so measure it. Compare sidecar RSS with and without the plugin at your real `concurrency`. In a mesh with hundreds of sidecars, this adds up.

### 6. No Direct Network Access

WASM modules cannot open sockets. All external communication must go through:
- `proxy_dispatch_http_call` — async HTTP call managed by Envoy
- `proxy_dispatch_grpc_call` — async gRPC call managed by Envoy

This means you can't use your language's native HTTP client libraries, database drivers, or message queue clients.

---

## Limitations of the Current WASM Implementation

Beyond the architectural advantages and disadvantages, there are specific limitations in today's proxy-wasm and Envoy WASM implementation that you should be aware of:

### 1. ABI Versions

The proxy-wasm ABI has gone through multiple versions (0.1.0, 0.2.0, 0.2.1). Each module exports a `proxy_abi_version_X_Y_Z` marker, and Envoy (via proxy-wasm-cpp-host) supports 0.1.0, 0.2.0 and 0.2.1 side by side and has done so for many releases. A mismatch isn't a silent crash:

```
Module with an ABI version the host doesn't know  →  module fails to load,
the config is rejected (xDS NACK, or startup failure)  →  check the Envoy logs
```

The real gotchas are elsewhere: an SDK may need *newer host imports* than your Envoy has (the upstream-Go SDK needs Envoy ≥ 1.33, for example), and the Istio `WasmPlugin` CRD doesn't validate any of this at apply time. You find out when the proxy rejects the config, so watch the logs and `istioctl proxy-status` after rollout.

### 2. Body Processing: Streaming by Default, Buffering on Request

`proxy_on_request_body` and `proxy_on_response_body` are called **per chunk** as data arrives, with the chunk size and an `end_of_stream` flag. The SDKs don't buffer anything for you. Streaming is the default.

If you need the **whole body** (to parse JSON, say), return `Pause` (StopIteration) from the body callback until `end_of_stream` is true. Envoy then accumulates the chunks for you. That buffered case has two costs:

- **Buffer limits apply.** If the buffered body exceeds the connection's buffer limit, Envoy fails the request: 413 when buffering a request, 500 when buffering a response.
- **Memory.** Reading the full body copies it into WASM linear memory, on top of Envoy's own buffer. For large payloads (file uploads, video streams), that adds up quickly. Process them in streaming fashion or hand them to `ext_proc`.

### 3. Limited Observability of WASM Itself

Envoy exposes some WASM-related stats:
- `wasm.envoy.wasm.runtime.v8.created` / `wasm.envoy.wasm.runtime.v8.active`: VM lifecycle counters for the V8 runtime. Recent Envoy releases add more lifecycle stats (crash and memory-size counters) under the same prefix.
- Custom metrics your filter defines through `proxy_define_metric` are **not** under `wasm.*`. Envoy stores them under an internal `wasmcustom` namespace and strips that prefix from `/stats` output, so they appear under the name you gave them.

Check your Envoy version's `/stats` output for the exact set.

But there's no built-in profiling of WASM execution. You can't easily answer:
- How much CPU time did my WASM filter consume per request?
- What's the memory high-water mark of my module?
- Which host function calls are the bottleneck?

You end up building your own instrumentation using `proxy_get_current_time_nanoseconds` around critical sections.

### 4. No Cross-VM State

As mentioned earlier, the shared KV store is local to a single Envoy process. There is no proxy-wasm mechanism for sharing state across Envoy instances. If your filter needs distributed state, it must call an external service via `proxy_dispatch_http_call`. For global rate limiting specifically, don't build it in WASM at all: use Envoy's native `ratelimit` filter with a rate limit service.

### 5. Cold Start Latency

When a WASM module is loaded for the first time (or after a config update), the WASM runtime must:
1. Parse and validate the bytecode
2. Compile it to native code
3. Instantiate the module and call `proxy_on_vm_start` / `proxy_on_configure`

Requests aren't queued behind this. Envoy compiles and instantiates the module **before** it activates the new listener or filter (ECDS) config, so traffic keeps flowing through the old config until the new one is ready. If loading fails, the config is rejected. In Istio, the dominant cold-start cost is usually **fetching the module**: istio-agent pulls the OCI image or HTTP URL and caches it locally before handing Envoy a local file. So what you notice is a delay before the new filter takes effect, plus a burst of registry pulls when many pods roll at once. We haven't published a measurement of compile time for this post, so measure it for your module.

### 6. Thread Model Constraints

Envoy runs multiple worker threads. Each worker gets its own WASM VM instance (cloned from the one loaded on the main thread). This means:
- State in your filter is **per-worker** by default
- The shared KV store and shared queues (scoped by `vm_id`, process-wide) are the cross-worker communication mechanisms
- You cannot use language-level concurrency (Go goroutines, Rust async) — the WASM execution is single-threaded within each worker

### 7. WASI Support is Partial

WASI (WebAssembly System Interface) is the standard for WASM modules to interact with system resources. Envoy's WASM implementation only supports a **subset** of WASI:
- Basic clock functions (`clock_time_get`)
- Random number generation (`random_get`)
- Environment variables (limited)

File I/O, socket access, and process management WASI APIs are **not supported**. Don't expect your WASM module to read files or open connections through WASI.

### 8. Maximum Module Size

While not a hard spec limit, practical constraints exist. V8 has compile-time limits on module complexity and Envoy imposes configurable memory limits. Very large WASM binaries (>10MB) can hit compilation timeouts or OOM during instantiation. Keep your WASM modules focused and lean.

---

## When to Use WASM vs Alternatives

| Use Case | Best Approach |
|----------|--------------|
| Simple header manipulation | WASM filter (fast to build, sandboxed), or a built-in filter if one already does it |
| Custom auth with external callout | WASM or `ext_authz`: WASM if logic is simple, ext_authz for complex auth |
| Heavy payload transformation | `ext_proc`: avoids WASM memory and buffering limits |
| Global rate limiting | Envoy's native `ratelimit` filter with a rate limit service (RLS). WASM can't do distributed state |
| Latency-critical path, trusted code | Dynamic module (native speed, loaded at runtime, no custom Envoy build, **no sandbox**) or an in-tree / out-of-tree native C++ filter |
| Team doesn't know C++ | WASM (Rust or Go SDK), the Envoy Go filter, or a dynamic module in Go/Rust if you trust the code |
| Need to update filter logic frequently | WASM: hot-reload without proxy restart |
| Untrusted or third-party filter code | WASM: the only in-process option with a sandbox |
| Complex business logic with many dependencies | `ext_proc` or a separate service, so you avoid in-sandbox library limitations |

---

## Practical Example: Understanding the ABI in Action

To make the ABI concrete, here's what happens at the binary level when your Go WASM filter reads a header:

```go
// Your Go code
value, err := proxywasm.GetHttpRequestHeader("x-request-id")
```

This compiles to WASM bytecode that:

1. Writes the string `"x-request-id"` into linear memory at some offset (say, `0x1000`)
2. Calls the imported host function:
   ```wasm
   call $proxy_get_header_map_value
     (i32.const 0)           ;; header map type: request headers
     (i32.const 0x1000)      ;; pointer to key in linear memory
     (i32.const 12)          ;; key length ("x-request-id" = 12 chars)
     (i32.const 0x2000)      ;; pointer where Envoy should write the value pointer
     (i32.const 0x2004)      ;; pointer where Envoy should write the value length
   ```
3. Envoy's implementation:
   - Reads the key from WASM linear memory at offset `0x1000`, length 12
   - Looks up `"x-request-id"` in the request's header map
   - Allocates space in WASM linear memory for the value by calling the module's exported allocator (`proxy_on_memory_allocate`, or `malloc` if the module exports one; the SDK provides it)
   - Copies the header value into that allocated space
   - Writes the pointer and length to `0x2000` and `0x2004`
4. Control returns to WASM, which reads the value from the pointer stored at `0x2000`

This copy-based interaction is why WASM filters are slower than native filters for header-heavy operations — but it's also why they're safe.

---

## Conclusion

WASM in Envoy is not magic — it's a well-defined sandbox built on a strict ABI contract. The proxy-wasm specification provides the interface, V8 (in stock Envoy and Istio) provides the execution engine, and WASM's linear memory model provides the isolation.

For many teams extending Envoy in a service mesh, WASM is a good default: the performance overhead is real but usually small relative to millisecond budgets (see our [benchmark](/blog/native-vs-wasm-filter-benchmark/)), and you get no custom Envoy build, hot-reload, language choice, and memory safety. Just remember what the sandbox doesn't give you. A failed VM fails closed by default, an infinite loop stalls a worker, and the filter can read everything you route through it. And if you trust the code and need native speed, dynamic modules are now a credible alternative.

The key is understanding the limitations: the ABI boundary is both your safety net and your constraint. Design your filters to minimize host function calls, keep your module lean, and reach for `ext_proc` or external services when you need capabilities beyond what the sandbox provides.

---

*Related posts:*
- *[Native C++ vs WASM Filters: A Performance Benchmark](/blog/native-vs-wasm-filter-benchmark/)*
- *[Building Envoy WASM Filters: From Hello World to Production](/blog/envoy-wasm-extensions/)*
