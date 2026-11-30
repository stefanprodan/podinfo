#! /usr/bin/env sh

set -e

CERT_MANAGER_CHART_VERSION="${CERT_MANAGER_CHART_VERSION:-v1.21.3}"
VALKEY_CHART_VERSION="${VALKEY_CHART_VERSION:-1.0.0}"

docker build --tag test/podinfo --build-arg "REVISION=0.0.0-$(git rev-list -1 HEAD)" .

kind load docker-image test/podinfo:latest

helm upgrade --install --wait cert-manager oci://quay.io/jetstack/charts/cert-manager \
    --version "${CERT_MANAGER_CHART_VERSION}" \
    --set crds.enabled=true \
    --namespace=cert-manager \
    --create-namespace

cat << 'EOF' | kubectl apply --server-side -f -
apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata:
  name: self-signed
spec:
  selfSigned: {}
EOF

openssl ecparam -name prime256v1 -genkey -noout | kubectl create secret generic podinfo-jwt \
    --from-file=jwt-key=/dev/stdin \
    --namespace=default \
    --dry-run=client -o yaml | kubectl apply --server-side -f -

helm upgrade --install --wait podinfo ./charts/podinfo \
    --set image.repository=test/podinfo \
    --set image.tag=latest \
    --set tls.enabled=true \
    --set certificate.create=true \
    --set hpa.enabled=true \
    --set hpa.cpu=95 \
    --set replicaCount=2 \
    --set hooks.postInstall.job.enabled=true \
    --set hooks.postInstall.job.sleepSeconds=1 \
    --set dataVolume.emptyDir.sizeLimit=64Mi \
    --set redis.enabled=true \
    --set redis.tls.enabled=true \
    --set redis.dataVolume.emptyDir.sizeLimit=64Mi \
    --set jwt.secretName=podinfo-jwt \
    --namespace=default

helm test podinfo --logs

kubectl exec deploy/podinfo --namespace=default -- curl -sSf http://localhost:9898/api/info | grep '"node": "[^"]'

kubectl exec deploy/podinfo --namespace=default -- curl -sSf http://localhost:9898/.well-known/jwks.json | grep '"crv": "P-256"'

helm upgrade --install --wait valkey valkey \
    --repo https://valkey.io/valkey-helm/ \
    --version "${VALKEY_CHART_VERSION}" \
    --namespace=default

helm upgrade --install --wait podinfo-valkey ./charts/podinfo \
    --set image.repository=test/podinfo \
    --set image.tag=latest \
    --set cache=valkey://valkey:6379 \
    --set jwt.jwksURL=http://podinfo:9898/.well-known/jwks.json \
    --set jwt.audience=backend \
    --namespace=default

helm test podinfo-valkey --logs

# jwt_token prints a token issued by the deployment $1 for the JSON request
# $2, and fails when the deployment issues none.
jwt_token() {
    issued="$(kubectl exec "deploy/$1" --namespace=default -- \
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
    kubectl exec "deploy/$1" --namespace=default -- \
        curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $2" http://localhost:9898/token/validate
}

# jwt_validate prints the response of the deployment $1 to the token $2, the
# body followed by the HTTP status on a line of its own.
jwt_validate() {
    kubectl exec "deploy/$1" --namespace=default -- \
        curl -sS -w '\n%{http_code}' -H "Authorization: Bearer $2" http://localhost:9898/token/validate
}

# podinfo-valkey fetches the JWKS of podinfo in the background and again, ten
# seconds later at the earliest, for a key ID it does not have.
attempts=0
while true; do
    token="$(jwt_token podinfo '{"sub":"e2e","aud":"backend"}')"
    response="$(jwt_validate podinfo-valkey "${token}" || true)"
    if [ "$(printf '%s\n' "${response}" | tail -n 1)" = "200" ]; then
        break
    fi
    attempts=$((attempts + 1))
    if [ "${attempts}" -ge 10 ]; then
        echo "podinfo-valkey rejected a token issued by podinfo, its last response was:" >&2
        printf '%s\n' "${response}" >&2
        exit 1
    fi
    sleep 3
done

token="$(jwt_token podinfo '{"sub":"e2e"}')"
status="$(jwt_status podinfo-valkey "${token}")"
if [ "${status}" != "403" ]; then
    echo "podinfo-valkey returned ${status} for a token without its audience, want 403" >&2
    exit 1
fi

token="$(jwt_token podinfo-valkey '{"sub":"e2e","aud":"backend"}')"
status="$(jwt_status podinfo "${token}")"
if [ "${status}" != "401" ]; then
    echo "podinfo returned ${status} for a token signed with the demo key, want 401" >&2
    exit 1
fi

status="$(jwt_status podinfo-valkey "${token}")"
if [ "${status}" != "401" ]; then
    echo "podinfo-valkey returned ${status} for its own token signed with the demo key, want 401" >&2
    exit 1
fi
