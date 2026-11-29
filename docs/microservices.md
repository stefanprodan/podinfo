# Microservices simulation

Podinfo instances chained over HTTP and gRPC make a small microservice application out of one image.
The [deploy/microservices](../deploy/microservices) example runs a weather service of seven instances,
a Redis cache and two client apps that keep steady traffic on it. Use it to try out service meshes, gateways,
network policies, progressive delivery and observability stacks against a realistic graph,
and to see how they handle slow, failing and missing services.

![podinfo-ui-microservices](https://raw.githubusercontent.com/stefanprodan/podinfo/gh-pages/screens/podinfo-ui-v7-microservices.png)

## The weather service

```text
web-app ────HTTP─▶ weather ─▶ nowcast ─▶ station ───┐
mobile-app ─gRPC─▶    │           ├────▶ satellite ─┤
                      │           └────▶ radar ─────┼─▶ cache
                      ├─────▶ forecast ─────────────┤
                      └─────▶ climate ──────────────┘
```

| Workload     | Role                                                    | Calls                             |
|--------------|---------------------------------------------------------|-----------------------------------|
| `web-app`    | The website, 5 requests per second over HTTP            | `weather`                         |
| `mobile-app` | The mobile app, 5 requests per second over gRPC         | `weather`                         |
| `weather`    | Answers the apps with the current conditions, the forecast and the climate | `nowcast`, `forecast`, `climate` |
| `nowcast`    | The current conditions, from the live measurements      | `station`, `satellite`, `radar`   |
| `station`    | Ground weather station readings                         | `cache`                           |
| `satellite`  | Satellite readings                                      | `cache`                           |
| `radar`      | Rain radar readings                                     | `cache`                           |
| `forecast`   | The latest model run for the place                      | `cache`                           |
| `climate`    | The long-term averages for the place and the date       | `cache`                           |

Every edge between the services exists for both protocols: the requests of `web-app` are forwarded over HTTP
and those of `mobile-app` over gRPC. The services keep no data, the roles are the story: a request reaches every
service, and the five leaves count it in the cache in the background.

## Building blocks

| Block        | Setting                                                | Effect                                                                                   |
|--------------|--------------------------------------------------------|------------------------------------------------------------------------------------------|
| HTTP call    | `--backend-url=http://<service>:9898/echo`             | `POST /echo` calls the backend and returns the [call graph](api.md#echo-call-graph)      |
| gRPC call    | `--grpc-backend-url=grpc://<service>:9999`             | `echo.v1.EchoService/Echo` calls the backend and returns the call graph                  |
| Fan-out      | repeat the backend flags                               | the backends are called concurrently                                                     |
| Cache        | `--cache-server=redis://<service>:6379`                | every request is counted in Redis or Valkey, see [pods and requests](cache.md#pods-and-requests) |
| HTTP traffic | `podcli echo http http://<service>:9898/echo --rate=5` | five requests per second, with the stats logged every ten seconds, see [echo traffic](podcli.md#echo-traffic) |
| gRPC traffic | `podcli echo grpc <service>:9999 --rate=5`             | the same over gRPC                                                                       |
| Faults       | `--random-delay`, `--random-error`, `POST /fault_injection/enable` | slow down or fail the HTTP and gRPC calls to a service, see the [API](api.md)  |

A service answers once all its backends have answered. A failed backend call is reported in the call graph,
and the service still answers `200` over HTTP and `OK` over gRPC.

## Deploy

```sh
kubectl apply -k github.com/stefanprodan/podinfo//deploy/microservices
kubectl -n microservices wait deploy --all --for=condition=Available
```

The client apps log the requests of the last ten seconds:

```console
$ kubectl -n microservices logs deploy/web-app --tail=1
INFO	interval stats	{"sent": 50, "ok": 50, "failed": 0, "dropped": 0, "degraded": 0, "p50": "2.9ms", "p99": "4.9ms", "codes": {"200":50}}
$ kubectl -n microservices logs deploy/mobile-app --tail=1
INFO	interval stats	{"sent": 50, "ok": 50, "failed": 0, "dropped": 0, "degraded": 0, "p50": "3.4ms", "p99": "14ms", "codes": {"OK":50}}
```

A request to `weather` returns every call below it:

```console
$ kubectl -n microservices exec deploy/web-app -- curl -s -d hello http://weather:9898/echo |
  jq -c '.. | objects | select(has("url")) | {url, status, duration}'
{"url":"http://nowcast:9898/echo","status":200,"duration":"0.000776875s"}
{"url":"http://station:9898/echo","status":202,"duration":"0.000332292s"}
{"url":"http://satellite:9898/echo","status":202,"duration":"0.000282166s"}
{"url":"http://radar:9898/echo","status":202,"duration":"0.000226042s"}
{"url":"http://forecast:9898/echo","status":202,"duration":"0.000276708s"}
{"url":"http://climate:9898/echo","status":202,"duration":"0.000330167s"}
```

To watch the graph, forward the `weather` port and open the [traffic map](web-ui.md#traffic-map)
at http://localhost:9898:

```sh
kubectl -n microservices port-forward svc/weather 9898:9898
```

## Experiments

Each experiment changes one service. Undo it with the last command of the experiment.
Re-applying the example resets the flags, but not the number of replicas.

### Satellite lost

Take the satellite feed away:

```sh
kubectl -n microservices scale deploy/satellite --replicas=0
```

On Kind, the connections to a Service without endpoints get no answer.
The HTTP calls give up after `--http-client-dial-timeout`, 2s by default, so every HTTP request takes two seconds.
The gRPC calls fail at once, while the connection is retried in the background.
Both apps keep getting answers, with the failed calls counted as `degraded`:

```console
$ kubectl -n microservices logs deploy/web-app --tail=1
INFO	interval stats	{"sent": 50, "ok": 50, "failed": 0, "dropped": 0, "degraded": 50, "p50": "2.1s", "p99": "2.1s", "codes": {"200":50}, "backends_failed": {"http://satellite:9898/echo":50}, "last_backend_error": "http://satellite:9898/echo: Post \"http://satellite:9898/echo\": dial tcp 10.96.171.78:9898: i/o timeout"}
$ kubectl -n microservices logs deploy/mobile-app --tail=1
INFO	interval stats	{"sent": 50, "ok": 50, "failed": 0, "dropped": 0, "degraded": 50, "p50": "2.9ms", "p99": "4.1ms", "codes": {"OK":50}, "backends_failed": {"grpc://satellite:9999":50}, "last_backend_error": "grpc://satellite:9999: connection error: desc = \"transport: Error while dialing: dial tcp 10.96.171.78:9999: i/o timeout\""}
```

```sh
kubectl -n microservices scale deploy/satellite --replicas=1
```

### Slow station

Make the weather station answer in 500 ms to 1 s:

```sh
kubectl -n microservices patch deploy station --type=json -p '[
  {"op":"add","path":"/spec/template/spec/containers/0/command/-","value":"--random-delay"},
  {"op":"add","path":"/spec/template/spec/containers/0/command/-","value":"--random-delay-unit=ms"},
  {"op":"add","path":"/spec/template/spec/containers/0/command/-","value":"--random-delay-min=500"},
  {"op":"add","path":"/spec/template/spec/containers/0/command/-","value":"--random-delay-max=1000"}]'
```

The slowest leaf sets the latency of every request, over both protocols:

```console
$ kubectl -n microservices logs deploy/web-app --tail=1
INFO	interval stats	{"sent": 50, "ok": 49, "failed": 0, "dropped": 0, "degraded": 0, "p50": "880ms", "p99": "1s", "codes": {"200":49}}
$ kubectl -n microservices logs deploy/mobile-app --tail=1
INFO	interval stats	{"sent": 50, "ok": 49, "failed": 0, "dropped": 0, "degraded": 0, "p50": "880ms", "p99": "1s", "codes": {"OK":49}}
```

```sh
kubectl apply -k github.com/stefanprodan/podinfo//deploy/microservices
```

### Flaky radar

Make the radar fail one call in three:

```sh
kubectl -n microservices patch deploy radar --type=json -p '[
  {"op":"add","path":"/spec/template/spec/containers/0/command/-","value":"--random-error"}]'
```

The failed calls get HTTP `500`, `400` or `409` and gRPC `Internal`, `InvalidArgument` or `Aborted`.
The probes are exempt, so the radar pod stays ready while it fails the calls:

```console
$ kubectl -n microservices logs deploy/web-app --tail=1
INFO	interval stats	{"sent": 50, "ok": 50, "failed": 0, "dropped": 0, "degraded": 13, "p50": "2.9ms", "p99": "4.1ms", "codes": {"200":50}, "backends_failed": {"http://radar:9898/echo":13}, "last_backend_error": "http://radar:9898/echo: response status code 400"}
$ kubectl -n microservices logs deploy/mobile-app --tail=1
INFO	interval stats	{"sent": 50, "ok": 50, "failed": 0, "dropped": 0, "degraded": 13, "p50": "3.4ms", "p99": "4.9ms", "codes": {"OK":50}, "backends_failed": {"grpc://radar:9999":13}, "last_backend_error": "grpc://radar:9999: random error"}
```

To fail every call of one replica instead, enable fault injection in its pod:

```sh
kubectl -n microservices exec deploy/radar -- curl -s -X POST localhost:9898/fault_injection/enable
```

```sh
kubectl apply -k github.com/stefanprodan/podinfo//deploy/microservices
```

### Load balancing

Scale the radar to three replicas:

```sh
kubectl -n microservices scale deploy/radar --replicas=3
```

A Kubernetes Service balances connections, not requests. `nowcast` keeps one connection to `radar` per protocol,
so all its calls reach the pod it was connected to before the scale-up, and the new pods get nothing.
The request counts of each pod in the cache show it. Read them twice, 30 seconds apart,
with `redis-cli hgetall requests:<pod>` in the cache pod. The difference:

```text
radar-68d86788d8-44pp2  +155 POST /echo  +151 echo.v1.EchoService/Echo
radar-68d86788d8-rnlp7  +0
radar-68d86788d8-xk8cl  +0
```

Restarting `nowcast` only moves its two connections. The HTTP calls land on one pod, the gRPC calls on another,
and the third stays idle:

```sh
kubectl -n microservices rollout restart deploy/nowcast
```

```text
radar-68d86788d8-44pp2  +0 POST /echo    +151 echo.v1.EchoService/Echo
radar-68d86788d8-rnlp7  +154 POST /echo  +0 echo.v1.EchoService/Echo
radar-68d86788d8-xk8cl  +0
```

The client apps replace their connections every 30 seconds with `--reconnect-interval=30s`, so a scaled-up
`weather` gets their requests over time: the HTTP ones unevenly, the gRPC ones all at once on one pod.

```sh
kubectl -n microservices scale deploy/radar --replicas=1
```

To spread the requests themselves, put a proxy that balances at L7 on each hop:

- **Into the cluster:** a [Gateway API](https://gateway-api.sigs.k8s.io/) gateway in front of `weather`,
  with an `HTTPRoute` for port 9898 and a `GRPCRoute` for port 9999. The apps connect to the gateway,
  and it sends each request to a ready `weather` pod, so a scaled-up `weather` gets traffic at once.
- **Between the services:** a service mesh, whose proxies balance every HTTP request and gRPC call from
  `weather` to `nowcast` and from `nowcast` to the leaves over all the ready pods, whatever connections
  podinfo keeps.

With the mesh in place, rerun the experiment: the request counts of the three radar pods should grow
evenly for both protocols, without restarting `nowcast`.

### Also try

- Stop the cache with `kubectl -n microservices scale deploy/cache --replicas=0`. The leaves log
  `cache server is offline`, and every request is still served.
- Raise the traffic with `--rate=50 --connections=10` on a client app, and watch the requests count as `dropped`
  when a slow service fills `--max-inflight`.
- Restart a service with `kubectl -n microservices rollout restart` while the apps run, to test graceful shutdown.
- Set `OTEL_EXPORTER_OTLP_ENDPOINT` on the services to get the trace of a request across all seven,
  see [OpenTelemetry](opentelemetry.md).

## Clean up

```sh
kubectl delete namespace microservices
```
