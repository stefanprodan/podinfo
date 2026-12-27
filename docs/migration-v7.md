# Migrating to Podinfo v7

The changes in podinfo 7.0.0 that can break a setup running 6.x, with what to do about each.
Read the sections for the parts of podinfo you use. 6.17.0 is the last 6.x release.

## Telemetry

Podinfo is now configured with the standard `OTEL_*` variables, see [OpenTelemetry](opentelemetry.md).

| Setting       | 6.x                                    | 7.0                              | To keep the 6.x behavior                                       |
|---------------|----------------------------------------|----------------------------------|----------------------------------------------------------------|
| Enabled by    | `--otel-service-name`                  | `OTEL_EXPORTER_OTLP_ENDPOINT`    | Set the endpoint, and the name with `OTEL_SERVICE_NAME`        |
| OTLP protocol | gRPC, port 4317                        | `http/protobuf`, port 4318       | `OTEL_EXPORTER_OTLP_PROTOCOL=grpc`                             |
| Propagators   | W3C, B3, Jaeger, OpenTracing and X-Ray | `tracecontext,baggage`           | `OTEL_PROPAGATORS=tracecontext,baggage,b3,jaeger,ottrace,xray` |
| Metrics       | Prometheus only                        | Also pushed to the OTLP endpoint | `OTEL_METRICS_EXPORTER=none`                                   |

- `--otel-service-name` is deprecated. It only sets the service name, which defaults to `podinfo`.
- Resource attributes follow the current semantic conventions, with instance, process, host, OS and container attributes added.
- Spans: the per-handler spans and the backend connection sub-spans are gone. Probes, `/metrics`, gRPC health and reflection are not traced. Span names and `http.route` are `/status/{code}` instead of `/status/{code:[0-9]+}`.
- Logs exported over OTLP follow `--level`, so debug records need `--level=debug`.
- `/metrics` answers in OpenMetrics to scrapers that ask for it, with whole-number bucket bounds written as `le="1.0"` instead of `le="1"`. Prometheus 3 normalizes them. On Prometheus 2, update the queries and alerts that match `le="1"`.

## HTTP API

Errors return their status code instead of HTTP 200. The JSON body still has the `code` and the `message`,
and the `status` label of the Prometheus metrics follows. Update the clients, probes and alerts that expect 200:

| Case                                                | 6.x | 7.0 |
|-----------------------------------------------------|-----|-----|
| Invalid input                                       | 200 | 400 |
| `/token/validate` with a missing or invalid token   | 200 | 401 |
| Request body over 10 MiB                            | 200 | 413 |
| Store, cache and streaming failures                 | 200 | 500 |
| `/cache/{key}` without a cache server               | 200 | 503 |
| `GET /cache/{key}` when the cache is unreachable    | 404 | 500 |
| `DELETE /cache/{key}` that fails                    | 400 | 500 |
| `GET /store/{hash}`                                 | 202 | 200 |
| `GET /store/{hash}` of a missing file               | 200 | 404 |
| `/delay` request the client abandons                | 200 | 499 |

The defaults of `/api/info` and of the gRPC `Info` response changed:

| Field     | 6.x                              | 7.0                                      |
|-----------|----------------------------------|------------------------------------------|
| `message` | `greetings from podinfo v6.17.0` | `greetings from podinfo`                 |
| `color`   | `#34577c`                        | `#1f4e8c`                                |
| `logo`    | a GitHub URL                     | `/ui/cuddle_clap.gif`, served by podinfo |

Read the version from the `version` field. The new color is also the default of `ui.color` in the Helm chart and the Timoni module,
and of `PODINFO_UI_COLOR` in the Kustomize overlay. Set it to `#34577c` for the old color.

- `/env` and `/headers` mask the values of credentials: variables and headers such as `Authorization`, `Cookie` and names with `TOKEN`, `KEY` or `SECRET`, and the userinfo and sensitive query parameters of URLs. Tests that read secrets from them get masked values.
- `POST /echo` and `POST /api/echo` with `--backend-url` return the [call graph](api.md#echo-call-graph), an object with `hostname`, `body` and `backends`, instead of an array with the body or the error of each backend. Read the `status` and `error` of the `backends` entries. The backend bodies are not returned.
- The echo backend calls do not follow redirects, so a 3xx response is a failed call. A backend that does not accept the connection within `--http-client-dial-timeout` (2s) is a failed call.
- `--random-delay`, `--random-error` and fault injection skip the probes, `/metrics`, pprof, `/readyz/*`, `/fault_injection/*` and the web UI. An instance with `--random-delay` or `--random-error` no longer fails its own probes. See [faults](api.md#faults).
- Every error of the API endpoints has the JSON body with the `code` and the `message`. Fault injection answers `{"code": 500, "message": "fault injection enabled"}` instead of `{"status": "fault injection enabled"}`. Unrouted paths and methods answer `404` and `405` with JSON instead of the plain text `404 page not found` and an empty body. Random errors, the `503` of `/healthz` and `/readyz`, and the `404` of a missing cache key, which had no body, have one.
- The metrics port serves only `/metrics`, `/healthz`, `/readyz` and pprof. `/debug/vars`, `/debug/requests` and `/debug/events` are gone, and pprof has no `cmdline` on either port.
- `/healthz` on the metrics port reports the pod state instead of always answering 200: it returns 503 with `--unhealthy` and during shutdown. Its body is `{"status": "OK"}` instead of `OK`.

## JWT

See the [JWT guide](jwt.md) for the new token format and validation rules.

- Tokens carry the subject in `sub` instead of the `name` claim.
- `GET /token/validate` returns `sub`, `iss`, `aud`, `issued_at`, `expires_at` and `claims` instead of `token_name` and `expires_at`. Read `sub` instead of `token_name`.
- Tokens signed with HS384 or HS512 are rejected. Sign them with HS256, or give podinfo an RSA or EC key with `--jwt-key-file`.
- A `PODINFO_JWT_SECRET` shorter than 32 bytes is a startup error.
- gRPC `TokenValidate` returns `Unauthenticated` for an invalid token instead of OK with a message.

## gRPC API

- The protobuf packages are versioned, so every method path changes. Add `.v1` to the package: `/info.InfoService/Info` is now `/info.v1.InfoService/Info`.
- The Echo and Token request and response messages are renamed. Clients with stubs generated from the 6.x protos must regenerate them.
- `EnvService/Env` and `HeaderService/Header` mask credential values as `/env` and `/headers` do.
- `HeaderService/Header` no longer echoes an `x-spiffe-id` sent by the client. With SPIFFE mTLS it reports the verified client ID.
- Health reports `NOT_SERVING` with `--unhealthy`, with `--unready`, during shutdown, and for the `--grpc-service-name` service after `POST /readyz/disable`. `podcli check grpc` fails on it.
- `--random-delay`, `--random-error` and fault injection now apply to gRPC calls, except health checking and reflection. The calls are delayed, or fail with `Internal`, `InvalidArgument` or `Aborted`.

## Cache

- `tcp://` in `--cache-server` is deprecated, use `redis://`. See [cache](cache.md) for the URL format.
- An invalid cache configuration is a startup error.
- `/cache/{key}` returns 400 for a key over 1 KiB.
- The key named after the hostname, which held the version, is replaced by the [`pod:<hostname>` hash](cache.md#pods-and-requests). Read its `version` field.

## Command line and container image

- The image no longer contains the `/home/app/ui` directory, as the UI is embedded in the binary. `--ui-path=./ui` fails at startup.
- `--ui-path` is deprecated. Drop it, or to replace the embedded UI point it at a directory with an `index.html` page.
- An unknown `--level`, negative random delay bounds and a `--port-metrics` that cannot listen are startup errors.
- `--h2c` no longer supports the HTTP/1.1 `Upgrade: h2c` handshake. Clients must send HTTP/2 directly, as gRPC clients and `curl --http2-prior-knowledge` do.
- The gRPC server and the metrics port bind to `--host`, like the HTTP port.
- `podcli check` exits 1 instead of 0 on an unknown or missing command, so a mistyped exec probe fails.
- `podcli ws` exits 1 when the connection fails.

## Helm chart

- The values are validated against a JSON schema. Unknown keys in the chart's value blocks, such as `ui.colour`, and values of the wrong type fail `helm install`, `upgrade`, `lint` and `template`. Fix the key or the type that `helm` reports.
- A `serviceAccount.name` set with `serviceAccount.enabled: false` is now used instead of ignored. Create that account, or remove the name.
- With `namespaceOverride`, the ServiceAccount and the bundled Redis are created in that namespace instead of the release namespace, so Redis is recreated there. A ServiceAccount created there by hand must be deleted, or given Helm's ownership metadata, before the upgrade.
- `grpcRoute.enabled` without `service.grpcPort` fails the render.
- The Service ports set `appProtocol`: `http` on the HTTP port and `kubernetes.io/h2c` on the gRPC port.
- `nodeSelector` and `tolerations` also apply to the bundled Redis, which moves to the selected nodes. `securityContext` and `podSecurityContext` also apply to the hook jobs and the test pods.

## Timoni module

- The `test.image` and `test.grpcImage` values are removed, as the tests run with the podinfo image. Remove them from your bundles.

## Manifests

- The `deploy/secure` demo and `deploy/kind.sh` are removed.
- The cache in `deploy` mounts its Redis config at `/redis-config` instead of `/redis-master`.
