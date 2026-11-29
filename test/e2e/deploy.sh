#!/usr/bin/env bash
# Deploys deploy/install.yaml with locally built images for the e2e suite.
# Only cert-manager is replaced (by a self-signed certificate); the rest of the manifest is used as-is.
#   CONTEXT  kube context (default kind-keeper-e2e)
#   TAG      image tag of keeper/injector-webhook and keeper/injector-sidecar (default e2e)
set -euo pipefail
CONTEXT=${CONTEXT:-kind-keeper-e2e}
TAG=${TAG:-e2e}
NS=keeper-security
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
K=(kubectl --context "$CONTEXT")
TMP=$(mktemp -d); trap 'rm -rf "$TMP"' EXIT

python3 - "$ROOT/deploy/install.yaml" "$TAG" > "$TMP/manifest.yaml" <<'PY'
import re, sys
text, tag = open(sys.argv[1]).read(), sys.argv[2]
docs = [d for d in re.split(r'^---\s*$', text, flags=re.M) if d.strip() and 'cert-manager.io/v1' not in d]
out = '\n---\n'.join(docs)
out = re.sub(r'^\s*cert-manager\.io/inject-ca-from:.*\n', '', out, flags=re.M)
out = re.sub(r'(keeper/injector-(?:webhook|sidecar)):[\w.-]+', r'\1:' + tag, out)
print(out)
PY

SVC=keeper-injector-webhook
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/CN=keeper-injector-e2e-ca" \
  -keyout "$TMP/ca.key" -out "$TMP/ca.crt" 2>/dev/null
openssl req -newkey rsa:2048 -nodes -subj "/CN=$SVC.$NS.svc" -keyout "$TMP/tls.key" -out "$TMP/tls.csr" 2>/dev/null
printf 'subjectAltName=DNS:%s,DNS:%s.%s,DNS:%s.%s.svc,DNS:%s.%s.svc.cluster.local\n' $SVC $SVC $NS $SVC $NS $SVC $NS > "$TMP/ext.cnf"
openssl x509 -req -days 2 -in "$TMP/tls.csr" -CA "$TMP/ca.crt" -CAkey "$TMP/ca.key" -CAcreateserial \
  -extfile "$TMP/ext.cnf" -out "$TMP/tls.crt" 2>/dev/null

"${K[@]}" apply -f "$TMP/manifest.yaml" >/dev/null
"${K[@]}" -n $NS create secret generic keeper-injector-tls --type=kubernetes.io/tls \
  --from-file=tls.crt="$TMP/tls.crt" --from-file=tls.key="$TMP/tls.key" --from-file=ca.crt="$TMP/ca.crt" \
  --dry-run=client -o yaml | "${K[@]}" apply -f - >/dev/null
CA_BUNDLE=$(base64 < "$TMP/ca.crt" | tr -d '\n')
"${K[@]}" patch mutatingwebhookconfiguration keeper-injector --type=json \
  -p "[{\"op\":\"add\",\"path\":\"/webhooks/0/clientConfig/caBundle\",\"value\":\"$CA_BUNDLE\"}]" >/dev/null
"${K[@]}" -n $NS rollout restart deployment/keeper-injector >/dev/null
"${K[@]}" -n $NS rollout status deployment/keeper-injector --timeout=180s
