# Podinfo CLI

`podcli` is the client that ships in the podinfo container image and as a binary in the GitHub releases.
It runs health checks, opens WebSocket sessions and sends steady traffic to the echo endpoints.

## Health checks

The `check` commands exit with 1 when the check fails or the command is unknown, so they serve as Kubernetes exec probes
and as Helm and Timoni test hooks. All but `cert` can retry with `--retry` and `--delay`:

```sh
podcli check http localhost:9898/readyz --retry=2 --delay=2s --timeout=3s
podcli check tcp localhost:9898
podcli check grpc localhost:9999 --service=podinfo
podcli check cert podinfo.example.com
podcli check ws ws://localhost:9898/ws/echo
```

## WebSocket client

`podcli ws` opens an interactive session that sends each line typed and prints the replies:

```sh
podcli ws localhost:9898/ws/echo
```

## Echo traffic

`podcli echo` sends requests to the echo endpoints at a fixed rate, to keep steady traffic on a deployment
during rollouts and canary analysis:

```sh
podcli echo http http://podinfo:9898/echo --rate=10
podcli echo grpc podinfo:9999 --rate=10 --connections=3 --reconnect-interval=1m
```

It runs until `--duration` or until it is interrupted, and logs the stats every `--interval` and at the end:

```console
INFO	interval stats	{"sent": 100, "ok": 98, "failed": 2, "dropped": 0, "degraded": 0, "p50": "610µs", "p99": "3.4ms", "codes": {"202":98,"503":2}, "last_error": "status code 503"}
```

| Flag                     | Default   | Description                                                                |
|--------------------------|-----------|----------------------------------------------------------------------------|
| `--rate`                 | `1`       | Requests per second, from 0.001 to 10000                                   |
| `--duration`             | `0`       | How long to send requests, 0 runs until SIGINT or SIGTERM                  |
| `--interval`             | `10s`     | How often to log the stats                                                 |
| `--timeout`              | `5s`      | Timeout of each request                                                    |
| `--max-inflight`         | `10`      | Requests in flight at once, a request due beyond that is dropped           |
| `--connections`          | `1`       | Connections the requests are spread over, round-robin                      |
| `--reconnect-interval`   | `0`       | How often to replace each connection, one at a time, 0 disables it         |
| `--body`                 | `podinfo` | Request body                                                               |
| `--header`               |           | Request header or gRPC metadata as `key=value`, can be repeated            |
| `--insecure-skip-verify` | `false`   | Skip the server certificate verification, for `https://` and `--tls`       |
| `--tls`                  | `false`   | `echo grpc` only: use TLS                                                  |
| `--cert`, `--key`        |           | `echo grpc` only: client certificate and key PEM files for mTLS            |

Requests are sent on schedule without waiting for the previous ones. When the server is slow and `--max-inflight`
requests are in flight, the requests that are due are counted as dropped. HTTP 2xx and gRPC `OK` responses count
as ok, anything else as failed, and failed requests are not retried.

When the target calls backends, podcli reads the failed backend calls from the response, at any depth: from an
HTTP 2xx response with a JSON content type and an `X-Hostname` header, up to 64 KiB, and from the gRPC
`EchoResponse`. A request with a failed backend call still counts as ok, with its latency:

```console
INFO	interval stats	{"sent": 50, "ok": 50, "failed": 0, "dropped": 0, "degraded": 50, "p50": "1.7ms", "p99": "2.9ms", "codes": {"200":50}, "backends_failed": {"http://payments:9898/echo":50}, "last_backend_error": "http://payments:9898/echo: Post \"http://payments:9898/echo\": dial tcp 10.96.122.242:9898: connect: connection refused"}
```

| Field                | Description                                                                         |
|----------------------|-------------------------------------------------------------------------------------|
| `degraded`           | The ok requests with at least one failed backend call, a subset of `ok`             |
| `backends_failed`    | The failed calls per backend URL, absent when there are none                        |
| `last_backend_error` | `<url>: <error>` of the last failed backend call of the interval, interval lines only |

A response that is not from podinfo, does not decode or is over 64 KiB counts as no failed backend calls.

Behind a Kubernetes Service a connection stays on one pod, so with the defaults all the requests reach the same pod.
Use `--connections` to reach several pods at once, and `--reconnect-interval` to move the connections to other pods
over time, including the pods added by a scale up.
