#!/usr/bin/env bash
# Deploys a TLS-intercepting reverse proxy (mitmproxy) for the custom-CA e2e tests. Test pods
# resolve keepersecurity.com to it with hostAliases, which also apply to the injected containers,
# so the sidecar sees what it would behind Zscaler and similar proxies. Writes the proxy's CA
# certificate to $CA_OUT and prints the Service IP.
#   CONTEXT  kube context (default kind-keeper-e2e)
#   CA_OUT   where to write the CA certificate (default ./mitm-ca.crt)
set -euo pipefail
CONTEXT=${CONTEXT:-kind-keeper-e2e}
CA_OUT=${CA_OUT:-$PWD/mitm-ca.crt}
IMAGE=${MITM_IMAGE:-mitmproxy/mitmproxy:12}
K=(kubectl --context "$CONTEXT")
TMP=$(mktemp -d); trap 'rm -rf "$TMP"' EXIT

openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/CN=keeper-injector-e2e-mitm" \
  -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" \
  -keyout "$TMP/ca.key" -out "$TMP/ca.crt" 2>/dev/null
cat "$TMP/ca.key" "$TMP/ca.crt" > "$TMP/mitmproxy-ca.pem"
cp "$TMP/ca.crt" "$CA_OUT"

"${K[@]}" create namespace mitm --dry-run=client -o yaml | "${K[@]}" apply -f - >/dev/null
"${K[@]}" -n mitm create secret generic mitm-ca --from-file=mitmproxy-ca.pem="$TMP/mitmproxy-ca.pem" \
  --dry-run=client -o yaml | "${K[@]}" apply -f - >/dev/null
cat <<YAML | "${K[@]}" apply -f - >/dev/null
apiVersion: apps/v1
kind: Deployment
metadata: {name: mitm, namespace: mitm}
spec:
  replicas: 1
  selector: {matchLabels: {app: mitm}}
  template:
    metadata: {labels: {app: mitm}}
    spec:
      containers:
      - name: mitm
        image: $IMAGE
        imagePullPolicy: IfNotPresent
        command: ["sh", "-c", "mkdir -p /tmp/conf && cp /ca/mitmproxy-ca.pem /tmp/conf/ && exec mitmdump --set confdir=/tmp/conf --mode reverse:https://keepersecurity.com@8443 --set ssl_insecure=true --set keep_host_header=true"]
        volumeMounts: [{name: ca, mountPath: /ca, readOnly: true}]
        ports: [{containerPort: 8443}]
      volumes: [{name: ca, secret: {secretName: mitm-ca}}]
---
apiVersion: v1
kind: Service
metadata: {name: mitm, namespace: mitm}
spec: {selector: {app: mitm}, ports: [{port: 443, targetPort: 8443}]}
YAML
"${K[@]}" -n mitm rollout status deployment/mitm --timeout=180s >/dev/null
"${K[@]}" -n mitm get service mitm -o jsonpath='{.spec.clusterIP}'
