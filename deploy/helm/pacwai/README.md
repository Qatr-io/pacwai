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
