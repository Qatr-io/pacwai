# pacwai Helm chart

Deploys the pacwai control plane: the single binary (REST API + embedded
console) with an auto-migrating PostgreSQL — either the bundled
`postgres:16-alpine` (default) or an external database.

> Base chart for the M1/M2 control plane. The M2 runner (S5) extends it
> with a ServiceAccount + RBAC for per-workspace namespaces, and the M2
> memory service (S6) adds a StatefulSet + PVC.

## Install

```sh
helm repo add <your-registry>   # or helm install ./deploy/helm/pacwai

# With the bundled database (default):
helm install pacwai ./deploy/helm/pacwai -n pacwai --create-namespace

# With your own database:
helm install pacwai ./deploy/helm/pacwai -n pacwai --create-namespace \
  --set postgres.enabled=false \
  --set postgres.external.url='postgres://user:pass@db:5432/pacwai?sslmode=disable'

# Public URL:
helm install pacwai ./deploy/helm/pacwai -n pacwai --create-namespace \
  --set ingress.enabled=true --set ingress.className=nginx \
  --set ingress.hosts[0].host=pacwai.example.com \
  --set config.cookieSecure=true
```

The first registered account becomes the instance admin (bootstrap),
even with open registration disabled.

## Values (summary)

| Key | Default | Description |
|---|---|---|
| `image.repository` / `image.tag` | `qatr/pacwai` / appVersion | pacwai image |
| `config.openRegister` | `false` | keep self-registration open after bootstrap |
| `config.cookieSecure` | `false` | `Secure` session cookie (enable behind TLS) |
| `config.sessionTTL` | `""` (30 d) | session lifetime, Go duration |
| `config.migrationLockTimeout` | `"240s"` | maximum wait for another replica's migrations, Go duration |
| `config.migrationStartupProbe.periodSeconds` / `failureThreshold` | `10` / `30` | startup probe budget (300 s by default) |
| `secret.create` | `true` | generate the Secret |
| `secret.existingSecret` | `""` | reuse an existing Secret (`create: false`) |
| `secret.values.secretKey` | `""` (generated) | 32+ char signing/encryption key |
| `postgres.enabled` | `true` | bundled PostgreSQL (Deployment + PVC) |
| `postgres.data.size` | `10Gi` | PVC size |
| `postgres.external.url` | `""` | DSN when `postgres.enabled=false` |
| `ingress.enabled` | `false` | Ingress resource |
| `service.type` | `ClusterIP` | pacwai Service type |

Generated secrets (signing key, DB password) are created on install and
preserved across upgrades via `lookup`; set explicit values in
`secret.values` to pin them.

## Migration startup budget

The HTTP server starts only after migrations finish. The startup probe keeps
liveness and readiness disabled during that work; its default budget is
`10 × 30 = 300 s`. If the expected lock wait plus migration time exceeds that
budget, increase `config.migrationStartupProbe.failureThreshold` and/or
`periodSeconds`. Keep the probe budget above `config.migrationLockTimeout` and
the longest expected migration run; the application rejects malformed or
non-positive lock timeouts.

## Upgrade note: Deployment selector isolation

The server Deployment selector now includes
`app.kubernetes.io/component: server`, so it cannot also select the bundled
Postgres pods. The Postgres Deployment and Service selectors are unchanged by
this fix.

Kubernetes Deployment selectors are immutable. For an installation created
with the older selector, **do not run a plain `helm upgrade` first**: Helm can
patch the mutable Service before rejecting the Deployment change, leaving a
failed release and potentially empty server endpoints. During a planned
maintenance window, recreate only the server Deployment and then upgrade:

```sh
kubectl -n <namespace> delete deployment <fullname>
helm upgrade <release> <chart> -n <namespace>   # with the same values
```

Do not use `helm upgrade --force` as a shortcut: it can replace every changed
resource, including the Service ClusterIP and Secret. Never delete the Postgres
Deployment or its PVC; the database and its data are independent of this server
rollout.

## Optional provider model discovery

Discovery is disabled by default. When enabled, the operator must list the
exact normalized provider base URLs; domain suffixes are not accepted. Internal
CIDRs are required only for private gateways and plain HTTP, and blanket
`0.0.0.0/0` or `::/0` prefixes are rejected by the application.

```sh
helm upgrade pacwai ./deploy/helm/pacwai -n pacwai \
  --set config.modelDiscovery.enabled=true \
  --set 'config.modelDiscovery.allowlist={https://gateway.example.com/v1}' \
  --set 'config.modelDiscovery.allowInternalCidrs={10.20.0.0/16}'
```

The discovery action only pre-fills the browser draft. It does not save the
catalog, expose credentials, or fetch arbitrary user-supplied URLs. Keep manual
model entry available as the fallback when discovery is disabled or not
allowlisted.
