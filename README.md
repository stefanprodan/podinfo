# podinfo

[![e2e](https://github.com/stefanprodan/podinfo/workflows/e2e/badge.svg)](https://github.com/stefanprodan/podinfo/blob/master/.github/workflows/e2e.yml)
[![test](https://github.com/stefanprodan/podinfo/workflows/test/badge.svg)](https://github.com/stefanprodan/podinfo/blob/master/.github/workflows/test.yml)
[![cve-scan](https://github.com/stefanprodan/podinfo/workflows/cve-scan/badge.svg)](https://github.com/stefanprodan/podinfo/blob/master/.github/workflows/cve-scan.yml)
[![Docker Pulls](https://img.shields.io/docker/pulls/stefanprodan/podinfo)](https://hub.docker.com/r/stefanprodan/podinfo)
[![slsa](https://slsa.dev/images/gh-badge-level2.svg)](https://github.com/stefanprodan/podinfo/attestations)
[![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/stefanprodan/podinfo)

Podinfo is a tiny web application made with Go that showcases best practices of running microservices in Kubernetes.
Podinfo is used by CNCF projects like [Flux](https://github.com/fluxcd/flux2) and [Flagger](https://github.com/fluxcd/flagger)
for end-to-end testing and workshops.

![podinfo-ui](https://raw.githubusercontent.com/stefanprodan/podinfo/gh-pages/screens/podinfo-ui-v7.png)

### Features

* [HTTP and gRPC API](docs/api.md) for testing clients, proxies and service meshes: echo, headers, status codes, delays, chunked responses and WebSockets
* [CLI](docs/podcli.md) with health checks for HTTP, TCP, TLS certificates, WebSocket and gRPC, and steady echo traffic over HTTP and gRPC
* Chaining of instances over HTTP and gRPC, each one calls its backends and passes on the trace context, to simulate [microservices](docs/microservices.md)
* Health checks (readiness and liveness)
* Graceful shutdown on interrupt signals
* File watcher for secrets and configmaps
* Instrumented with Prometheus and [OpenTelemetry](docs/opentelemetry.md) (traces, metrics and logs over OTLP)
* Structured logging with zap
* 12-factor app with viper
* Fault injection (random errors and latency) on HTTP and gRPC
* [JWT](docs/jwt.md) issuer and validator for testing meshes and gateways, with RSA, EC and HMAC keys, JWKS and key rotation
* TLS and [SPIFFE mTLS](docs/spiffe.md) on the HTTPS and gRPC ports, with X.509 SVIDs from the SPIFFE Workload API
* Redis and Valkey [cache](docs/cache.md) in standalone, Cluster and Sentinel mode, with TLS and mTLS
* [Web UI](docs/web-ui.md) embedded in the binary, with no external requests
* Swagger UI at `/swagger/`
* Timoni, Helm and Kustomize [installers](docs/install.md)
* Importable as a [Go module](docs/go-module.md) to build services on top of podinfo
* End-to-End testing with Kubernetes Kind and Helm
* Multi-arch container image with Docker buildx and GitHub Actions
* Container image signing with Sigstore cosign
* SBOMs and SLSA Provenance embedded in the container image
* CVE scanning with govulncheck

### Guides

* [Getting started with Timoni](https://timoni.sh/quickstart/)
* [Getting started with Flux](https://fluxcd.io/flux/get-started/)
* [Progressive Delivery with Flagger and Linkerd](https://docs.flagger.app/tutorials/linkerd-progressive-delivery)
* [Automated canary deployments with Kubernetes Gateway API](https://docs.flagger.app/tutorials/gatewayapi-progressive-delivery)

### Install

To install Podinfo on Kubernetes the minimum required version is **Kubernetes v1.23**
with Helm and Kustomize, and **Kubernetes v1.25** with Timoni.

#### Timoni

Install with [Timoni](https://timoni.sh):

```bash
timoni -n default apply podinfo oci://ghcr.io/stefanprodan/modules/podinfo
```

#### Helm

```bash
helm upgrade --install --wait podinfo --namespace default \
oci://ghcr.io/stefanprodan/charts/podinfo
```

#### Kustomize

```bash
kubectl apply -k github.com/stefanprodan/podinfo//kustomize
```

#### Docker

```bash
docker run -dp 9898:9898 stefanprodan/podinfo
```

See the [install guide](docs/install.md) for the Helm repository, a frontend with a backend and a cache,
and continuous delivery with Flux.

### Microservices simulation

Podinfo instances chained over HTTP and gRPC make a small microservice application out of one image.
The microservices example runs a weather service of seven instances, a Redis cache and two client apps
that keep steady HTTP and gRPC traffic on it. Slow down, break or scale any service, and see how a gateway,
a service mesh or a progressive delivery tool handles it on the traffic map.

![podinfo-ui-microservices](https://raw.githubusercontent.com/stefanprodan/podinfo/gh-pages/screens/podinfo-ui-v7-microservices.png)

```bash
kubectl apply -k github.com/stefanprodan/podinfo//deploy/microservices
```

See the [microservices guide](docs/microservices.md) for the experiments.

### License

Podinfo is licensed under the [Apache License 2.0](LICENSE).
# flux-sim test B 13:46:38
