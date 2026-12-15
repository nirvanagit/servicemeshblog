---
title: "Hacking on Istiod: A Step-by-Step Guide to Local Development and Testing"
date: 2026-03-15
draft: false
tags: ["istio", "istiod", "development", "kubernetes", "envoy", "xds"]
categories: ["operations"]
author: "Service Mesh Blog"
description: "A complete walkthrough for building, running, and debugging a modified Istiod locally — and watching your changes take effect on connected Envoy sidecar proxies in real time."
ShowToc: true
TocOpen: false
---

## Why Develop Istiod Locally?

Whether you're contributing upstream, building a custom control plane feature, or just trying to understand how Istio works under the hood, the ability to make a change to Istiod, rebuild it, deploy it to a local cluster, and see the effect on sidecar proxies is invaluable.

This guide walks you through the entire loop: **clone, change, build, deploy, observe**.

## Prerequisites

Install these before starting:

```bash
# Go: use the version declared in the go.mod of the branch you build.
# Istio tracks recent Go releases closely (master declares go 1.27.1 as of
# December 2026), so check after cloning:
#   grep '^go ' go.mod
# Alternatively, build inside Istio's build container (BUILD_WITH_CONTAINER=1),
# which ships the right toolchain.
go version

# Docker
docker version

# kind (Kubernetes in Docker)
kind version
# If not installed:
# brew install kind    (macOS)
# go install sigs.k8s.io/kind@latest

# kubectl
kubectl version --client

# istioctl (match the version you're building against)
# We'll build this from source too, but having a release version helps
curl -L https://istio.io/downloadIstio | sh -
```

## Step 1: Clone the Istio Repository

```bash
# Clone the main Istio repo
git clone https://github.com/istio/istio.git
cd istio

# Check out the branch you want to base your changes on.
# For the latest stable release line (1.32.x as of December 2026):
git checkout release-1.32
# Or stay on master for bleeding edge:
# git checkout master

# Confirm the Go version this branch needs
grep '^go ' go.mod
```

Upstream contributions go to `master`. Pick a `release-1.xx` branch only if you need to match a cluster running that release, and check the [supported releases](https://istio.io/latest/docs/releases/supported-releases/) page first: old branches fall out of support quickly.

## Step 2: Understand the Istiod Source Layout

Before making changes, orient yourself in the codebase:

```
istio/
├── pilot/
│   ├── cmd/
│   │   └── pilot-discovery/    # ← Istiod entrypoint (main.go)
│   └── pkg/
│       ├── bootstrap/          # ← Server startup, gRPC/HTTP listeners
│       ├── config/             # ← Config processing (VirtualService, etc.)
│       ├── features/           # ← Feature flags
│       ├── model/              # ← Internal data model (ServiceInstance, etc.)
│       ├── networking/
│       │   └── core/           # ← xDS generation (CDS, LDS, RDS, EDS)
│       ├── serviceregistry/    # ← K8s, MCP service discovery
│       ├── xds/                # ← xDS server implementation
│       │   ├── ads.go          # ← Aggregated Discovery Service
│       │   └── delta.go        # ← Delta xDS (incremental push)
│       └── security/           # ← Authn/authz policy translation, trust domains
├── pkg/
│   ├── config/                 # ← Config API types
│   ├── envoy/                  # ← Agent-side Envoy process management
│   └── kube/                   # ← Kubernetes client helpers
├── security/
│   └── pkg/                    # ← CA, CSR signing, cert utilities
├── manifests/                  # ← Helm charts & install templates
├── tools/                      # ← Build scripts
└── Makefile                    # ← Build targets
```

The key directories:
- **`pilot/pkg/xds/`** — where xDS responses are built and pushed to Envoy
- **`pilot/pkg/networking/core/`** — where Envoy listeners, routes, and clusters are generated
- **`pilot/pkg/model/`** — the internal model that bridges K8s resources to Envoy config

The istiod CA is wired up in `pilot/pkg/bootstrap/istio_ca.go`, with the signing logic under `security/pkg/`. The Envoy API Go types themselves come from the `github.com/envoyproxy/go-control-plane` module, not from this repo.

## Step 3: Create a Local Kubernetes Cluster

Use `kind` to create a cluster. No special port mappings are needed: when you want to reach istiod or a sidecar from your laptop, use `kubectl port-forward` (shown later). Avoid exposing istiod's plaintext xDS port (15010) on the host.

```bash
kind create cluster --name istio-dev

# Verify
kubectl cluster-info --context kind-istio-dev
```

## Step 4: Make Your Change

Here's a concrete example: we'll add a custom response header to the default outbound HTTP routes that Istiod pushes to every sidecar. This proves the full loop: you change Istiod, and every connected proxy picks it up.

It matters *which* function you change. The test app in Step 8 is httpbin **without** a VirtualService. For a service with no VirtualService, the sidecar's outbound route comes from `BuildDefaultHTTPOutboundRoute` in `pilot/pkg/networking/core/route/route.go`. Routes for services that *do* have a VirtualService are built by `TranslateRoute` in the same file instead, so a change there would not show up for plain httpbin.

Edit `BuildDefaultHTTPOutboundRoute` in `pilot/pkg/networking/core/route/route.go`. In that file, `route` is the imported go-control-plane package (`envoy/config/route/v3`) and `core` is `envoy/config/core/v3`, so the variable holding the route is `out`:

```diff
 func BuildDefaultHTTPOutboundRoute(clusterName string, operation string, mesh *meshconfig.MeshConfig) *route.Route {
 	out := buildDefaultHTTPRoute(clusterName, operation)
 	// Add a default retry policy for outbound routes.
 	out.GetRoute().RetryPolicy = retry.ConvertPolicy(mesh.GetDefaultHttpRetryPolicy(), false)
 	setTimeout(out.GetRoute(), nil, nil)
+	out.ResponseHeadersToAdd = append(out.ResponseHeadersToAdd, &core.HeaderValueOption{
+		Header: &core.HeaderValue{
+			Key:   "x-istiod-dev",
+			Value: "locally-modified",
+		},
+		AppendAction: core.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
+	})
 	return out
 }
```

(The function body above is from master as of December 2026; check it against your branch before applying.)

> **Tip**: For your first time, start with something easily observable — like adding a header, modifying a log line, or changing a default timeout. You can verify it worked by inspecting Envoy's config dump. If you would rather exercise the VirtualService path, patch `TranslateRoute` and apply a VirtualService for httpbin before testing.

## Step 5: Build Istiod

Istio uses `make` for builds. The `pilot-discovery` binary *is* Istiod:

```bash
# Build all Istio Go binaries (pilot-discovery, pilot-agent, istioctl, ...)
# into out/<os>_<arch>/
make build

# Or build only pilot-discovery, to a path of your choosing:
go build -o out/pilot-discovery ./pilot/cmd/pilot-discovery

# Verify the binary you built with go build
./out/pilot-discovery version
```

### Build the Docker Image

To deploy into kind, you need a container image. Set `HUB` and `TAG` once and pass them to every `make` call, so the image name matches what you load and deploy:

```bash
export HUB=localhost
export TAG=dev-$(date +%s)

# Build the istiod image: ${HUB}/pilot:${TAG}
make docker.pilot HUB=${HUB} TAG=${TAG}

# Verify the image was built
docker images | grep pilot
```

This guide only rebuilds istiod and keeps the released sidecar image (`proxyv2`). If you also change agent or injection-template code, build the proxy image too with `make docker.pilot docker.proxyv2 HUB=${HUB} TAG=${TAG}`, `kind load` both images in the next step, and point the sidecars at it as well (for example with `--set hub=${HUB} --set tag=${TAG}` in Step 7, which is only safe once *every* image it retargets has been built and loaded).

## Step 6: Load the Image into kind

kind uses its own container runtime, so you need to load images into it:

```bash
# Load your custom Istiod image into the kind cluster
kind load docker-image ${HUB}/pilot:${TAG} --name istio-dev

# Verify it's available inside the cluster
docker exec istio-dev-control-plane crictl images | grep pilot
```

## Step 7: Install Istio with Your Custom Istiod

Use `istioctl` to install Istio, overriding **only** the Istiod image with your local build. Do not set the global `hub`/`tag` here: that retargets every image, including the `proxyv2` image used by injected sidecars and the ingress gateway, to `${HUB}/proxyv2:${TAG}`, which you never built, and those pods would sit in `ImagePullBackOff`. The istiod chart uses `values.pilot.image` verbatim when it contains a `/`:

```bash
# Install with the released images, except istiod
istioctl install \
  --set profile=default \
  --set values.pilot.image=${HUB}/pilot:${TAG} \
  -y

# Verify Istiod is running with your image
kubectl get pods -n istio-system -o wide
kubectl describe pod -n istio-system -l app=istiod | grep Image:
# Should show: localhost/pilot:dev-xxxxx
```

If you already have Istio installed and want to swap just the Istiod image:

```bash
# Patch the existing deployment
kubectl set image deployment/istiod \
  -n istio-system \
  discovery=${HUB}/pilot:${TAG}

# Watch the rollout
kubectl rollout status deployment/istiod -n istio-system
```

## Step 8: Deploy a Test Application

Deploy a simple workload with sidecar injection to verify your changes:

```bash
# Enable sidecar injection on the default namespace
kubectl label namespace default istio-injection=enabled --overwrite

# Deploy httpbin (a useful test workload)
kubectl apply -f samples/httpbin/httpbin.yaml

# Deploy curl (a client pod for testing; this sample replaced the old "sleep" sample)
kubectl apply -f samples/curl/curl.yaml

# Wait for pods with sidecars
kubectl wait --for=condition=Ready pod -l app=httpbin --timeout=120s
kubectl wait --for=condition=Ready pod -l app=curl --timeout=120s

# Verify sidecar injection
istioctl x check-inject deploy/httpbin

# Or inspect the pod spec. On Kubernetes 1.33+ (current kind node images),
# istio-proxy is injected as a native sidecar: an init container with
# restartPolicy: Always. So check both lists:
kubectl get pods -l app=httpbin \
  -o jsonpath='init: {.items[0].spec.initContainers[*].name}{"\n"}main: {.items[0].spec.containers[*].name}{"\n"}'
# Native sidecar:  istio-proxy appears under "init" (next to istio-init, unless you use istio-cni)
# Classic sidecar: istio-proxy appears under "main" next to httpbin
```

## Step 9: Verify Your Changes

### Check the Envoy Config Dump

The most direct way to see if your Istiod changes took effect is to inspect the Envoy sidecar's configuration:

The header is added to the *outbound* route for httpbin, so look at the client (`curl`) sidecar. By default every sidecar gets outbound routes for every service, so httpbin's own sidecar will show it as well.

```bash
# Dump the full Envoy config from the curl sidecar
istioctl proxy-config all deploy/curl -o json > /tmp/envoy-config.json

# If you added a response header, search for it:
grep -r "x-istiod-dev" /tmp/envoy-config.json
# Should find your header in the route configs

# Or check specific config types:
# Routes:
istioctl proxy-config routes deploy/curl -o json | grep "x-istiod-dev"

# Listeners:
istioctl proxy-config listeners deploy/httpbin

# Clusters:
istioctl proxy-config clusters deploy/httpbin
```

### Test End-to-End

```bash
# Send a request from curl to httpbin and check response headers
kubectl exec deploy/curl -c curl -- \
  curl -s -D - http://httpbin.default:8000/get | head -20

# If you added the x-istiod-dev header, you should see:
# HTTP/1.1 200 OK
# x-istiod-dev: locally-modified
# ...
```

### Check Istiod Logs

```bash
# Stream Istiod logs to see xDS pushes
kubectl logs -n istio-system deploy/istiod -f | grep -E "(Push|push|xds|XDS)"

# You should see push events when config changes:
# "Full push triggered" or "Incremental push"
```

## Step 10: The Fast Iteration Loop

Once the initial setup is done, the iteration loop is:

```bash
# 1. Make your code change
vim pilot/pkg/networking/core/route/route.go

# 2. Rebuild the binary and image
make docker.pilot HUB=${HUB} TAG=${TAG}

# 3. Load into kind
kind load docker-image ${HUB}/pilot:${TAG} --name istio-dev

# 4. Restart Istiod to pick up the new image
kubectl rollout restart deployment/istiod -n istio-system

# 5. Wait for rollout
kubectl rollout status deployment/istiod -n istio-system

# 6. Verify
istioctl proxy-config routes deploy/curl -o json | grep "x-istiod-dev"
```

You can wrap this in a script:

```bash
#!/bin/bash
# dev-loop.sh — rebuild and redeploy Istiod
set -euo pipefail

export HUB=localhost
export TAG=dev-$(date +%s)

echo "==> Building pilot image (${HUB}/pilot:${TAG})"
make docker.pilot HUB=${HUB} TAG=${TAG}

echo "==> Loading image into kind"
kind load docker-image ${HUB}/pilot:${TAG} --name istio-dev

echo "==> Updating Istiod deployment"
kubectl set image deployment/istiod \
  -n istio-system \
  discovery=${HUB}/pilot:${TAG}

echo "==> Waiting for rollout"
kubectl rollout status deployment/istiod -n istio-system --timeout=120s

echo "==> Istiod restarted. Checking proxy config in 5s..."
sleep 5
istioctl proxy-config routes deploy/curl -o json | grep "x-istiod-dev" || echo "header not found yet"

echo "==> Done"
```

```bash
chmod +x dev-loop.sh
./dev-loop.sh
```

## Debugging Tips

### Attach a Debugger to Istiod

For stepping through translation logic, the simplest setup is to run istiod **outside** the cluster under [Delve](https://github.com/go-delve/delve), pointed at your kind cluster:

```bash
# Build with debug symbols (disable optimizations)
go build -gcflags="all=-N -l" -o out/pilot-discovery ./pilot/cmd/pilot-discovery

# Reuse the mesh config of the in-cluster install
kubectl get configmap istio -n istio-system -o jsonpath='{.data.mesh}' > /tmp/mesh.yaml

# Run istiod under Delve (install dlv with: go install github.com/go-delve/delve/cmd/dlv@latest)
dlv exec ./out/pilot-discovery -- discovery \
  --kubeconfig=$HOME/.kube/config \
  --meshConfig=/tmp/mesh.yaml
```

In Delve, set a breakpoint (for example `break istio.io/istio/pilot/pkg/networking/core/route.BuildDefaultHTTPOutboundRoute`) and `continue`. Your IDE's Go debugger can launch the same command.

Be clear about what this mode gives you. The local istiod watches the cluster and builds config, but the in-cluster sidecars stay connected to the in-cluster istiod: they cannot reach a process on your laptop, and they would not trust its certificates. This mode is for stepping through translation logic (for example, by hitting the local process's debug endpoints on port 15014, such as `/debug/syncz`). Making real proxies connect to a local istiod needs extra wiring (a reachable discovery address and matching certificates) and is beyond this guide; to see the effect on real proxies, deploy your image into the cluster as in Steps 5–7.

### Watch xDS Pushes in Real Time

```bash
# Use istioctl to watch xDS sync status
istioctl proxy-status

# Example output:
# NAME              CLUSTER   CDS   LDS   EDS   RDS   ECDS  ISTIOD
# httpbin-xxx       Kubernetes SYNCED SYNCED SYNCED SYNCED       istiod-xxx
# curl-xxx          Kubernetes SYNCED SYNCED SYNCED SYNCED       istiod-xxx
```

### Inspect xDS Traffic with Envoy Admin API

```bash
# Port-forward to the Envoy admin interface on a sidecar
kubectl port-forward deploy/httpbin 15000:15000

# Then in another terminal:
# Full config dump
curl -s localhost:15000/config_dump | jq .

# Active clusters
curl -s localhost:15000/clusters

# Server info (shows Envoy version, uptime)
curl -s localhost:15000/server_info | jq .

# Stats with xDS metrics
curl -s localhost:15000/stats | grep "xds"
```

Envoy's admin API has no endpoint that forces a config refetch from the control plane. To make istiod push again, change a relevant config object (for example, apply or edit a VirtualService) or restart istiod, then confirm the proxy is `SYNCED` with `istioctl proxy-status`.

### Enable Verbose Logging in Istiod

Use `istioctl admin log`, which talks to istiod's ControlZ endpoint (port 9876) for you. Many istiod images ship without `curl`, so `kubectl exec ... curl` is not reliable.

```bash
# List istiod's logging scopes and their current levels
istioctl admin log

# Set log levels dynamically (no restart needed)
istioctl admin log --level ads:debug,push:debug

# Useful scopes:
# ads          — xDS connections, requests, and responses
# delta        — delta xDS
# push         — why pushes are triggered
# model        — service model changes
# kube         — Kubernetes service registry
# serviceentry — ServiceEntry registry

# Reset to defaults when done
istioctl admin log --reset
```

If you prefer the raw API, port-forward ControlZ with `kubectl port-forward -n istio-system deploy/istiod 9876:9876` and use its `/scopej/<scope>` endpoint from your laptop.

## Common Changes and Where to Make Them

| What you want to change | Where in the code |
|---|---|
| Add/modify Envoy listeners | `pilot/pkg/networking/core/listener_builder.go` |
| Modify HTTP route generation | `pilot/pkg/networking/core/route/route.go` |
| Change cluster (upstream) config | `pilot/pkg/networking/core/cluster_builder.go` |
| Add a new xDS resource type | `pilot/pkg/xds/ads.go`, `pilot/pkg/xds/delta.go` |
| Modify authn/authz policy translation | `pilot/pkg/security/` |
| Modify CA / certificate signing | `security/pkg/`, `pilot/pkg/bootstrap/istio_ca.go` |
| Change service discovery | `pilot/pkg/serviceregistry/kube/controller/` |
| Add a new feature flag | `pilot/pkg/features/pilot.go` |
| Modify sidecar injection | `pkg/kube/inject/` |
| Change Istiod startup/bootstrap | `pilot/pkg/bootstrap/server.go` |

## Cleaning Up

```bash
# Delete the kind cluster when done
kind delete cluster --name istio-dev

# Remove built artifacts
make clean
```

## Summary

The full development loop:

1. **Clone** the Istio repo and understand the source layout
2. **Create** a local kind cluster
3. **Make** your code change in `pilot/pkg/`
4. **Build** the Docker image with `make docker.pilot`
5. **Load** the image into kind
6. **Deploy** with `istioctl install` or `kubectl set image`
7. **Verify** with `istioctl proxy-config` and live traffic tests
8. **Iterate** using the `dev-loop.sh` script

Once this loop is second nature, you can confidently hack on any part of Istiod — from xDS generation to certificate management to service discovery — and see the results on real Envoy proxies in minutes.
