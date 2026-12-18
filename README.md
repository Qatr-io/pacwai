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
| Backend | Go 1.25, chi v5, single binary, embedded console (`go:embed`) |
| Database | PostgreSQL 16, versioned SQL migrations |
| Console | React 19, Vite, Tailwind CSS 4, HeroUI, TanStack Query |
| Runners | Kubernetes, one pod per stage run (M2) |
| Git | Gitea (M2), GitHub (M3) — via API, never hosted here |

## Quickstart (dev)

```sh
docker compose -f deploy/compose/docker-compose.yml up -d
# console: http://localhost:8080
# first registered user becomes the instance admin
```

## Development

```sh
make run        # backend + web (vite dev proxy)
make test       # go test ./... + web build check
make build      # production binary with embedded console
```

## Roadmap

| Milestone | Status |
|---|---|
| M0 — skeleton, auth, workspaces/teams/RBAC, console shell | done |
| M1 — projects, agents, skills, policies, seeds, routines | |
| M2 — K8s runner, 5-stage orchestration, approvals, Gitea delivery | |
| M3 — SSO OIDC, GitHub, hash-chained audit, Helm | |

See [docs/design.md](docs/design.md) for the full design.

## License

[AGPL-3.0](LICENSE). Portions derived from GitSeed (Apache-2.0) — see
[NOTICE](NOTICE).
