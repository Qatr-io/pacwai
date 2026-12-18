# pacwai

**Platform Agent Control Workspace AI** — the multi-tenant control plane that
orchestrates AI coding agents through the code lifecycle.

pacwai sits between your teams and their AI agents. You organize work into
**workspaces → teams → projects**, describe it as **seeds**, and pacwai drives
each seed through a 5-stage SDLC — `ideate → plan → execute → review → merge` —
with policy gates, human approvals, and delivery as a pull request.

Self-hosted (single binary + Postgres), SaaS or on-prem. No AI gateway to host,
no Git forge to host: models come from your existing gateway, code lives in
Gitea or GitHub.

## What's inside

- **Multi-tenant, day-1** — instance → workspace → team → project, with
  admin/member roles per level and full cross-workspace isolation.
- **Seeds** — the SDLC work unit: title, body, specification, acceptance
  criteria, with a full state machine
  (`staged → queued → running → awaiting_approval → … → merged/closed`).
- **Policies** — named stage-gate bundles: which agent runs each stage, who
  must approve, min approvers/role, attempts, timeouts.
- **Agents & skills** — workspace agents (model, prompt, tools) plus reusable
  Markdown skill playbooks; personal agents/skills follow you across workspaces.
- **Routines** — scheduled or on-demand autonomous agent runs.
- **Execution** — one sandboxed K8s pod per stage run (3-phase: prepare →
  agent → finalize), agent runs with **zero Git credentials**; delivery as a PR.
- **Approvals** — human gates with timeouts, decisions recorded on the run timeline.
- **SSO-ready** — OIDC group-claim → team bindings managed from day one
  (connector lands in M3).

## Stack

| Layer | Tech |
|---|---|
| Backend | Go 1.27, chi v5, single binary, embedded console (`go:embed`) |
| Database | PostgreSQL 16, versioned SQL migrations |
| Console | React 19, Vite, Tailwind CSS 4, HeroUI, TanStack Query |
| Runners | Kubernetes, one pod per stage run (M2) |
| Git | Gitea (M2), GitHub (M3) — via API, never hosted here |

## Quickstart (dev)

```sh
cp deploy/compose/.env.example deploy/compose/.env
# edit deploy/compose/.env: set PACWAI_SECRET_KEY (openssl rand -hex 32)
docker compose -f deploy/compose/docker-compose.yml up -d
# console: http://localhost:8080
# first registered user becomes the instance admin
```

## Deployment (Kubernetes)

Helm chart in `deploy/helm/pacwai` (see its README):

```sh
helm install pacwai ./deploy/helm/pacwai -n pacwai --create-namespace
kubectl -n pacwai port-forward svc/pacwai 8080:8080
```

Bundled PostgreSQL by default; point `postgres.external.url` at your own
database for production. The image (`Dockerfile`, multi-stage, distroless)
builds with `docker build -t pacwai .`.

## Development

```sh
make run        # backend + web (vite dev proxy)
make test       # go vet + go test ./...
make build      # production binary with embedded console
```

## Roadmap

| Milestone | Status |
|---|---|
| M0 — skeleton, auth, workspaces/teams/RBAC, console shell | done |
| M1 — projects, agents, skills, policies, seeds, routines | done |
| M2 — K8s runner, 5-stage orchestration, approvals, Gitea delivery | |
| M3 — SSO OIDC, GitHub, hash-chained audit | |

See [docs/design.md](docs/design.md) for the full design.

## License

[AGPL-3.0](LICENSE). Portions derived from GitSeed (Apache-2.0) — see
[NOTICE](NOTICE).
