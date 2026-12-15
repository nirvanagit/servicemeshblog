---
title: "Native C++ vs WASM Filters in Envoy: A Performance Benchmark"
date: 2026-03-13
draft: false
tags: ["envoy", "wasm", "performance", "c++", "benchmarking"]
categories: ["operations"]
author: "Service Mesh Blog"
description: "We build the same small filter natively into Envoy and as a WASM module and compare latency, memory, and CPU, with the methodology, its known flaws, and what still needs re-running."
ShowToc: true
TocOpen: false
---

> **Status (updated December 2026): read the results as provisional.** A review of this post found methodology problems that affect the numbers. The most important: the WASM filter we measured rebuilt its 100-entry lookup table on **every request**, the native filter did a pointless buffer operation, and the profiles don't match the test setup. We've fixed the published code and corrected the analysis. The tables below are still the **original measurements, taken with the old code**, and they need re-running. See [Methodology Notes and Known Limitations](#methodology-notes-and-known-limitations) for the full list.

## The Question

When you need custom request processing in Envoy — header manipulation, auth checks, rate limiting, payload transformation — the main in-process options are:

1. **Native C++ filter compiled into Envoy**: in-tree (a fork) or out-of-tree (for example via [envoy-filter-example](https://github.com/envoyproxy/envoy-filter-example)). Either way you own a custom Envoy build.
2. **WASM filter**: Write the filter in Rust/Go/C++, compile to WebAssembly, load it at runtime in a sandbox.
3. **[Dynamic modules](https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/advanced/dynamic_modules)**: native shared libraries (C++, Go or Rust SDKs) that stock Envoy loads at runtime. They run at native speed with no custom build, but **without a sandbox**. The Envoy Go filter is a related option.

Out of process, `ext_authz` / `ext_proc` move the logic to a separate service at the cost of a network hop.

This post compares options 1 and 2, the native-build path and WASM. Dynamic modules (and `ext_proc`) are the obvious additional columns for the re-run. We haven't measured them, so we make no performance claims about them here.

---

## The Test Filter

To make this a fair comparison, we implement the **exact same logic** in both approaches. The filter does:

1. Read a request header `x-tenant-id`
2. Look up the tenant in a local map (simulating a lightweight auth/routing decision)
3. Add a response header `x-tenant-tier` with the result
4. If the tenant is unknown, return 403

> **Code vs. measurements:** the code below is the *corrected* version. Both implementations now add `x-tenant-tier` to the **response**, as the spec says, and the WASM filter builds its map once. The implementations we actually measured differed in three ways. Both added the header to the *request*. The native filter also called `addDecodedData` with an empty buffer, which did nothing useful but cost time. The WASM filter rebuilt its `HashMap` on every request. The first difference affects both sides equally. The second inflates the native numbers slightly. The third inflates the WASM numbers by an unknown amount.

This is representative of the kind of lightweight request processing that teams commonly build as custom filters.

---

## Approach 1: Native C++ Filter

### Setting Up the Envoy Fork

```bash
# Clone Envoy
git clone https://github.com/envoyproxy/envoy.git
cd envoy
git checkout v1.32.0  # the release we measured; use a current release for a re-run

# Create the filter directory
mkdir -p source/extensions/filters/http/tenant_check
```

### The Filter Code

**`source/extensions/filters/http/tenant_check/tenant_check.h`**

```cpp
#pragma once

#include "source/extensions/filters/http/common/pass_through_filter.h"
#include "envoy/server/filter_config.h"

namespace Envoy {
namespace Extensions {
namespace HttpFilters {
namespace TenantCheck {

// PassThroughFilter = decoder + encoder, so we can set a response header.
class TenantCheckFilter : public Http::PassThroughFilter {
public:
  TenantCheckFilter();
  Http::FilterHeadersStatus decodeHeaders(Http::RequestHeaderMap& headers,
                                          bool end_stream) override;
  Http::FilterHeadersStatus encodeHeaders(Http::ResponseHeaderMap& headers,
                                          bool end_stream) override;

private:
  static const absl::flat_hash_map<std::string, std::string>& tenantTiers();

  // Points into the static map, so it stays valid for the filter's lifetime.
  const std::string* tier_{nullptr};
};

} // namespace TenantCheck
} // namespace HttpFilters
} // namespace Extensions
} // namespace Envoy
```

**`source/extensions/filters/http/tenant_check/tenant_check.cc`**

```cpp
#include "source/extensions/filters/http/tenant_check/tenant_check.h"

namespace Envoy {
namespace Extensions {
namespace HttpFilters {
namespace TenantCheck {

TenantCheckFilter::TenantCheckFilter() = default;

const absl::flat_hash_map<std::string, std::string>&
TenantCheckFilter::tenantTiers() {
  // 100 tenants across 3 tiers
  static const auto* tiers = new absl::flat_hash_map<std::string, std::string>{
      {"tenant-001", "enterprise"}, {"tenant-002", "professional"},
      {"tenant-003", "starter"},    {"tenant-004", "enterprise"},
      {"tenant-005", "professional"},
      // ... 95 more entries
      {"tenant-100", "starter"},
  };
  return *tiers;
}

Http::FilterHeadersStatus
TenantCheckFilter::decodeHeaders(Http::RequestHeaderMap& headers,
                                  bool) {
  auto tenant_header = headers.get(Http::LowerCaseString("x-tenant-id"));

  if (tenant_header.empty()) {
    decoder_callbacks_->sendLocalReply(Http::Code::Forbidden,
                                       "missing tenant id",
                                       nullptr, absl::nullopt, "");
    return Http::FilterHeadersStatus::StopIteration;
  }

  std::string tenant_id(tenant_header[0]->value().getStringView());
  const auto& tiers = tenantTiers();
  auto it = tiers.find(tenant_id);

  if (it == tiers.end()) {
    decoder_callbacks_->sendLocalReply(Http::Code::Forbidden,
                                       "unknown tenant",
                                       nullptr, absl::nullopt, "");
    return Http::FilterHeadersStatus::StopIteration;
  }

  // Remember the tier; encodeHeaders adds it to the response.
  tier_ = &it->second;
  return Http::FilterHeadersStatus::Continue;
}

Http::FilterHeadersStatus
TenantCheckFilter::encodeHeaders(Http::ResponseHeaderMap& headers, bool) {
  if (tier_ != nullptr) {
    headers.addCopy(Http::LowerCaseString("x-tenant-tier"), *tier_);
  }
  return Http::FilterHeadersStatus::Continue;
}

} // namespace TenantCheck
} // namespace HttpFilters
} // namespace Extensions
} // namespace Envoy
```

### Building the Custom Envoy

The filter class alone isn't enough to build or configure it. You also need a config proto, a factory class that registers the filter under a name (so it can be referenced from `http_filters` in the Envoy config), and a Bazel `BUILD` file, plus an entry in `source/extensions/extensions_build_config.bzl`. We don't reproduce those here. Envoy's existing HTTP filters under `source/extensions/filters/http/` show the pattern. **This omission is one reason the native side of this benchmark can't be reproduced from the post alone** (see [Reproducing These Benchmarks](#reproducing-these-benchmarks)).

```bash
# Build (this takes 30-90 minutes on a modern machine)
bazel build -c opt //source/exe:envoy-static

# Verify the binary
./bazel-bin/source/exe/envoy-static --version
```

The native binary is a single static executable. The filter code is compiled directly into it with full compiler optimizations (`-c opt` enables `-O2`).

---

## Approach 2: WASM Filter (Rust)

We use Rust with the `proxy-wasm` SDK. The same logic, compiled to a `.wasm` module.

### Project Setup

```bash
cargo new --lib tenant-check-wasm
cd tenant-check-wasm
```

**`Cargo.toml`**

```toml
[package]
name = "tenant-check-wasm"
version = "0.1.0"
edition = "2021"

[lib]
crate-type = ["cdylib"]

[dependencies]
proxy-wasm = "0.2.2"

[profile.release]
opt-level = "s"        # optimize for size
lto = true             # link-time optimization
strip = "debuginfo"
```

**`src/lib.rs`**

```rust
use proxy_wasm::traits::*;
use proxy_wasm::types::*;
use std::collections::HashMap;
use std::sync::OnceLock;

proxy_wasm::main! {{
    // This closure runs for EVERY HTTP context, i.e. every request,
    // so it must stay cheap. It only allocates a small struct.
    proxy_wasm::set_http_context(|_, _| -> Box<dyn HttpContext> {
        Box::new(TenantCheckFilter { tier: None })
    });
}}

// Built once per VM (once per worker thread), like the native filter's
// function-local static. The measured version built this map inside the
// per-request closure above. That was 100 inserts on every request.
fn tenant_tiers() -> &'static HashMap<&'static str, &'static str> {
    static TIERS: OnceLock<HashMap<&'static str, &'static str>> = OnceLock::new();
    TIERS.get_or_init(|| {
        let mut tiers = HashMap::new();
        tiers.insert("tenant-001", "enterprise");
        tiers.insert("tenant-002", "professional");
        tiers.insert("tenant-003", "starter");
        tiers.insert("tenant-004", "enterprise");
        tiers.insert("tenant-005", "professional");
        // ... 95 more entries
        tiers.insert("tenant-100", "starter");
        tiers
    })
}

struct TenantCheckFilter {
    tier: Option<&'static str>,
}

impl Context for TenantCheckFilter {}

impl HttpContext for TenantCheckFilter {
    fn on_http_request_headers(&mut self, _num_headers: usize, _end_of_stream: bool) -> Action {
        let tenant_id = match self.get_http_request_header("x-tenant-id") {
            Some(id) => id,
            None => {
                self.send_http_response(403, vec![], Some(b"missing tenant id"));
                return Action::Pause;
            }
        };

        match tenant_tiers().get(tenant_id.as_str()) {
            Some(tier) => {
                // Remember the tier; it's added to the response below.
                self.tier = Some(*tier);
                Action::Continue
            }
            None => {
                self.send_http_response(403, vec![], Some(b"unknown tenant"));
                Action::Pause
            }
        }
    }

    fn on_http_response_headers(&mut self, _num_headers: usize, _end_of_stream: bool) -> Action {
        if let Some(tier) = self.tier {
            self.add_http_response_header("x-tenant-tier", tier);
        }
        Action::Continue
    }
}
```

### Building the WASM Module

```bash
# Add the WASM target
rustup target add wasm32-wasip1

# Build optimized
cargo build --target wasm32-wasip1 --release

# Check the output size
ls -lh target/wasm32-wasip1/release/tenant_check_wasm.wasm
# ~45 KB after optimization

# Optional: further optimize with wasm-opt
wasm-opt -O3 target/wasm32-wasip1/release/tenant_check_wasm.wasm \
  -o tenant_check_optimized.wasm
# ~38 KB
```

### Loading the WASM Filter

In Envoy's config (or via an Istio `EnvoyFilter`):

```yaml
http_filters:
- name: envoy.filters.http.wasm
  typed_config:
    "@type": type.googleapis.com/envoy.extensions.filters.http.wasm.v3.Wasm
    config:
      vm_config:
        runtime: envoy.wasm.runtime.v8
        code:
          local:
            filename: /etc/envoy/tenant_check_optimized.wasm
      configuration:
        "@type": type.googleapis.com/google.protobuf.StringValue
        value: ""
```

---

## Benchmark Methodology

### Environment

- **Machine**: AWS c6i.2xlarge (8 vCPUs, 16 GB RAM, Intel Ice Lake)
- **OS**: Ubuntu 22.04, kernel 6.5
- **Envoy**: v1.32.0 (dated by now; a re-run should use a current release)
- **proxy-wasm Rust SDK**: 0.2.2
- **Load generator**: `wrk2` (constant-rate, open-loop load generator that corrects for coordinated omission). Note that the wrk2 build produces a binary named `wrk`. The commands below call it `wrk2` for clarity, so alias it or adjust.
- **Upstream**: Simple Go HTTP server returning 200 with a 128-byte JSON body

### Topology

```
wrk2 → Envoy (with filter) → upstream Go server
```

All three processes ran on the same 8-vCPU machine to eliminate network variance. Envoy ran with 2 worker threads (`--concurrency 2`), and each configuration was a separate Envoy listening on its own port (10000-10002). **What we did not record:** whether the three Envoys ran at the same time or one at a time, and whether CPU pinning (`taskset`/cpusets) was applied. Because the load generator, Envoy and the upstream share one box, CPU contention between them can distort the results, especially at the higher rates.

### Test Configurations

We test three configurations:

1. **Baseline**: Envoy with no custom filter (just `envoy.filters.http.router`)
2. **Native**: Envoy with the compiled-in C++ tenant check filter
3. **WASM**: Stock Envoy with the WASM tenant check filter loaded

### Test Parameters

- **Warm-up**: 30 seconds at target rate
- **Test duration**: 120 seconds per run
- **Runs**: 5 runs per configuration. The tables report the **mean of the per-run percentile values**. That isn't statistically valid for percentiles (the HDR histograms should be merged, or the median and range reported), and we didn't record the run-to-run spread, so the tables have no error bars.
- **Request rates**: 1K, 5K, 10K, 20K, 50K RPS
- **Connections**: 64 persistent connections
- **Headers**: Each request includes `x-tenant-id: tenant-042`

### Running the Benchmarks

```bash
# Baseline
wrk2 -t4 -c64 -d120s -R10000 --latency \
  -H "x-tenant-id: tenant-042" \
  http://localhost:10000/api/data

# Native filter
wrk2 -t4 -c64 -d120s -R10000 --latency \
  -H "x-tenant-id: tenant-042" \
  http://localhost:10001/api/data

# WASM filter
wrk2 -t4 -c64 -d120s -R10000 --latency \
  -H "x-tenant-id: tenant-042" \
  http://localhost:10002/api/data
```

---

## Results

> **These are the original measurements, taken with the earlier code** (per-request `HashMap` rebuild in WASM, empty-buffer call in native, request-header variant on both sides). Treat them as provisional until they're re-run with the corrected code and the methodology fixes listed [below](#methodology-notes-and-known-limitations).

### Latency (microseconds) at 10K RPS

| Percentile | Baseline | Native Filter | WASM Filter | WASM Overhead vs Native |
|-----------|----------|--------------|-------------|------------------------|
| p50       | 142      | 148          | 167         | +12.8%                 |
| p90       | 189      | 198          | 234         | +18.2%                 |
| p99       | 312      | 328          | 402         | +22.6%                 |
| p99.9     | 587      | 612          | 798         | +30.4%                 |

The percentage column compares **total proxy latency** (WASM vs native), not the cost of the filter itself. It's more useful to subtract the baseline and look at what each filter **adds**:

| Percentile | Native filter adds | WASM filter adds | WASM − Native |
|-----------|-------------------|------------------|---------------|
| p50       | 6 µs              | 25 µs            | 19 µs         |
| p90       | 9 µs              | 45 µs            | 36 µs         |
| p99       | 16 µs             | 90 µs            | 74 µs         |
| p99.9     | 25 µs             | 211 µs           | 186 µs        |

Measured this way, the WASM filter cost roughly **4x the native filter at p50 and more in the tail**. Some unknown part of that gap is the per-request map rebuild, not the sandbox.

### Latency at Different Request Rates (p99, microseconds)

| Rate  | Baseline | Native | WASM  | WASM Overhead vs Native |
|-------|----------|--------|-------|------------------------|
| 1K    | 198      | 205    | 241   | +17.6%                 |
| 5K    | 245      | 258    | 312   | +20.9%                 |
| 10K   | 312      | 328    | 402   | +22.6%                 |
| 20K   | 478      | 501    | 634   | +26.5%                 |
| 50K   | 1,245    | 1,312  | 1,789 | +36.4%                 |

In absolute terms, the WASM − native gap at p99 grows from 36 µs at 1K RPS to 74 µs at 10K and 477 µs at 50K. At 50K RPS, all three configurations already exceed 1 ms p99, so the system is saturating (on a shared 8-vCPU box with 2 Envoy workers), and those numbers mostly measure queuing.

### Throughput (Maximum Sustained RPS Before Saturation)

**Withdrawn.** The original post had a table of "maximum RPS with p99 < 1 ms / < 5 ms" per configuration. Its baseline figure (52,400 RPS at p99 < 1 ms) contradicts the rate table above, where the baseline's p99 is already 1,245 µs at 50K RPS. Both can't be true, and we can't trace which runs the saturation figures came from. We've removed that table rather than leave inconsistent numbers up. A re-run should derive saturation points from a published latency-vs-rate curve.

### Memory Usage (RSS, steady state at 10K RPS)

| Configuration | RSS (MB) | Delta vs Baseline |
|--------------|----------|-------------------|
| Baseline     | 34.2     | —                 |
| Native       | 35.1     | +0.9 MB           |
| WASM         | 48.7     | +14.5 MB          |

The WASM configuration used ~14.5 MB more RSS than the baseline, at `--concurrency 2`. Don't read this as a fixed per-Envoy cost. Envoy loads one VM on the main thread and clones it into **each worker thread**, so the overhead multiplies with the worker count rather than being split across threads. We only measured at 2 workers, and we didn't record how RSS was sampled. A re-run should measure RSS at concurrency 1, 2 and 4 with a stated sampling method.

### CPU Usage (% of one core, at 10K RPS)

| Configuration | User CPU | System CPU | Total |
|--------------|----------|------------|-------|
| Baseline     | 18.3%    | 5.1%       | 23.4% |
| Native       | 19.8%    | 5.2%       | 25.0% |
| WASM         | 26.4%    | 5.8%       | 32.2% |

---

## Where Does the WASM Overhead Come From?

Part of the measured overhead **was** from our code: the WASM filter rebuilt a 100-entry `HashMap` (100 SipHash inserts plus allocations) on every request, while the native filter used a static map. We can't say how much of the gap that accounts for until we re-run. The remaining sources below are structural, and they're why we expect *some* gap to remain after the fix:

### 1. Host/Guest Boundary Crossings

Every time Envoy calls into WASM, it crosses from the host (C++) into the V8 sandbox, and every host call goes back out. These are function calls through runtime trampolines (not kernel context switches), but each one still has to marshal arguments and set up and tear down frames on both sides.

For our filter, the `on_http_request_headers` call crosses this boundary once, but internally it makes several host calls: `get_http_request_header`, `add_http_request_header`, etc. Each host call crosses the boundary again.

### 2. ABI Serialization

WASM can't directly read Envoy's C++ header map. When you call `get_http_request_header("x-tenant-id")`, the proxy-wasm ABI:
1. Copies the header name from WASM linear memory to the host
2. Looks up the header in Envoy's internal map
3. Copies the header value back into WASM linear memory
4. Returns a pointer and length to the WASM code

The native filter accesses the header map directly with zero copies.

### 3. Memory Isolation

WASM linear memory is bounds-checked on every access. The V8 runtime uses guard pages and trap-based bounds checking, which is fast but not free. The native filter accesses memory with no bounds checks beyond what the C++ code itself does.

### 4. Hash Map Implementation Differences

The original version of this section said WASM has "no SIMD". That's wrong. WebAssembly has had fixed-width 128-bit SIMD for years, and V8 supports it. The real differences are narrower:

- **Hash function.** Rust's default `HashMap` hasher is SipHash, which resists HashDoS attacks but is slower than the hash `absl::flat_hash_map` uses. For a fairer comparison, use a faster hasher on the Rust side (for example `ahash` or `FxHashMap`).
- **Group probing.** `absl::flat_hash_map` uses SSE2 for probing on x86. Rust's `HashMap` (hashbrown) has SSE2 and NEON backends, but no WASM SIMD backend, so on `wasm32` it uses its portable implementation. Building with `-C target-feature=+simd128` lets *your* code and LLVM's auto-vectorizer use WASM SIMD, but it doesn't switch hashbrown's probing over.

For a 100-entry map and one lookup per request, both effects are likely small compared with the per-request rebuild above. That's one more thing the re-run should confirm.

### What Doesn't Cause Overhead

- **JIT compilation**: V8 JIT-compiles WASM to native code at load time. Once warmed up, the filter code itself runs as native machine code. The overhead is from the ABI boundary, not interpretation.
- **WASM module size**: The 38 KB module loads in < 1ms. Module size doesn't affect per-request latency.

---

## Profiling: Where the Cycles Go

> **Do not rely on these profiles.** Both breakdowns below attribute 10-12% of CPU to TLS (BoringSSL), but the benchmark topology is plaintext HTTP on localhost with no TLS anywhere. They can't come from the setup described in this post, so we've withdrawn the conclusions drawn from them. Treat them as illustrative of the *kind* of breakdown to look for, nothing more. Re-profiling the actual setup is part of the re-run.

The original command was also wrong for this setup. With three Envoys running, `-p $(pgrep envoy)` passes several PIDs separated by newlines, while `perf` expects a comma-separated list, so it fails or attributes samples to the wrong process. Profile **one Envoy per run**, by PID, with a higher sampling frequency and DWARF call graphs so the V8 and Wasm frames unwind properly:

```bash
ENVOY_PID=<pid of the Envoy under test>
perf record -F 999 --call-graph dwarf -p "$ENVOY_PID" -- sleep 30
perf report
# Publish flame graphs (e.g. via Brendan Gregg's FlameGraph scripts) alongside the numbers.
```

### Native Filter Profile (top functions) (illustrative; see warning above)

```
28.3%  event loop (epoll_wait, connection handling)
18.1%  HTTP parsing (http-parser, header processing)
12.4%  TLS (BoringSSL encrypt/decrypt)
 8.2%  upstream connection management
 5.1%  tenant_check::decodeHeaders        ← our filter
 4.8%  router filter
 3.2%  access logging
19.9%  other (stats, memory allocation, etc.)
```

### WASM Filter Profile (top functions) (illustrative; see warning above)

```
24.2%  event loop (epoll_wait, connection handling)
15.4%  HTTP parsing
10.6%  TLS
 7.0%  upstream connection management
 4.1%  router filter
 2.7%  access logging
14.8%  v8::internal::* (V8 VM operations)   ← WASM overhead
 6.4%  wasm ABI host calls                  ← ABI crossing
 3.2%  wasm filter execution                ← actual filter logic
11.6%  other
```

We previously concluded from these profiles that the WASM overhead was "almost entirely" V8 management and ABI crossings. Given the inconsistency above, that conclusion isn't supported. It also ignored the per-request map rebuild, which would show up as filter execution and allocation. We'll revisit it after re-profiling.

---

## Build and Operational Comparison

Performance isn't everything. Here's the full picture:

| Factor | Native C++ | WASM (Rust) |
|--------|-----------|-------------|
| **Build time** | 30-90 min (full Envoy) | 5-15 sec (just the filter) |
| **Binary size** | ~150 MB (Envoy static) | ~38 KB (.wasm module) |
| **Deployment** | Replace entire Envoy binary, requires proxy restart | Load/reload at runtime, no restart needed |
| **Safety** | Full memory access, can crash Envoy | Sandboxed, can't corrupt host memory |
| **Debugging** | GDB, full symbol access | Limited, mostly `proxy_log` and `wasm-tools` |
| **Language** | C++ only | Rust, Go, C++, AssemblyScript |
| **Upgrade path** | Rebuild (and rebase, if forked) on every Envoy release; internal C++ APIs aren't stable | proxy-wasm ABI is stable, so the module normally keeps working, but V8, host-provided attributes and failure semantics change, so regression-test on upgrade |
| **CI/CD complexity** | High (Bazel, toolchain, ~30GB build cache) | Low (standard Rust/Go toolchain) |
| **Istio integration** | Custom Envoy image in sidecar | `WasmPlugin` or `EnvoyFilter` CRD, no image change |

### Total Development Time: Start to Running in Production

Here's a realistic timeline for each approach, assuming a developer who knows the relevant language but hasn't built an Envoy filter before:

**Native C++ Filter — Total: ~3-5 days**

| Phase | Time | Notes |
|-------|------|-------|
| Environment setup (Bazel, toolchain, clone Envoy) | 4-8 hours | Envoy's Bazel build requires specific toolchain versions. First-time setup is painful. The repo is ~2 GB. |
| First successful Envoy build | 2-4 hours | Full build takes 30-90 min. Expect 2-3 failed attempts due to missing deps or toolchain mismatches. |
| Learn Envoy's internal APIs | 4-8 hours | No public API docs for filter authoring. You read existing filter source code and the `StreamDecoderFilter` interface. |
| Write the filter code | 2-4 hours | The actual C++ code is straightforward once you understand the API. |
| Register filter in build system | 1-2 hours | Write BUILD file, add to `extensions_build_config.bzl`, add config proto. |
| Build and iterate | 2-4 hours | Each rebuild after code changes takes 2-5 min (incremental). Integration issues are common. |
| Write integration tests | 2-4 hours | Envoy uses its own integration test framework. Learning curve is steep. |
| Package as container image | 1-2 hours | Multi-stage Docker build, push to registry. |
| Deploy to cluster | 1-2 hours | Swap Envoy image in Istio sidecar injector, rolling restart. |
| **Total** | **~20-40 hours** | |

**WASM Filter (Rust) — Total: ~4-8 hours**

| Phase | Time | Notes |
|-------|------|-------|
| Environment setup (Rust, wasm target) | 15-30 min | `rustup target add wasm32-wasip1` — done. |
| Learn proxy-wasm SDK | 1-2 hours | SDK has good docs and examples. The API surface is small (~15 trait methods). |
| Write the filter code | 1-2 hours | Same logic, arguably simpler than C++ because the SDK handles lifecycle. |
| Build the WASM module | 1-2 min | `cargo build --target wasm32-wasip1 --release` |
| Test locally | 30-60 min | Run with `func-e` (standalone Envoy) or Docker compose. Fast iteration — rebuild is seconds. |
| Deploy to cluster | 15-30 min | Apply an `EnvoyFilter` or `WasmPlugin` CRD. No proxy restart needed. |
| **Total** | **~4-8 hours** | |

**Ongoing Maintenance Cost**

| Activity | Native C++ | WASM (Rust) |
|----------|-----------|-------------|
| Envoy version upgrade | 4-16 hours (rebase fork, fix API breakage, rebuild, test) | Regression-test the module against the new Envoy (ABI is stable, but runtime and host behavior can change) |
| Filter logic change | 30-60 min (rebuild, push image, rolling restart) | 5 min (rebuild .wasm, apply CRD, zero-downtime reload) |
| CI pipeline maintenance | Ongoing (Bazel cache, toolchain updates, ~30 GB cache) | Minimal (standard Cargo build, < 100 MB) |
| Per-quarter total | ~8-24 hours | ~1-2 hours |

These timelines are our estimates, not measurements, and your mileage will vary. The direction is clear, though: a custom native build costs substantially more ongoing engineering time than a WASM module. (Dynamic modules sit in between: no custom Envoy build, but the code runs unsandboxed in Envoy's process, so you own its safety.)

### The Fork Tax

Maintaining an Envoy fork is expensive. Every Envoy release requires:
1. Rebasing your filter code
2. Resolving API changes (Envoy's internal APIs are not stable)
3. Rebuilding and testing the full binary
4. Updating container images across your fleet

With WASM, you update Envoy independently of your filter. The proxy-wasm ABI is versioned and stable, but you should still regression-test the module on each Envoy upgrade.

---

## When to Use Each Approach

### Use WASM When

- **Your latency budget can absorb tens of microseconds per proxy hop at p50, and more in the tail.** In our (provisional) numbers, WASM added 19 µs at p50 and 74 µs at p99 over native at 10K RPS. In a mesh, that applies at **both** the client and server sidecar on every hop, so multiply by hops × 2. Against a millisecond-scale budget, that's usually small.
- **You want runtime deployability** — update filter logic without restarting proxies
- **Your team doesn't have C++ expertise**
- **You're running in Istio** — `WasmPlugin` CRD makes deployment trivial
- **You need memory-safety guarantees.** A WASM bug can't corrupt Envoy's memory (though by default a crashed VM fails closed with 503s, so pick a failure policy)
- **Multiple teams build filters** — WASM's sandbox prevents one team's bug from crashing another team's filter

### Use Native C++ When

- **Every microsecond of tail latency matters** at your request rates (the gap grew with load in our runs)
- **The filter does heavy computation** — parsing, compression, crypto beyond what Envoy provides
- **You need hardware intrinsics beyond WASM's 128-bit SIMD** (for example AVX2/AVX-512 or crypto instructions)
- **You're already maintaining an Envoy fork** for other reasons
- **Memory overhead matters.** The V8 overhead (about +14.5 MB RSS at 2 workers in our run, growing with worker count) is significant in your environment, for example with high pod density or memory-constrained nodes

If you want native speed without maintaining a custom build, and you trust the code, evaluate **dynamic modules** too.

### The Realistic Take

In our provisional numbers at 10K RPS, WASM added about **19 µs at p50, 74 µs at p99 and 186 µs at p99.9** per proxy compared with native, and the gap grew with load. In a mesh, count it at both sidecars on every hop. If your service latency budget is measured in milliseconds, which it usually is, that's typically small. For most teams the operational cost of maintaining a custom Envoy build outweighs the gain. But check the tail against your SLOs, and wait for the re-run (with the per-request map rebuild fixed) before treating these as final.

---

## Reproducing These Benchmarks

**The benchmark harness is not published.** We haven't released the configs, scripts or raw HDR histograms behind these numbers, so readers can't independently verify them, and the native filter code above is incomplete (no config proto, factory or BUILD file). Until the harness is published, treat the results as provisional. When we re-run, we'll publish the complete harness with this layout:

```bash
# Directory structure (planned, not yet published)
benchmark/
  native/
    tenant_check.h
    tenant_check.cc
    BUILD                    # Bazel build file
    envoy.yaml              # Envoy config with native filter
  wasm/
    Cargo.toml
    src/lib.rs
    envoy.yaml              # Envoy config with WASM filter
  baseline/
    envoy.yaml              # Envoy config without custom filter
  upstream/
    main.go                 # Simple upstream server
  run_benchmark.sh          # Orchestration script
  analyze.py                # Results analysis and plotting
  results/                  # Raw HDR histograms for every run
```

### Key wrk2 Flags

```bash
# The wrk2 build produces a binary named `wrk`; `wrk2` here is an alias.
# -R flag sets constant request rate (open-loop; corrects for coordinated omission)
# -t threads should match the cores you've reserved for the load generator
# --latency enables HDR histogram output
# -d duration should be at least 60s for stable results
wrk2 -t4 -c64 -d120s -R10000 --latency \
  -H "x-tenant-id: tenant-042" \
  http://localhost:10000/api/data
```

### Avoiding Common Benchmarking Mistakes

1. **Use `wrk2`, not `wrk`**. Plain `wrk` is closed-loop: each connection waits for a response before sending the next request, so it suffers from coordinated omission and underreports tail latency. `wrk2` issues requests on a fixed schedule and corrects for it.
2. **Pin CPU cores**. Use `taskset` or cpusets to give Envoy, wrk2 and the upstream disjoint cores, run one configuration at a time, and document the layout. (We didn't document this for the runs above; see below.)
3. **Warm up**. Run 30 seconds of traffic before measuring to let V8 JIT compile the WASM module and let Envoy's connection pools stabilize.
4. **Multiple runs**. A single run tells you nothing. Run at least 5 times, merge the HDR histograms (or report the median and range per percentile), and show error bars. Don't average percentiles.
5. **Make the implementations do the same work.** Keep per-request setup out of the WASM context factory, which runs on every request. Check that both sides do exactly what the spec says.
6. **Check for saturation**. If CPU is above 80%, you're measuring queuing delay, not filter overhead.

### Methodology Notes and Known Limitations

What this post's numbers do and don't support, in one place:

- **Predates the code fix.** All results were measured with the earlier code: a per-request `HashMap` rebuild in the WASM filter, an empty `addDecodedData` call in the native filter, and the tier header added to the request on both sides. The WASM overhead is therefore overstated by an unknown amount. **Everything needs re-running with the corrected code.**
- **Profiles are inconsistent with the setup** (they show TLS work in a plaintext test) and have been withdrawn as evidence.
- **The saturation/throughput table was internally inconsistent** and has been withdrawn.
- **Run statistics:** percentiles were averaged across 5 runs, and no spread was recorded.
- **Environment:** load generator, Envoy and upstream shared one 8-vCPU box. CPU pinning and whether configurations ran one at a time weren't documented.
- **Memory** was measured at one concurrency level (2), with an unrecorded sampling method.
- **Versions:** Envoy v1.32.0 and proxy-wasm Rust SDK 0.2.2, both dated now.
- **Not published:** harness, configs and raw histograms (see above).
- **Not compared:** dynamic modules, the Envoy Go filter and `ext_proc`.

---

## Conclusion

In these provisional measurements, the WASM version of a small header filter cost roughly **4x what the native version cost at p50** (25 µs vs 6 µs over baseline), and more in the tail. In absolute terms it added **19 µs at p50, 74 µs at p99 and 186 µs at p99.9** per proxy over native at 10K RPS, plus **~14.5 MB RSS at 2 workers**. These numbers overstate the sandbox's cost, because the WASM filter we measured rebuilt its lookup table on every request. They need re-running with the corrected code above.

Even so, zoom out. In a mesh you pay this at both sidecars on every hop, but against a typical 10 ms end-to-end request, a p50 cost of a few tens of microseconds per hop is well under 1% of the budget. The tail deserves a closer look against your SLOs.

For the vast majority of use cases, WASM's operational advantages — runtime deployability, safety, multi-language support, and freedom from maintaining an Envoy fork — far outweigh its performance cost.

Reach for a custom native build only when you have hard evidence that WASM's overhead is your bottleneck. Even then, evaluate dynamic modules before committing to maintaining your own Envoy build.
