# Podinfo Documentation

- [API](api.md): the HTTP and gRPC endpoints and their limits
- [CLI](podcli.md): the podcli health checks, WebSocket client and echo traffic commands
- [Web UI](web-ui.md): the rollout view, the spec sheet, the traffic map and the UI flags
- [Installation](install.md): Timoni, Helm, Kustomize, Docker and continuous delivery with Flux
- [OpenTelemetry](opentelemetry.md): traces, metrics and logs over OTLP
- [Cache](cache.md): Redis and Valkey in standalone, Cluster and Sentinel mode, with TLS and mTLS
- [JWT](jwt.md): issuing and validating tokens, signing keys and JWKS, rotation, remote issuers and Istio
- [Microservices](microservices.md): a weather service of seven instances chained over HTTP and gRPC, with a cache and steady traffic
- [SPIFFE mTLS](spiffe.md): X.509 SVIDs on the HTTPS and gRPC ports and for the backend calls
- [Go module](go-module.md): building podinfo into another Go program with its own version and defaults
- [Go module](go-module.md): building podinfo into another Go program with its own version and defaults
- [Migrating to v7](migration-v7.md): the breaking changes from 6.x and what to do about each
- [Maintenance](maintenance.md): updating the pinned versions and cutting a release
