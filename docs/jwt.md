# Podinfo JWT

To test JWT validation in a mesh or a gateway, one podinfo issues the tokens and serves the JWKS,
and another behind the proxy validates the forwarded token again.

The tokens are for testing. `/token` has no authentication: anyone who can call it can mint a token with any subject,
audience and claims. There is no OIDC discovery: give the validator the JWKS URL, `/.well-known/jwks.json`.

By default the tokens are signed with a public HMAC key and the JWKS is empty. A mesh needs podinfo started with
`--jwt-key-file` and an RSA or EC key, see [signing keys](#signing-keys).

The first examples call a podinfo started with the default key, `podinfo --grpc-port=9999`.

## Issuing tokens

`POST /token` with a plain-text body issues a token for that subject:

```bash
curl -sd 'alice' localhost:9898/token
```

```json
{
  "token": "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJleHAiOjE3OTU4OTM5ODMsImlhdCI6MTc5NTg5MzkyMywiaXNzIjoicG9kaW5mbyIsInN1YiI6ImFsaWNlIn0.8hRIvjCOyMQojy5_IqGxCETmvXgB8yxL8gpoL-n01ds",
  "expires_at": "2026-11-28T21:26:23+02:00"
}
```

A JSON body, sent with `Content-Type: application/json`, sets the subject, the audience, the lifetime and extra claims.
All the fields are optional:

```bash
JWT=$(curl -s -H 'Content-Type: application/json' \
  -d '{"sub":"alice","aud":["backend"],"ttl":"30s","claims":{"role":"admin","groups":["dev","ops"]}}' \
  localhost:9898/token | jq -r .token)
```

Over gRPC:

```bash
grpcurl -plaintext -d '{"subject":"alice","audience":["backend"],"ttl_seconds":30,"claims":{"role":"admin"}}' \
  localhost:9999 token.v1.TokenService/TokenGenerate
```

| JSON field | gRPC field    | Claim   | Value                                                            |
|------------|---------------|---------|------------------------------------------------------------------|
| `sub`      | `subject`     | `sub`   | `anonymous` when empty                                           |
| `aud`      | `audience`    | `aud`   | A string or an array of strings over HTTP, left out when not set |
| `ttl`      | `ttl_seconds` | `exp`   | A Go duration such as `30s` over HTTP                            |
| `claims`   | `claims`      | by name | Any JSON values over HTTP, strings over gRPC                     |
|            |               | `iss`   | The value of `--jwt-issuer`                                      |
|            |               | `iat`   | The time of issue                                                |

The lifetime is between one second and `--jwt-max-ttl`. When not set it is one minute, or `--jwt-max-ttl` when that
is shorter. A token issued with `"ttl":"1s"` is rejected about six seconds later, which gives an expired token for
negative tests.

The extra claims cannot use a registered name (`iss`, `sub`, `aud`, `exp`, `nbf`, `iat`, `jti`), in any letter case.
A lifetime out of range, an empty string as audience, and a claim with no name or a reserved one get `400`,
and `InvalidArgument` over gRPC. Over HTTP an unparsable `ttl` and an unknown JSON field get `400` too.

## Validating tokens

`GET /token/validate` reads the token from the `Authorization: Bearer` header and returns its claims:

```bash
curl -s -H "Authorization: Bearer $JWT" localhost:9898/token/validate | jq -c .
```

```json
{"sub":"alice","iss":"podinfo","aud":["backend"],"issued_at":"2026-11-28T21:25:23+02:00","expires_at":"2026-11-28T21:25:53+02:00","claims":{"groups":["dev","ops"],"role":"admin"}}
```

A token is valid when:

- it is signed with an accepted key and the algorithm of that key
- its `iss` is the value of `--jwt-issuer`
- it has an `exp` that has not passed
- its `iat` and `nbf`, when present, are not in the future

The dates are checked with five seconds of leeway for clock skew.

The caller can require an audience and claims. Over HTTP the `aud` and `claim` parameters can be repeated,
and a claim is written as `name:value`:

```bash
curl -s -H "Authorization: Bearer $JWT" 'localhost:9898/token/validate?aud=backend&claim=role:admin&claim=groups:ops'
```

Over gRPC the token is in the `authorization` metadata, and the request has one `audience` and a map of `claims`:

```bash
grpcurl -plaintext -H "authorization: Bearer $JWT" -d '{"audience":"backend","claims":{"role":"admin"}}' \
  localhost:9999 token.v1.TokenService/TokenValidate
```

A claim can be `iss`, `sub`, `aud`, `jti` or an extra claim. A value that is not a string is compared by its JSON text,
so `claim=level:3` matches the number `3` and `claim=level:1.5` does not match `1.50`.
An array matches when one of its elements does.

With `--jwt-audience`, every token must have that audience, whatever the caller asks for.

| Case                                                                                                         | HTTP                                  | gRPC                 |
|--------------------------------------------------------------------------------------------------------------|---------------------------------------|----------------------|
| A required claim without a name, or over HTTP not in the `name:value` form                                   | `400`                                 | `InvalidArgument`    |
| No token, or a malformed, expired or wrongly signed one, or one of another issuer                            | `401` with `WWW-Authenticate: Bearer` | `Unauthenticated`    |
| A valid token without the audience of `--jwt-audience`, or without an audience or claim the request requires | `403`                                 | `PermissionDenied`   |
| A valid token                                                                                                | `200` with the claims                 | `OK` with the claims |

The `400` is returned before the token is read.

## Signing keys

| Key                                             | Set with                                                      | Algorithm | `kid`               | JWKS           |
|-------------------------------------------------|---------------------------------------------------------------|-----------|---------------------|----------------|
| Built-in HMAC                                   | nothing                                                       | HS256     | none                | empty          |
| HMAC, 32 bytes or more                          | `PODINFO_JWT_SECRET`, or `--jwt-key-file` without a PEM block | HS256     | none                | empty          |
| RSA, 2048 bits or more, PEM in PKCS#8 or PKCS#1 | `--jwt-key-file`                                              | RS256     | RFC 7638 thumbprint | the public key |
| EC P-256, PEM in PKCS#8 or SEC1                 | `--jwt-key-file`                                              | ES256     | RFC 7638 thumbprint | the public key |

The built-in key is in the source code, its tokens prove nothing. A key file or a secret that holds the bytes of the
built-in key counts as the built-in key.

An HMAC key file is used byte for byte, including a trailing newline. An `EC PARAMETERS` block before an EC key is accepted.
With `--jwt-key-file`, `PODINFO_JWT_SECRET` is ignored.

Rejected: an HMAC key under 32 bytes, an RSA key under 2048 bits, another curve or key type such as P-384 or Ed25519,
an encrypted PEM key, a certificate or anything but white space around the PEM key, and an empty or missing file.
Podinfo does not start with a rejected key. When the file is rewritten with one, podinfo logs an error and keeps
the current key.

Create an EC key with `openssl` and restart podinfo with it:

```bash
openssl ecparam -name prime256v1 -genkey -noout -out jwt-key
```

```bash
podinfo --grpc-port=9999 --jwt-key-file=jwt-key
```

For an RSA key, use `openssl genrsa -out jwt-key 2048`.

The mode, the algorithm and the `kid` are logged at startup and on every reload.
The tokens of an RSA or EC key carry the `kid` in the header:

```json
{"alg":"ES256","kid":"7zzVjUVnC_TXdTyDPVvjOcjwJ5sSkeJklzhxNHjREXE","typ":"JWT"}
```

A token with a `kid` is checked only against the key with that id, a token without one against every accepted key
of its algorithm. An HMAC token with a non-empty `kid` is rejected.

`GET /.well-known/jwks.json` returns the public keys, with `Cache-Control: max-age=60`:

```bash
curl -s localhost:9898/.well-known/jwks.json
```

```json
{
  "keys": [
    {
      "kty": "EC",
      "use": "sig",
      "alg": "ES256",
      "kid": "7zzVjUVnC_TXdTyDPVvjOcjwJ5sSkeJklzhxNHjREXE",
      "crv": "P-256",
      "x": "xzg0D7AGtde-R3aTqIneE4aBWUR0MnCvBCwY-oZD4NA",
      "y": "M5BGpRsmv9r-ecBohLyqyMwr17mPRSC_t4vrfGSWxd0"
    }
  ]
}
```

An RSA key has `"kty": "RSA"`, `"alg": "RS256"` and the `n` and `e` members instead of `crv`, `x` and `y`.

On Kubernetes the key comes from a Secret, so that all the replicas sign with the same one:

```bash
kubectl -n demo create secret generic podinfo-jwt --from-file=jwt-key
```

| Helm chart       | Timoni module             | Sets                                                        |
|------------------|---------------------------|-------------------------------------------------------------|
| `jwt.secretName` | `jwt.existingSecret.name` | The Secret, mounted at `/data/jwt`                          |
| `jwt.key`        | `jwt.key`                 | The Secret key given to `--jwt-key-file`, default `jwt-key` |

A `kubernetes.io/tls` Secret, such as one issued by cert-manager, works with `jwt.key` set to `tls.key`.

## Rotation

The key file is reloaded when it changes, so a mounted Secret is rotated without a restart, from one kind of key
to the other too. New tokens are signed with the new key at once. The replaced key is accepted, and stays in the JWKS,
for one more minute, whatever the lifetime of its tokens.

The replicas of a Deployment see a changed Secret at different moments. Until all of them have reloaded,
a token signed with the new key gets `401` from a replica that still has the old one.

External validators cache the JWKS and reject the tokens signed with a new key until they fetch it again.

## Validating the tokens of another issuer

With `--jwt-jwks-url`, podinfo also accepts the tokens signed by a key of that JWKS, such as the
`/.well-known/jwks.json` of another podinfo:

```bash
podinfo --jwt-jwks-url=http://frontend:9898/.well-known/jwks.json --jwt-audience=backend
```

A token is checked against podinfo's own keys first, then against the remote ones, under the same rules.
The `iss` must still be the value of `--jwt-issuer`, so the two sides need the same issuer.

With a JWKS URL the built-in key verifies nothing. A podinfo without a key of its own then accepts the tokens of
the remote issuer only: it still issues tokens, and `/token/validate` rejects them with `401`.
A podinfo with its own key accepts both its tokens and the remote ones. The remote keys are not added to its
`/.well-known/jwks.json`.

The set is fetched:

- at startup, in the background
- every ten seconds until it has loaded once
- then every `--jwt-jwks-refresh`
- when a token names a `kid` that is not in the set, at most once in ten seconds

When the URL cannot be reached, podinfo starts, logs a warning and answers the tokens of the remote issuer with `401`
until a fetch succeeds. A failed fetch keeps the keys of the last good one.

The request with the unknown `kid` waits up to three seconds for the fetch. It does not wait when the last fetch
failed or 64 requests are already waiting. A token without a `kid` starts no fetch, so a new remote key validates it
only after the next refresh.

A key the issuer has replaced is kept until the next fetch after it left the JWKS, up to `--jwt-jwks-refresh` later.

Of the remote set, the RSA keys of 2048 to 8192 bits and the EC P-256 keys are used, when:

- `use` is absent or `sig`
- `key_ops` is absent or has `verify`
- `alg` is absent or `RS256` for an RSA key, `ES256` for an EC key

The fetch is a plain `GET` with a ten second timeout. Redirects are not followed, and there is no option for a custom CA
or for request headers, so an endpoint that needs them, such as the JWKS of a Kubernetes API server, cannot be used.
A response over 1 MiB or with more than 100 keys is refused.

## Frontend and backend demo

The frontend signs with an EC key from a Secret. The backend has no key of its own, validates through the JWKS URL
of the frontend and requires the `backend` audience:

```bash
kubectl create namespace demo

openssl ecparam -name prime256v1 -genkey -noout | kubectl -n demo create secret generic podinfo-jwt \
--from-file=jwt-key=/dev/stdin

helm upgrade --install --wait frontend --namespace demo \
--set jwt.secretName=podinfo-jwt \
oci://ghcr.io/stefanprodan/charts/podinfo

helm upgrade --install --wait backend --namespace demo \
--set jwt.jwksURL=http://frontend-podinfo:9898/.well-known/jwks.json \
--set jwt.audience=backend \
oci://ghcr.io/stefanprodan/charts/podinfo
```

Issue tokens on one release and validate them on the other:

```bash
token() {
  kubectl -n demo exec "deploy/$1" -- curl -s -H 'Content-Type: application/json' -d "$2" localhost:9898/token | jq -r .token
}
status() {
  kubectl -n demo exec "deploy/$1" -- curl -s -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer $2" localhost:9898/token/validate
}

status backend-podinfo "$(token frontend-podinfo '{"sub":"alice","aud":"backend"}')" # 200
status backend-podinfo "$(token frontend-podinfo '{"sub":"alice"}')"                  # 403, jwt.audience requires backend
status backend-podinfo "$(token backend-podinfo '{"sub":"alice","aud":"backend"}')"  # 401, signed with the built-in key
```

With Timoni, the same pair is in [timoni/bundles/test.podinfo.cue](../timoni/bundles/test.podinfo.cue).
The Service of the module listens on port 80, so the JWKS URL has no port.

## Istio

Tested with Istio 1.30.8 on Kind (Kubernetes v1.37.0): the two Helm releases of the
[demo](#frontend-and-backend-demo) in the namespace `demo`, labelled `istio-injection=enabled`.

The `RequestAuthentication` makes the sidecar of the backend validate the tokens with the JWKS of the frontend.
The `AuthorizationPolicy` allows the requests that have a token of the issuer `podinfo` with the claim `role: admin`:

```yaml
apiVersion: security.istio.io/v1
kind: RequestAuthentication
metadata:
  name: backend-jwt
  namespace: demo
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: backend-podinfo
  jwtRules:
    - issuer: podinfo
      jwksUri: http://frontend-podinfo.demo.svc.cluster.local:9898/.well-known/jwks.json
      audiences:
        - backend
      forwardOriginalToken: true
---
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: backend-jwt
  namespace: demo
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: backend-podinfo
  action: ALLOW
  rules:
    - from:
        - source:
            requestPrincipals:
              - podinfo/*
      when:
        - key: request.auth.claims[role]
          values:
            - admin
```

A client pod in the mesh got tokens from `POST frontend-podinfo:9898/token`, with a body such as
`{"sub":"alice","aud":"backend","claims":{"role":"admin"}}`, and called `backend-podinfo:9898/api/info`:

| Request                                                             | Answer                | From    |
|---------------------------------------------------------------------|-----------------------|---------|
| Token with `aud: backend` and `role: admin`                         | `200`                 | podinfo |
| No token                                                            | `403`                 | Envoy   |
| Malformed token                                                     | `401`                 | Envoy   |
| Token with `role: viewer`                                           | `403`                 | Envoy   |
| Token without the `backend` audience                                | `403`                 | Envoy   |
| Token expired 8 seconds ago                                         | `200`                 | podinfo |
| Token expired 68 seconds ago                                        | `401`                 | Envoy   |
| podinfo `/token/validate`, token expired 8 seconds ago              | `401`                 | podinfo |
| Backend `/token/validate?claim=role:admin` with the forwarded token | `200` with the claims | podinfo |

Envoy allows 60 seconds of clock skew, podinfo five.

Not tested, from the Istio documentation: istiod fetches the JWKS and caches it, so after a key rotation the sidecars
reject the tokens signed with the new key until the cache is refreshed.

## Settings

| Setting              | Default   | Helm chart and Timoni module                | Description                                                                           |
|----------------------|-----------|---------------------------------------------|---------------------------------------------------------------------------------------|
| `--jwt-key-file`     | unset     | `jwt.secretName`, `jwt.existingSecret.name` | File with the signing key, an HMAC key or a PEM private key, reloaded when it changes |
| `PODINFO_JWT_SECRET` | unset     |                                             | HMAC key of 32 bytes or more, ignored with `--jwt-key-file`                           |
| `--jwt-issuer`       | `podinfo` | `jwt.issuer`                                | `iss` of the issued tokens, required of the validated ones, must not be empty         |
| `--jwt-max-ttl`      | `1h`      | `jwt.maxTTL`                                | Longest lifetime a token can be requested with, at least `1s`                         |
| `--jwt-audience`     | unset     | `jwt.audience`                              | Audience every validated token must have                                              |
| `--jwt-jwks-url`     | unset     | `jwt.jwksURL`                               | `http` or `https` URL of the JWKS of another issuer, whose tokens are also accepted   |
| `--jwt-jwks-refresh` | `5m`      |                                             | Interval between two fetches of the JWKS URL, at least `10s`                          |
