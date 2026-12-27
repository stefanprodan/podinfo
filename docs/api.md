# Podinfo API

## HTTP API

* `GET /` serves the web UI to browsers and prints the runtime information to other clients
* `GET /api/info` returns the runtime information as JSON, with the Kubernetes `node` when `--node-name` or `PODINFO_NODE_NAME` is set, polled by the web UI
* `GET /api/pod` returns the runtime information, with the same `node`, the environment variables and the request headers of one pod, with secret values masked, polled by the web UI while its spec sheet is open
* `GET /version` prints podinfo version and git commit hash
* `GET /metrics` returns HTTP requests duration and Go runtime metrics
* `GET /healthz` used by Kubernetes liveness probe, also on the metrics port without the `--prefix`
* `GET /readyz` used by Kubernetes readiness probe, also on the metrics port without the `--prefix`
* `POST /readyz/enable` signals the Kubernetes LB that this instance is ready to receive traffic, also in the gRPC health of the `--grpc-service-name` service; it takes effect once the SPIFFE SVID is issued, and has none during shutdown or on the gRPC health with `--unhealthy`
* `POST /readyz/disable` signals the Kubernetes LB to stop sending requests to this instance, also in the gRPC health of the `--grpc-service-name` service
* `POST /fault_injection/enable` makes this instance respond with HTTP 500 to the HTTP API and with gRPC `Internal` to the gRPC API (see [faults](#faults) for what stays healthy), for testing client-side circuit breakers and outlier detection against a single failing replica
* `POST /fault_injection/disable` restores normal responses
* `GET /fault_injection/status` returns the current fault injection state (`enabled` or `disabled`)
* `GET/POST/PUT /status/{code}` returns the status code
* `GET /panic` crashes the process with exit code 255
* `POST /echo` and `POST /api/echo` echo the posted content with `202`, or with `--backend-url` call every backend and return the [call graph](#echo-call-graph) with `200`; without backends the content is logged at debug level
* `GET/POST /env` returns the environment variables as a JSON array, with secret values masked
* `GET/POST /headers` returns a JSON with the request HTTP headers, with credential values masked, plus `X-Spiffe-Id` for SPIFFE mTLS clients
* `GET /delay/{seconds}` waits for the specified period, which can exceed `--http-server-timeout`; more than 9223372036 seconds (the longest period a duration holds) returns `400`
* `POST /token` issues a JWT token for the subject in the plain-text body, valid for one minute `JWT=$(curl -sd 'alice' podinfo:9898/token | jq -r .token)`; a JSON body sets the `sub`, `aud`, `ttl` and `claims` `curl -H 'Content-Type: application/json' -d '{"sub":"alice","aud":["backend"],"ttl":"30s","claims":{"role":"admin"}}' podinfo:9898/token`
* `GET /token/validate` validates the JWT token and returns its claims `curl -H "Authorization: Bearer $JWT" podinfo:9898/token/validate`, the `aud` and `claim` parameters require an audience and claims `/token/validate?aud=backend&claim=role:admin`
* `GET/HEAD /.well-known/jwks.json` returns the public keys that validate the JWT tokens as a JSON Web Key Set, with no keys when the tokens are signed with an HMAC key
* `GET /configs` returns a JSON with configmaps and/or secrets mounted in the `config` volume
* `POST/PUT /cache/{key}` saves the posted content to Redis or Valkey
* `GET /cache/{key}` returns the content from Redis or Valkey if the key exists
* `DELETE /cache/{key}` deletes the key from Redis or Valkey if it exists
* `POST/PUT /store` writes the posted content to disk at /data/hash and returns the SHA1 hash of the content
* `GET /store/{hash}` returns the content of the file /data/hash if it exists
* `GET/HEAD /artifact` returns the files from `--artifact-path` (default `./kustomize`) as a tar.gz, with the sha256 digest in the `X-Artifact-Digest` header
* `GET /ws/echo` echos content via websockets `podcli ws ws://localhost:9898/ws/echo`
* `GET /chunked/{seconds}` uses `transfer-encoding` type `chunked` to give a partial response and then waits for the specified period, which can exceed `--http-server-timeout`; more than 9223372036 seconds returns `400` before any header is sent
* `GET /swagger/` serves the Swagger UI
* `GET/HEAD /swagger.json` returns the Swagger 2.0 spec, used for Linkerd service profiling and Gloo routes discovery

Errors of the API endpoints are returned with their HTTP status code and a JSON body with the `code` and the `message`.
This includes the `404` and `405` of unrouted paths and methods, and the faults. `/status/{code}` returns only the status code.
The web UI and Swagger UI files, the `/ws/echo` handshake, pprof, and the `404` and `405` of the metrics port answer in
plain text.

## gRPC API

* `/grpc.health.v1.Health/Check` health checking, the liveness without a service name and the readiness with the `--grpc-service-name`
* `/echo.v1.EchoService/Echo` echos the received content and calls `Echo` on the `--grpc-backend-url` backends, returning the [call graph](#echo-call-graph)
* `/version.v1.VersionService/Version` returns podinfo version and Git commit hash
* `/cache.v1.CacheService/Set` saves the value under the key in Redis or Valkey
* `/cache.v1.CacheService/Get` returns the value of the key from Redis or Valkey, or `NOT_FOUND` if the key does not exist
* `/cache.v1.CacheService/Delete` deletes the key from Redis or Valkey
* `/delay.v1.DelayService/Delay` returns a successful response after the given seconds in the body of gRPC request; negative seconds or more than 9223372036 return `InvalidArgument`
* `/env.v1.EnvService/Env` returns environment variables as a JSON array, with secret values masked
* `/header.v1.HeaderService/Header` returns the headers present in the gRPC request, with credential values masked, plus `x-spiffe-id` for SPIFFE mTLS clients. Any custom header can also be given as a part of request and that can be returned using this API
* `/info.v1.InfoService/Info` returns the runtime information, with the same `node` as over HTTP
* `/pod.v1.PodService/Pod` returns the runtime information, with the same `node`, the environment variables and the request metadata of one pod, with secret values masked, plus `x-spiffe-id` for SPIFFE mTLS clients
* `/panic.v1.PanicService/Panic` crashes the process
* `/status.v1.StatusService/Status` returns the gRPC Status code given in the request body, by its name like `NotFound`; `OK` (or `Ok`) succeeds and an unknown name fails with `Unknown`
* `/store.v1.StoreService/Write` writes the content to disk at /data/hash and returns the SHA1 hash of the content
* `/store.v1.StoreService/Read` returns the content of the file /data/hash, or `NOT_FOUND` if it does not exist
* `/token.v1.TokenService/TokenGenerate` issues a JWT token valid for one minute by default; the request can set the `subject`, `audience`, `ttl_seconds` and `claims`
* `/token.v1.TokenService/TokenValidate` validates the JWT token in the `authorization` metadata and returns its claims, the `audience` and `claims` of the request require an audience and claims

The tokens are for testing. They have the claims `iss` (`--jwt-issuer`, default `podinfo`), `sub`, `iat`, `exp`,
`aud` when requested and the extra claims of the request.
They are signed with HS256 and a built-in key unless `PODINFO_JWT_SECRET` or `--jwt-key-file` is set.
A missing or invalid token gets `401` (gRPC `Unauthenticated`).
A valid one that lacks a required audience or claim gets `403` (gRPC `PermissionDenied`).
The [JWT guide](jwt.md) covers the signing keys and their rotation, the validation rules, the tokens of another issuer
(`--jwt-jwks-url`) and a setup with Istio.

## Faults

`--random-delay`, `--random-error` and runtime fault injection (`/fault_injection/enable`) apply to the API only:
the HTTP endpoints listed above, `/` for clients that are not browsers included, and the gRPC services. They skip
the web UI (the page browsers get at `/` and its `/ui/*` assets), the Swagger UI with `/swagger.json`, the probes,
metrics, pprof, the `/readyz/*` and `/fault_injection/*` endpoints, and gRPC health checking and reflection, so the
UI loads at once and shows the API being slow or failing, and Kubernetes keeps the pod running.

`--random-delay` waits a random time from `--random-delay-min` up to, but not including, `--random-delay-max`, in
`--random-delay-unit` (`s` or `ms`), 0 to 4 seconds by default; with equal min and max it waits exactly that long.
`--random-error` fails one request in three with HTTP `500`, `400` or `409` and gRPC `Internal`, `InvalidArgument` or
`Aborted` with the message `random error`. Fault injection is checked first, and a gRPC call stops waiting when its
deadline passes.

## Server timing

The HTTP API responses, errors included, have a `Server-Timing: app;dur=<ms>` header
([W3C Server Timing](https://www.w3.org/TR/server-timing/)): the milliseconds, with one decimal, from the request
reaching the API handlers to the response headers being written. It includes reading the request body, `--random-delay`, the faults and, on the echo
endpoints, the wait on the backends; `/chunked` reports the time until its headers. A client that subtracts it from the
round trip it measured gets the time spent outside the pod, as the [traffic map](web-ui.md#traffic-map) does for `/api/echo`.

The header is not set on what the faults skip (the web UI, the Swagger UI with `/swagger.json`, the probes, metrics,
pprof, the `/readyz/*` and `/fault_injection/*` endpoints), on `/ws/echo`, on the `404` and `405` of paths and methods
podinfo does not serve, nor on gRPC.

## Echo call graph

Podinfo instances chained with `--backend-url` or `--grpc-backend-url` answer an echo request with the graph
of the calls below the service that was called:

```console
$ curl -s -d hello http://frontend:9898/echo
{
  "hostname": "frontend-5d8c7f9b6-x2k4q",
  "body": "hello",
  "backends": [
    {
      "url": "http://orders:9898/echo",
      "status": 200,
      "duration": "0.002134s",
      "hostname": "orders-6b7d9c5f4-8zvqp",
      "backends": [
        {
          "url": "http://payments:9898/echo",
          "duration": "0.001207s",
          "error": "Post \"http://payments:9898/echo\": dial tcp 10.96.122.242:9898: connect: connection refused"
        }
      ]
    },
    {
      "url": "http://catalog:9898/echo",
      "status": 202,
      "duration": "0.000712s",
      "hostname": "catalog-78f898fd85-65f8r"
    }
  ]
}
```

| Field      | Description                                                                                                  |
|------------|--------------------------------------------------------------------------------------------------------------|
| `hostname` | The pod that answered, from its `X-Hostname` header or `x-hostname` gRPC metadata                           |
| `body`     | The echoed content, at the root only                                                                         |
| `backends` | One entry per backend in the order of the flags, each with the backends it called                           |
| `url`      | The backend URL, without credentials, query and fragment                                                     |
| `status`   | HTTP only: the status code of the backend; a podinfo backend answers `202` without backends and `200` with |
| `code`     | gRPC only: the status code name of a failed call, like `Unavailable`                                         |
| `duration` | How long the call took, in seconds, absent when no request was sent                                          |
| `error`    | Why the call failed, absent on success                                                                       |

The response is `200` and gRPC `OK` when backends fail. List the failed calls with
`jq '[.. | objects | select(has("error"))]'`, and compare durations with `rtrimstr("s") | tonumber`.
The body of a backend is not returned, so the response grows with the number of backends in the graph, not with the body.
Redirects are not followed: a `3xx` backend response is a failed call, like a `4xx` or `5xx`.

A backend that drops the connects, like a Service without endpoints on some clusters, is a failed call once the connect
times out. Over HTTP every call waits for `--http-client-dial-timeout`, `2s` by default, which also bounds the DNS lookup.
Over gRPC the first calls wait up to 2s, then the calls fail at once while the connection is retried in the background.
`--http-client-timeout` and `--grpc-client-timeout` limit the whole call, `2m` by default, and `0` means no timeout.
An echo request with backends can outlast `--http-server-timeout`: the HTTP server moves its read and write deadlines
past `--http-client-timeout` plus `--http-server-timeout`, so a slow backend does not lose the call graph. With
`--http-client-timeout=0` the deadlines are not extended.

The echo responses have an `X-Hostname` header and `x-hostname` gRPC metadata, also on their errors, the errors of
`--random-error` and of fault injection. The HTTP answers, `200` and `202`, also have `X-Color`
with the `--ui-color` value. Calls to the backends carry the depth of the call in the `X-Echo-Depth` header and
`x-echo-depth` gRPC metadata, from `1` for the backends of the first service. A service at depth `10` does not
call its backends and reports them with the error `max echo depth of 10 exceeded`, so a cycle returns ten levels
of answers and stops.

## Limits

Both APIs accept request bodies, cache values and store files up to 10 MiB, and cache keys up to 1 KiB without a slash.
An echo backend response over 64 MiB is reported as a failed backend call.
gRPC clients that read values or files over 4 MiB must raise their receive limit, for example `grpcurl -max-msg-sz 10486784`.
