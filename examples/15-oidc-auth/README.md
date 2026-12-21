# Federated (OIDC) Authentication

Demonstrates authenticating the injector to Keeper with the pod's ServiceAccount token instead of a key pair. The KSM config in the Secret holds no private key; Keeper accepts a request only when it carries a token issued by your cluster for the ServiceAccount bound to the federated client.

**Time to complete: ~10 minutes**

## What This Demonstrates

- `keeper.security/auth-method: "oidc"` with a federated KSM config
- The projected ServiceAccount token volume the webhook adds
- Token audience and lifetime annotations

## Prerequisites

- A cluster whose OIDC issuer and JWKS are reachable over public HTTPS (EKS and GKE by default; AKS with the OIDC issuer enabled). kind, k3s and other private clusters need their discovery document and JWKS published at a public URL matching the issuer.
- Keeper Commander, logged in as a user who can manage the KSM application
- A Keeper Secrets Manager application with a record titled `demo-secret`
- Keeper K8s Injector installed

## Setup

### Step 1: Find the cluster's OIDC issuer

```bash
ISSUER=$(kubectl get --raw /.well-known/openid-configuration | jq -r .issuer)
echo "$ISSUER"
```

### Step 2: Create a federated client

The subject is matched exactly, with no wildcards. This example's pod runs as the `oidc-demo` ServiceAccount in `default`:

```bash
keeper secrets-manager client add --app "My KSM App" --federated \
  --oidc-issuer "$ISSUER" \
  --oidc-subject "system:serviceaccount:default:oidc-demo" \
  --config-init b64
```

Commander writes the config to `federated-ksm-config.b64` and prints the token audience. Use that audience in `keeper.security/oidc-audience` if it is not `https://keepersecurity.com`.

### Step 3: Store the config in a Secret

```bash
kubectl create secret generic keeper-federated \
  --from-file=config=federated-ksm-config.b64
```

### Step 4: Deploy

```bash
kubectl apply -f oidc-auth.yaml
kubectl logs deployment/oidc-demo -c app
```

### Step 5: Inspect what the webhook added

```bash
POD=$(kubectl get pod -l app=oidc-demo -o jsonpath='{.items[0].metadata.name}')
kubectl get pod "$POD" -o jsonpath='{.spec.volumes[?(@.name=="keeper-oidc-token")]}' | jq
```

The volume projects a ServiceAccount token with the annotation's audience and lifetime. It is mounted read-only at `/var/run/secrets/keeper.security/oidc` in `keeper-secrets-init` and `keeper-secrets-sidecar` only; the application container does not see it.

## Troubleshooting

```bash
kubectl logs "$POD" -c keeper-secrets-init
```

| Log message | Cause |
|-------------|-------|
| `Token is invalid` | Wrong audience, or the client's issuer or subject does not match the token |
| `Unable to verify token` | Keeper could not fetch the issuer's discovery document or JWKS over public HTTPS |
| `Federated authentication is not available` | The Keeper environment does not have federated authentication enabled |
| `requires a federated KSM config` | The Secret holds a key-pair config; use the config Commander wrote for the federated client |

## Cleanup

```bash
kubectl delete -f oidc-auth.yaml
kubectl delete secret keeper-federated
```

## Related Documentation

- [Federated (OIDC) authentication](../../README.md#federated-oidc-authentication)
- [Annotation Reference](../../docs/configuration.md#annotation-reference)
- [Injection Modes](../../docs/injection-modes.md)
