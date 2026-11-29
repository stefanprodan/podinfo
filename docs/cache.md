# Podinfo Cache

The `/cache/{key}` endpoints and the gRPC `cache.v1.CacheService` share one client that stores values in Redis or Valkey:

```bash
podinfo --cache-server=redis://redis:6379
```

| Setting                                                     | Description                                                                                         |
|-------------------------------------------------------------|-----------------------------------------------------------------------------------------------------|
| `--cache-server`                                            | `redis://[user:password@]host:port[/db]`, `rediss://` for TLS, `valkey://` and `valkeys://` as aliases |
| `--cache-cluster`                                           | Cluster mode, implied when the URL has more addresses as `?addr=host:port` parameters               |
| `--cache-sentinel-primary`                                  | Name of the primary monitored by Sentinel, the URL addresses are then the Sentinels                 |
| `--cache-ca-file`                                           | CA bundle that verifies the server certificate instead of the system roots                          |
| `--cache-cert-path`                                         | Directory with the `tls.crt` and `tls.key` client key pair for mTLS, reloaded on rotation           |
| `PODINFO_CACHE_USERNAME`, `PODINFO_CACHE_PASSWORD`          | Credentials, instead of putting them in the URL                                                     |
| `PODINFO_CACHE_SENTINEL_PASSWORD`                           | Password of the Sentinels                                                                           |

Without `--cache-server` the endpoints return HTTP 503 and the gRPC service returns `UNAVAILABLE`. An invalid cache configuration is a startup error.

## Pods and requests

With a cache server, every podinfo instance keeps two hashes in it, named after its hostname, the pod name in Kubernetes:

| Key                    | Fields                                                                         |
|------------------------|--------------------------------------------------------------------------------|
| `pod:<hostname>`       | `version` and `revision`, written at startup and every 20 seconds              |
| `requests:<hostname>`  | the number of requests served, one field per route, created by the first request |

A request is counted under the name of its span: the method and the route for HTTP, like `POST /echo`
and `GET /cache/{key}`, and the full method for gRPC, like `echo.v1.EchoService/Echo`.
The requests that are not traced are not counted: `/healthz`, `/readyz`, `/metrics`, the gRPC health checks and reflection.

```console
$ redis-cli --scan --pattern 'pod:*'
pod:frontend-5d8c7f9b6-x2k4q
$ redis-cli hgetall requests:frontend-5d8c7f9b6-x2k4q
1) "POST /echo"
2) "1842"
3) "echo.v1.EchoService/Echo"
4) "1840"
```

The counts are sent in the background, one transaction with `HINCRBY` and `EXPIRE` per request, so the load on the cache
follows the API traffic while a slow or unreachable cache never delays a request. A count that fails is not sent again,
and when the cache cannot keep up, requests are left out of the count.

Both keys expire one minute after their last write, so they outlive the instance by a minute at most.
The counts belong to the hostname: an instance that restarts under the same hostname within that minute continues them,
and a cache outage of 40 seconds or more can start them again.

## Cluster and Sentinel with TLS

The client dials the addresses that the cluster nodes and Sentinels announce, not the hostnames in the URL.
With TLS, the servers must announce hostnames instead of pod IPs, or the certificate verification fails:

- Cluster: `cluster-announce-hostname <hostname>` and `cluster-preferred-endpoint-type hostname`
- Sentinel: `replica-announce-ip <hostname>` on the servers, `sentinel resolve-hostnames yes` and `sentinel announce-hostnames yes` on the Sentinels
