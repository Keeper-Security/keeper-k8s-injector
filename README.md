# Keeper Kubernetes Secrets Injector

[![License](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Kubernetes](https://img.shields.io/badge/Kubernetes-1.25+-blue.svg)](https://kubernetes.io/)
[![Go Version](https://img.shields.io/badge/Go-1.27+-00ADD8.svg)](https://go.dev/)
[![Artifact Hub](https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/keeper-security)](https://artifacthub.io/packages/helm/keeper-security/keeper-injector)

Automatically inject secrets from [Keeper Secrets Manager](https://www.keepersecurity.com/secrets-manager.html) into your Kubernetes pods at runtime.

## Features

- **Multiple injection modes** - Files (tmpfs), environment variables, or Kubernetes Secrets
- **Pod-scoped lifetime** - Secrets removed when pod terminates (default mode)
- **Automatic sync from Keeper** - Sidecar detects changes in Keeper and updates pods without restarts
- **Simple configuration** - Just two annotations to get started
- **Title-based lookup** - Reference secrets by name, not UIDs
- **Keeper Notation** - Use `keeper://UID/field/password` for precise extraction (via the per-secret `keeper.security/secret-<name>` annotation or a `notation:` field in `keeper.security/config`; the singular `keeper.security/secret` treats its value as a literal record title)
- **File Attachments** - Download files from Keeper records
- **Folder Support** - Fetch all secrets from a Keeper folder
- **Production-ready** - HA, metrics, leader election

## Installation

### Option 1: Helm (OCI Registry) - Recommended

```bash
# Works for both new installation and upgrades
helm upgrade --install keeper-injector oci://registry-1.docker.io/keeper/keeper-injector \
  --namespace keeper-security \
  --create-namespace
```

### Option 2: Helm (Repository)

```bash
helm repo add keeper https://keeper-security.github.io/helm-charts
helm repo update
helm upgrade --install keeper-injector keeper/keeper-injector \
  --namespace keeper-security \
  --create-namespace
```

### Option 3: kubectl (Direct YAML)

```bash
kubectl apply -f https://github.com/Keeper-Security/keeper-k8s-injector/releases/latest/download/install.yaml
```

## Quick Start

### 1. Create KSM Auth Secret

**Option 1: Base64 Config (Recommended)**

From Keeper: Vault → Secrets Manager → Select Application → Devices → Add Device → Base64

```bash
kubectl create secret generic keeper-auth \
  --from-literal=config='<paste-base64-config-here>' \
  --namespace default
```

**Option 2: Config File**

```bash
kubectl create secret generic keeper-auth \
  --from-file=config=ksm-config.json \
  --namespace default
```

### 2. Create a Test Pod

**⚠️ Important**: Replace `"YOUR-SECRET-TITLE"` with an actual secret title from your Keeper Secrets Manager application.

**Create test pod:**
```bash
cat > test-pod.yaml <<'EOF'
apiVersion: v1
kind: Pod
metadata:
  name: test-secrets
  annotations:
    keeper.security/inject: "true"
    keeper.security/ksm-config: "keeper-auth"
    keeper.security/secret: "YOUR-SECRET-TITLE"
spec:
  containers:
    - name: busybox
      image: busybox:latest
      command: ["sleep", "3600"]
EOF
```

**Deploy and verify:**
```bash
kubectl apply -f test-pod.yaml
# pod/test-secrets created

kubectl wait --for=condition=Ready pod/test-secrets --timeout=60s
# pod/test-secrets condition met

kubectl exec test-secrets -- cat /keeper/secrets/YOUR-SECRET-TITLE.json
# {
#   "login": "admin",
#   "password": "my-secure-password-123",
#   "hostname": "db.example.com"
# }

kubectl delete pod test-secrets
```

## Federated (OIDC) authentication

With `keeper.security/auth-method: "oidc"`, the init and sidecar containers authenticate to Keeper as a federated client with the pod's own ServiceAccount token instead of a key pair. The KSM config in the Secret holds no private key, and Keeper accepts a request only when the token was issued by your cluster for the ServiceAccount bound to the client. The token is sent with each request, encrypted; there is no token exchange.

### 1. Create a federated client with Keeper Commander

Find your cluster's OIDC issuer:

```bash
kubectl get --raw /.well-known/openid-configuration | jq -r .issuer
# https://oidc.eks.us-west-2.amazonaws.com/id/EXAMPLE
```

Add a client bound to that issuer and to the ServiceAccount the pod runs as:

```bash
keeper secrets-manager client add --app "My KSM App" --federated \
  --oidc-issuer "https://oidc.eks.us-west-2.amazonaws.com/id/EXAMPLE" \
  --oidc-subject "system:serviceaccount:default:my-app" \
  --config-init b64
```

Commander writes the federated config to `federated-ksm-config.b64` and prints the token audience (`https://<Keeper host>`).

### 2. Store the config in a Secret

```bash
kubectl create secret generic keeper-federated \
  --from-file=config=federated-ksm-config.b64 \
  --namespace default
```

### 3. Annotate the pod

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: my-app
  annotations:
    keeper.security/inject: "true"
    keeper.security/auth-method: "oidc"
    keeper.security/ksm-config: "keeper-federated"
    keeper.security/secret: "YOUR-SECRET-TITLE"
    # Optional. Must be https://<the hostname in the federated config>.
    keeper.security/oidc-audience: "https://keepersecurity.com"
    # Optional. Token lifetime in seconds (default 3600, minimum 600).
    keeper.security/oidc-token-expiration: "3600"
spec:
  serviceAccountName: my-app
  containers:
    - name: app
      image: busybox:latest
      command: ["sleep", "3600"]
```

The webhook adds a projected ServiceAccount token volume (`keeper-oidc-token`) with that audience and lifetime, mounts it read-only at `/var/run/secrets/keeper.security/oidc` in the init and sidecar containers only, and sets `KSM_OIDC_TOKEN_FILE` to the token file. The kubelet rotates the token in place and the sidecar reads it before every request. No extra RBAC is needed.

| Annotation | Default | Description |
|------------|---------|-------------|
| `keeper.security/oidc-audience` | `https://keepersecurity.com` | Token audience. Must be `https://` plus the `hostname` in the federated config, for example `https://keepersecurity.eu`. Keeper rejects any other audience |
| `keeper.security/oidc-token-expiration` | `3600` | Token lifetime in seconds. Kubernetes requires at least `600` |

### Requirements and limits

- Keeper must reach the cluster's OIDC issuer and its JWKS over public HTTPS. EKS and GKE publish them by default. AKS needs its OIDC issuer enabled (`az aks update --enable-oidc-issuer ...`). kind, k3s and other private clusters need their discovery document and JWKS published at a public HTTPS URL that matches the issuer.
- The subject is matched exactly, with no wildcards: one federated client per ServiceAccount (`system:serviceaccount:<namespace>:<serviceaccount>`).
- File injection only. Env-var injection (`inject-env-vars`) and K8s Secret injection (`inject-as-k8s-secret`) fetch in the webhook at admission, before the pod's token exists, so the webhook rejects them with `auth-method: oidc`.

### Troubleshooting

The sidecar logs `Keeper rejected the federated (OIDC) request` with the server's message and advice. The token is never logged.

| Server message | Cause |
|----------------|-------|
| `Token is invalid` | The audience is not `https://<Keeper host>`, or the client's issuer or subject does not match the token. Check that the subject is exactly `system:serviceaccount:<namespace>:<serviceaccount>` for the pod |
| `Unable to verify token` | Keeper could not fetch the issuer's discovery document or JWKS over public HTTPS |
| `Federated authentication is not available` | The Keeper environment does not have federated authentication enabled |

See [examples/15-oidc-auth](examples/15-oidc-auth/) for a complete manifest.

## Examples

Try these working examples to see the injector in action:

| Example | Description | Time |
|---------|-------------|------|
| [Hello Secrets](examples/01-hello-secrets/) | Web page displaying secret values | 5 min |
| [PostgreSQL](examples/02-database-postgres/) | Real database credential injection | 10 min |
| [Rotation Dashboard](examples/06-rotation-dashboard/) | Live secret rotation visualization | 5 min |

### Try It Now

```bash
# Clone the repo
git clone https://github.com/Keeper-Security/keeper-k8s-injector.git
cd keeper-k8s-injector

# Run the hello-secrets example
kubectl apply -f examples/01-hello-secrets/
kubectl port-forward svc/hello-secrets 8080:80

# Open http://localhost:8080
```

## Documentation

**[📖 View Full Documentation](docs/INDEX.md)** - Complete guide with tutorials and reference

**Quick Links**:
- [Installation Guide](docs/installation.md) - Get started in 5 minutes
- [Configuration Reference](docs/configuration.md) - All annotations and settings
- [Examples](examples/) - 15 working examples
- [Troubleshooting](docs/troubleshooting.md) - Common issues

## Annotation Examples

### Multiple Secrets

```yaml
keeper.security/secrets: "database-creds, api-keys, tls-cert"
```

### Custom Paths

```yaml
keeper.security/secret-db: "/keeper/secrets/database.json"
keeper.security/secret-api: "/keeper/secrets/api.json"
```

### With Rotation

The sidecar refreshes secret files in place on the configured interval. The optional
`keeper.security/signal` annotation is **not yet implemented (planned)** — it is accepted but
currently a no-op (no signal is delivered to the app container on refresh), so have your app
re-read the secret files to pick up changes.

```yaml
keeper.security/refresh-interval: "5m"
keeper.security/signal: "SIGHUP"   # planned; currently a no-op
```

### Keeper Notation (Specific Fields)

```yaml
keeper.security/secret-password: "keeper://QabbPIdM8Unw4hwVM-F8VQ/field/password:/keeper/secrets/db-pass"
```

### File Attachments

```yaml
keeper.security/file-cert: "Database Credentials:cert.pem:/keeper/secrets/certs/server.pem"
```

Keeper notation also works for file attachments:

```yaml
keeper.security/file-cert: "keeper://Database Credentials/file/cert.pem:/keeper/secrets/certs/server.pem"
```

## Comparison with External Secrets Operator (ESO)

| Feature | Keeper Injector | External Secrets Operator |
|---------|-----------------|---------------------------|
| Creates K8s Secrets | Optional | Yes (always) |
| Secret storage | Pod tmpfs (default) | etcd |
| Secrets in etcd backups | Optional | Yes |
| Configuration | Annotations | CRDs |
| Sync from Keeper | Sidecar polling | Controller polling |
| Pod isolation | Yes (default) | Shared secrets |

**Use Keeper Injector when:** Security is paramount, you need secrets out of etcd, or require per-pod isolation.

**Use ESO when:** You need all secrets as K8s Secret objects, or prefer CRD-based GitOps workflows.

## Docker Images

| Image | Description |
|-------|-------------|
| `keeper/injector-webhook` | Mutating admission webhook |
| `keeper/injector-sidecar` | Sidecar container for secret fetching |

Images are available on [Docker Hub](https://hub.docker.com/u/keeper) with multi-arch support (amd64, arm64).

## Requirements

- Kubernetes 1.21+ (tested with 1.21-1.34)
- Keeper Secrets Manager application

TLS certificates are auto-generated. [cert-manager](https://cert-manager.io/) is optional.

## Links

- [Helm Charts](https://github.com/Keeper-Security/helm-charts)
- [ArtifactHub](https://artifacthub.io/packages/helm/keeper-security/keeper-injector)
- [Docker Hub - Webhook](https://hub.docker.com/r/keeper/injector-webhook)
- [Docker Hub - Sidecar](https://hub.docker.com/r/keeper/injector-sidecar)
- [Keeper Secrets Manager](https://docs.keeper.io/secrets-manager/)

## Contributing

Contributions are welcome! Please open an issue or pull request.

## License

MIT License - see [LICENSE](LICENSE) for details.

## Support

- [GitHub Issues](https://github.com/Keeper-Security/keeper-k8s-injector/issues)
- [Keeper Support](https://www.keepersecurity.com/support.html)
