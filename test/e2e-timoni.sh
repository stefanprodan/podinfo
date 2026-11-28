#! /usr/bin/env sh

# Checks the JWT values of the instances applied from
# timoni/bundles/test.podinfo.cue: the frontend signs with the key of the
# podinfo-jwt Secret, the backend validates with the JWKS of the frontend.

set -e

NAMESPACE="${NAMESPACE:-podinfo}"

# jwt_token prints a token issued by the deployment $1 for the JSON request
# $2, and fails when the deployment issues none.
jwt_token() {
    issued="$(kubectl exec "deploy/$1" --namespace="${NAMESPACE}" -- \
        curl -sSf -H 'Content-Type: application/json' -d "$2" http://localhost:9898/token)" || return 1
    issued="$(printf '%s\n' "${issued}" | sed -n 's/.*"token": *"\([^"]*\)".*/\1/p')"
    if [ -z "${issued}" ]; then
        echo "$1 issued no token" >&2
        return 1
    fi
    printf '%s\n' "${issued}"
}

# jwt_status prints the HTTP status the deployment $1 gives the token $2.
jwt_status() {
    kubectl exec "deploy/$1" --namespace="${NAMESPACE}" -- \
        curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $2" http://localhost:9898/token/validate
}

# jwt_validate prints the response of the deployment $1 to the token $2, the
# body followed by the HTTP status on a line of its own.
jwt_validate() {
    kubectl exec "deploy/$1" --namespace="${NAMESPACE}" -- \
        curl -sS -w '\n%{http_code}' -H "Authorization: Bearer $2" http://localhost:9898/token/validate
}

if ! kubectl exec deploy/frontend --namespace="${NAMESPACE}" -- \
    curl -sSf http://localhost:9898/.well-known/jwks.json | grep -q '"crv": "P-256"'; then
    echo "frontend does not publish an EC P-256 key in its JWKS" >&2
    exit 1
fi

# The backend is applied before the frontend: it fetches the JWKS every ten
# seconds until the frontend serves it.
attempts=0
while true; do
    token="$(jwt_token frontend '{"sub":"e2e","aud":"backend"}')"
    response="$(jwt_validate backend "${token}" || true)"
    if [ "$(printf '%s\n' "${response}" | tail -n 1)" = "200" ]; then
        break
    fi
    attempts=$((attempts + 1))
    if [ "${attempts}" -ge 10 ]; then
        echo "backend rejected a token issued by frontend, its last response was:" >&2
        printf '%s\n' "${response}" >&2
        exit 1
    fi
    sleep 3
done

token="$(jwt_token frontend '{"sub":"e2e"}')"
status="$(jwt_status backend "${token}")"
if [ "${status}" != "403" ]; then
    echo "backend returned ${status} for a token without its audience, want 403" >&2
    exit 1
fi

token="$(jwt_token backend '{"sub":"e2e","aud":"backend"}')"
status="$(jwt_status backend "${token}")"
if [ "${status}" != "401" ]; then
    echo "backend returned ${status} for its own token signed with the built-in key, want 401" >&2
    exit 1
fi
