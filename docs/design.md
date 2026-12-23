# pacwai — Design

*Platform Agent Control Workspace AI* — control plane multi-tenant pour orchestrer
des agents AI à travers le cycle de vie du code (SDLC), en self-hosted, SaaS ou on-prem.

Statut : v1 (M0). Décisions actées 2026-12-14/16.

## 1. Périmètre (décisions)

| In | Out (MVP) |
|---|---|
| Control plane multi-tenant day-1 : instance → workspace → team → project | Firewall MCP (gouvernance tool-call) |
| Seeds + 5 stages `ideate→plan→execute→review→merge` | Gateway AI (les modèles sont servis par un gateway externe) |
| Policies = stage-gates (agent, approvals, rôles, attempts, timeout) | Budget enforcement / token limits (limitation via clés externes) |
| Agents (workspace + perso), skills, routines (cron + runs) | Git hosting (GitHub/GitLab/Gitea via API) |
| Exécution : pods K8s par stage (CLI agent) | Tracker sync (Jira…), chat connections |
| Delivery Gitea (repo/branche/PR), GitHub en M3 | — |
| Domaine personnel user-scopé (clés API, agents/skills perso) | — |
| SSO OIDC : table + API dès M0, connecteur en M3 | — |

Sources d'inspiration (concepts, pas de code) :
- **GitSeed** (Apache-2.0) : SDLC 5 stages, seeds, policy definitions, routines,
  skills, runner 3 phases (prepare/agent/finalize), isolation de credentials.
  Le design UI (React 19 + Tailwind 4 + HeroUI) est **porté** avec attribution
  (Apache-2.0 → compatible AGPLv3, voir NOTICE).
- **Preloop** (Apache-2.0) : pattern control plane (1 API + 1 console + temps réel),
  approvals avec timeout + canaux, flows trigger→run→delivery, timeline de session.

## 2. Architecture

```
┌──────────────────────────────────────────────────────────────┐
│ pacwai — binaire unique (Go 1.25, chi v5)                    │
│ cmd/pacwai → internal/{config,db,auth,api,org,seed,agent,   │
│                  policy,routine,runner,provider,approval,   │
│                  audit,realtime,telemetry}                  │
│ go:embed web/dist (console React 19 + Vite + Tailwind 4)    │
└──────────────────────────────────────────────────────────────┘
   │                 │                      │
   ▼                 ▼                      ▼
Postgres 16       Redis (M1+)            K8s (M2+)
+ migrations      files, rate limit      pods sandbox par stage
                  (asynq)                (CLI agent, namespaces par
                                          workspace, NetworkPolicies)
Ext : Gitea/GitHub (API) · gateway AI externe (clés) · IdP OIDC (M3)
```

Principes :
- **1 binaire, 1 Postgres** : deployable en docker-compose ou Helm (M3).
- **App-level scoping** : l'isolation inter-workspace est garantie par la couche
  service + une matrice d'isolation en E2E (pas de Postgres RLS, ré-évaluable).
- **Domaine personnel suit l'user** (invariant) : les objets personnels
  (clés API, agents/skills perso, PAT) sont user-scopés, jamais
  workspace-scopés, et suivent l'user dans tous ses workspaces.
- **Pas de call-home, mais observabilité self-hosted** : aucun analytics
  vendor ni beacon — l'instance exporte vers SA stack : `/metrics`
  Prometheus, logs `text|json` (syslog optionnel), traces OpenTelemetry
  opt-in (OTLP) (plan M2 S12).

## 3. Modèle de données

IDs : `usr_`, `wsp_`, `team_`, `prj_`, `agt_`, `skl_`, `pld_`, `pol_`,
`sd_`, `rut_`, `run_`, `appr_`, `pat_` + 12 hex (uuid4[:12]).
Toutes les tables : `created_at timestamptz default now()`.

### M0 — identité & organisation

```sql
user (
  id text PK,            -- usr_
  email citext UNIQUE NOT NULL,
  password_hash text NOT NULL,        -- argon2id
  display_name text NOT NULL default '',
  org_role text NOT NULL default 'member' CHECK (org_role IN ('admin','member')),
  status text NOT NULL default 'active' CHECK (status IN ('active','suspended')),
  created_at, created_by, updated_at
)

pat (
  id text PK,            -- pat_
  user_id FK user.id CASCADE NOT NULL,
  name text NOT NULL,
  token_hash text NOT NULL UNIQUE,    -- sha256(pac_…)
  expires_at timestamptz NULL,        -- NULL = sans expiration
  last_used_at timestamptz NULL,
  created_at
)

workspace (
  id text PK,            -- wsp_
  slug text UNIQUE NOT NULL CHECK (slug ~ '^[a-z][a-z0-9-]{1,39}$'),
  name text NOT NULL,
  status text NOT NULL default 'active' CHECK (status IN ('active','suspended','archived')),
  created_by FK user.id SET NULL,
  created_at, archived_at
)

workspace_member (
  workspace_id FK workspace.id CASCADE NOT NULL,
  user_id FK user.id CASCADE NOT NULL,
  role text NOT NULL CHECK (role IN ('admin','member')),
  source text NOT NULL default 'manual' CHECK (source IN ('manual','sso')),
  created_at,
  PRIMARY KEY (workspace_id, user_id)
)
-- invariant : >= 1 admin vivant (vérifié au service, pas de trigger)

team (
  id text PK,            -- team_
  workspace_id FK workspace.id CASCADE NOT NULL,
  slug text NOT NULL CHECK (slug ~ '^[a-z][a-z0-9-]{1,39}$'),
  name text NOT NULL,
  created_by FK user.id SET NULL,
  created_at,
  UNIQUE (workspace_id, slug)
)

team_member (
  team_id FK team.id CASCADE NOT NULL,
  user_id FK user.id CASCADE NOT NULL,
  role text NOT NULL CHECK (role IN ('admin','member')),
  source text NOT NULL default 'manual' CHECK (source IN ('manual','sso')),
  created_at,
  PRIMARY KEY (team_id, user_id)
)

sso_group_binding (
  id text PK,            -- sgb_
  workspace_id FK workspace.id CASCADE NOT NULL,
  group_claim text NOT NULL,        -- valeur du claim OIDC `groups`/`roles`
  team_id FK team.id NULL,          -- NULL = binding workspace-level
  role text NOT NULL,               -- rôle workspace si team_id NULL, sinon rôle team
  created_at,
  UNIQUE (workspace_id, group_claim, team_id)
)
-- inactive jusqu'à M3 (connecteur OIDC) ; l'admin workspace la gère dès M0
```

### M1 — domaine SDLC

```sql
project (
  id text PK,            -- prj_
  workspace_id FK CASCADE NOT NULL,
  team_id FK team.id CASCADE NOT NULL,
  name text NOT NULL, slug text NOT NULL,
  repo_url text, repo_provider text,      -- M2 (Gitea/GitHub)
  visibility text NOT NULL default 'private' CHECK (visibility IN ('private','workspace')),
  created_by, created_at,
  UNIQUE (workspace_id, slug),
  CHECK (workspace_id = (SELECT workspace_id FROM team WHERE team.id = team_id))
)

project_member (
  project_id FK CASCADE, user_id FK CASCADE,
  role text CHECK (role IN ('maintainer','developer','viewer')),
  PRIMARY KEY (project_id, user_id)
)

agent (
  id text PK,            -- agt_
  workspace_id FK CASCADE NULL,   -- NULL = agent d'instance (M2) ; perso sans workspace_id
  name text NOT NULL, description text NOT NULL default '',
  model text NOT NULL,             -- modèle à utiliser (résolu côté gateway externe)
  system_prompt text NOT NULL default '',
  tool_config jsonb NOT NULL default '{}',   -- MCP servers, allowlists
  owner_user_id FK user.id SET NULL,   -- posée = agent PERSONNEL (invariant §2)
  created_by, created_at,
  CHECK (NOT (owner_user_id IS NOT NULL AND workspace_id IS NOT NULL))
)

skill (
  id text PK,            -- skl_
  slug text UNIQUE (partial: archived NULL), name text, description text,
  body_md text NOT NULL,                  -- contenu SKILL.md
  owner_user_id FK user.id SET NULL,      -- posée = skill personnelle
  created_by, created_at
)

agent_skill (agent_id FK CASCADE, skill_id FK CASCADE, PRIMARY KEY (agent_id, skill_id))

policy_definition (
  id text PK,            -- pld_
  workspace_id FK CASCADE NULL,   -- NULL = définition d'instance (ex. "Default")
  name text NOT NULL, slug text NOT NULL,
  is_default bool NOT NULL default false,   -- unique par workspace partiel
  created_by, created_at,
  UNIQUE (workspace_id, slug) partial (slug actif)
)

policy (
  id text PK,            -- pol_
  policy_definition_id FK policy_definition.id CASCADE NOT NULL,
  project_id FK project.id CASCADE NULL,   -- NULL = règles du bundle (source de vérité)
  stage text NOT NULL CHECK (stage IN ('ideate','plan','execute','review','merge')),
  -- règles (NULL = hériter) :
  agent_id FK agent.id RESTRICT NULL,
  enabled bool NULL,                    -- execute/merge : jamais désactivable
  requires_approval bool NULL,
  min_approvers int NULL CHECK (min_approvers BETWEEN 1 AND 5),
  min_approver_role text NULL CHECK (min_approver_role IN ('maintainer','developer')),
  allow_auto_approve bool NULL,
  allow_self_approval bool NULL,
  max_attempts int NULL CHECK (max_attempts BETWEEN 1 AND 10),
  timeout_minutes int NULL CHECK (timeout_minutes BETWEEN 1 AND 1440),
  UNIQUE (COALESCE(project_id,'__def__'), policy_definition_id, stage)
)

seed (
  id text PK,            -- sd_
  project_id FK project.id CASCADE NOT NULL,
  title text NOT NULL, body_md text NOT NULL default '',
  specification text,                   -- verrouillée après approval de `ideate`
  current_stage text CHECK (stage list),
  status text NOT NULL default 'staged' CHECK (status IN
    ('staged','queued','running','awaiting_approval','blocked','failed','stopped','merged','closed')),
  blocked_reason text NULL,
  policy_definition_id FK NULL,         -- NULL = défaut du workspace
  started_by FK user.id NULL,
  created_by, created_at, updated_at
)
-- seed_task, seed_comment, seed_attachment : CRUD simple autour du seed

routine (
  id text PK,            -- rut_
  project_id FK project.id CASCADE NULL,  -- NULL = workspace-level
  workspace_id FK CASCADE NOT NULL,
  name text NOT NULL, slug text NOT NULL,
  cron text NOT NULL default '',       -- vide = on-demand
  prompt_md text NOT NULL,             -- consigne de la routine
  agent_id FK agent.id NOT NULL,
  max_cost_per_run numeric(12,2) NULL, -- display only en MVP (pas d'enforcement)
  overlap_policy text NOT NULL default 'skip' CHECK (overlap_policy IN ('skip','queue_one','cancel_previous')),
  max_attempts int NOT NULL default 3,
  timeout_minutes int NOT NULL default 120,
  enabled bool NOT NULL default true,
  next_run_at timestamptz NULL,
  consecutive_failures int NOT NULL default 0,
  created_by, created_at,
  UNIQUE (workspace_id, slug) partial (actif)
)

routine_run (
  id text PK,            -- rrun_
  routine_id FK CASCADE NOT NULL,
  status text NOT NULL default 'pending',
  seed_id FK seed.id NULL,
  started_at, finished_at, error text
)
```

### M2 — exécution

```sql
run (                       -- exécution d'UN stage d'UN seed (= "session" Preloop)
  id text PK,               -- run_
  seed_id FK CASCADE NOT NULL,
  stage text NOT NULL, attempt int NOT NULL default 1,
  status text NOT NULL default 'pending' CHECK (status IN
    ('pending','preparing','running','awaiting_approval','succeeded','failed','stopped','timeout')),
  k8s_namespace text, k8s_pod text,
  model text, agent_id FK NULL,
  started_at, finished_at, output jsonb NULL,   -- artefacts du stage (plan, PR ref…)
  created_at
)

run_event (                 -- timeline de session (append-only)
  id bigserial PK,
  run_id FK run.id CASCADE NOT NULL,
  kind text NOT NULL,       -- log | artifact | approval_request | approval_decision | error | stage_output
  payload jsonb NOT NULL,
  created_at,
  INDEX (run_id, id)
)

approval (
  id text PK,               -- appr_
  run_id FK CASCADE NOT NULL,
  stage text NOT NULL,
  status text NOT NULL default 'pending' CHECK (status IN
    ('pending','approved','declined','changes_requested','timeout')),
  requested_by FK user.id, decided_by FK user.id NULL,
  justification text, decision_note text,
  decided_at timestamptz NULL,
  timeout_at timestamptz NOT NULL
)

repo (                      -- lien workspace/team → dépôt externe
  id text PK,
  workspace_id FK CASCADE NOT NULL,
  provider text NOT NULL CHECK (provider IN ('gitea','github')),
  base_url text NOT NULL,   -- instance Gitea / github.com
  owner text NOT NULL,      -- org/owner du dépôt
  name text NOT NULL,
  secrets_encrypted bytea NOT NULL,  -- token repo, chiffré AES-GCM (PACWAI_SECRET_KEY)
  UNIQUE (workspace_id, provider, owner, name)
)

model_provider (            -- config locale d'un gateway AI (M2 S1 + 0013)
  id text PK,               -- mp_
  workspace_id FK NULL,     -- workspace scope ; tous les scopes NULL = instance
  project_id FK NULL,       -- project scope ; ON DELETE CASCADE
  owner_user_id FK NULL,    -- user scope ; ON DELETE CASCADE
  name text NOT NULL, slug text NOT NULL,
  provider_type text NOT NULL, -- anthropic|openai|openai_compatible|other
  is_default bool NOT NULL default false,   -- un par scope
  base_url text NOT NULL,
  api_key_encrypted bytea,  -- optionnel ; AES-GCM, jamais en réponse API
  created_by FK user.id, created_at,
  CHECK (num_nonnulls(workspace_id, project_id, owner_user_id) <= 1),
  UNIQUE NULLS NOT DISTINCT (workspace_id, project_id, owner_user_id, slug)
)

model_provider_key_override ( -- clé effective d'un provider_id, sans endpoint
  provider_id FK model_provider.id ON DELETE CASCADE,
  workspace_id FK NULL, project_id FK NULL, owner_user_id FK NULL,
  api_key_encrypted bytea, cleared bool NOT NULL DEFAULT false,
  created_at, updated_at,
  CHECK (num_nonnulls(workspace_id, project_id, owner_user_id) <= 1),
  CHECK ((api_key_encrypted IS NOT NULL)::int + cleared::int = 1),
  UNIQUE NULLS NOT DISTINCT (provider_id, workspace_id, project_id, owner_user_id)
)
```

Les presets publics (Anthropic, OpenAI, OpenRouter, Gemini, Mistral, Groq et
custom) remplissent `name`, `slug`, `base_url` et `provider_type` lors de la
création locale. Ils ne sont pas des lignes globales partagées et ne contiennent
aucune clé. Voir `docs/m2-plan.md` S1 pour la résolution et les overrides.
Un override de clé verrouille `base_url` tant qu'il existe, afin qu'un admin de
scope inférieur ne puisse pas rediriger la clé vers un autre endpoint.

### M3 — SSO & audit

```sql
sso_provider (
  id text PK, workspace_id FK CASCADE NULL,  -- NULL = instance-level
  issuer_url text NOT NULL, client_id text NOT NULL,
  client_secret_encrypted bytea NOT NULL,
  groups_claim text NOT NULL default 'groups',
  enabled bool NOT NULL default true
)

audit (                     -- hash-chained
  id bigserial PK,
  actor_user_id text, action text NOT NULL,
  resource_type text NOT NULL, resource_id text NOT NULL,
  workspace_id text NULL, payload jsonb NOT NULL default '{}',
  prev_hash text NOT NULL, entry_hash text NOT NULL,   -- sha256(prev + canonical)
  created_at
)
```

## 4. RBAC & scoping

Hiérarchie des rôles :
`admin d'instance > admin workspace > admin team > maintainer projet > developer > viewer`.

| Domaine | member ws | admin ws | admin instance |
|---|---|---|---|
| Voir projets du workspace (public) / de sa team (private) | ✓ | ✓ (tous) | ✓ (tous ws) |
| Gérer teams/membres ws | sa team (member) | ✓ | ✓ |
| Gérer agents/skills/policies du ws | — | ✓ | ✓ |
| Créer/arrêter seeds, approvals | ✓ (selon project role) | ✓ | ✓ |
| Gérer repos (liens git) | — | ✓ | ✓ |
| Utiliser objets personnels (clés, agents/skills perso) | ✓ partout où membre | ✓ | ✓ |

**Résolution du contexte** (`internal/org/scope.go`) :
- workspace actif : header `X-Pacwai-Workspace` (API/CLI/PAT) ou cookie
  `pacwai_ws` (console) ; validation membership → sinon **404** (ne pas exister),
  l'admin d'instance passe partout.
- team active : header `X-Pacwai-Team` / cookie `pacwai_team` ; requise pour
  les routes projet/seed ; **409** si absente sur une route qui l'exige.
- Routes du **domaine personnel** (`/me/*`, PAT, agents/skills perso) : pas de
  WorkspaceScope — invariant §2.
- Routes instance : `/api/v1/instance/*`, sans scope, admin d'instance only.
- PAT (`pac_`) : acteur = user ; le workspace se passe par header (multi-tenant
  natif, rien de figé dans le token).
- Admin workspace = admin implicite de toutes les teams du workspace
  (sans ligne `team_member`).
- "Dernier admin" : retirer/dégrader le dernier admin vivant d'un
  workspace/team → 422. Suppression d'un user : ses memberships cascadent
  (FK) ; si c'était le dernier admin, promotion du plus ancien membre
  (au service).

**Matrice d'isolation E2E** (re-jouée à chaque milestone, cf. `/api` E2E) :
cross-workspace (404), cross-team dans un workspace (404 sur private),
`visibility=workspace` (200/404), admin sans contexte (409), objets perso
(200 owner / 403 autre user / 404 cross-ws), PAT sans header (409).

## 5. Engine stages & policies

- Un **seed** traverse `ideate → plan → execute → review → merge`.
- Chaque stage est un **run** : le scheduler (M2) prépare le pod, exécute le
  CLI agent (OpenCode / Claude Code / Codex) avec le prompt de stage + le
  contexte du seed, et valide l'artefact de sortie (schema JSON par stage).
- La **policy effective** d'un (seed, stage) = règles du
  `policy_definition` attaché au seed (ou défaut du workspace), surchargées par
  les lignes `policy` du projet si présentes. `execute`/`merge` ne peuvent pas
  être désactivés.
- **Approbation** : si `requires_approval` et stage terminé → le seed passe en
  `awaiting_approval` ; l'approbation exige `min_approvers` distincts avec
  `min_approver_role` (project role), `allow_self_approval`/`allow_auto_approve`
  comme dans GitSeed. Timeout → décision `timeout` (configurable : decline).
  `changes_requested` → retour au stage avec la note.
- `ideate` approuvé → `seed.specification` **verrouillée** pour les stages
  suivants (invariant GitSeed).

## 6. Exécution (M2)

Runner K8s, 1 pod par run, **3 phases** (transplant du pattern GitSeed,
simplifié pour Go) :
1. **prepare** (container de confiance pacwai) : clone du repo (token repo
   chiffré, débloqué en mémoire), neutralisation `.git/hooks`/`.git/config`,
   écriture du contexte de stage (seed, specification, skills, policy).
2. **agent** (sandbox) : CLI agent avec **zéro credential git** et zéro clé du
   plan ; seul un token éphémère `gsa_` scopé au seed (report d'artefacts +
   timeline) ; budget/concurrence via le gateway externe (hors périmètre MVP).
3. **finalize** (container de confiance) : validation des artefacts, secret-scan
   des lignes ajoutées, push de la branche + création de la PR via l'API du
   provider (Gitea en M2, GitHub en M3).

Namespaces : `pacwai-{workspace-slug}` ; NetworkPolicies par namespace
(sortie API du provider + gateway AI uniquement).

Web IDE & sessions interactives : openvscode-server (VS Code OSS) et un
terminal PTY sont exposés **par session** via un proxy HTTP+WebSocket du
control plane, gated par un token cryptographique par session (révocation
au stop) ; l'agent de code personnel (chat, workspace, push vers seed)
suit la même mécanique. Les sessions interactives sont **liées à
l'utilisateur** : elles tournent avec son PAT Git personnel et la configuration
du provider default résolu pour le projet (clés provider effectives, jamais de
secret personnel `provider`) et un profil VS Code préconfiguré
(extensions, settings) — les runs de stage restent zéro credential ;
pattern GitSeed, implémentation originale (plan M2 S10–S11).

## 7. Delivery git

Provider interface (`internal/provider`) : `CreateRepo, CreateBranch, Push,
CreatePR, ListPRs, SetStatus, Comment`. Implémentation Gitea en M2 (mécanique
prouvée dans le POC GitSeed : token scope `repository`, branches protectées,
PR via API). GitHub en M3 (OAuth app ou fine-grained PAT par workspace).

## 8. Surface API (M0 → M3)

```
POST   /api/v1/auth/register            (bootstrap : 1er user = admin instance ;
                                          désactivable PACWAI_OPEN_REGISTER=false)
POST   /api/v1/auth/login | /logout
GET/PATCH /api/v1/me                   (profil + agent préféré du compte)
GET/POST/DELETE /api/v1/pats            (domaine personnel — POST désactivé :
                                          409 « PAT creation is disabled », les
                                          PAT existants restent valides/révocables,
                                          provisioning hors bande en follow-up)
GET/POST/DELETE /api/v1/me/secrets      (credential Git personnel ; kind provider retiré ;
                                          write-only : réponse = métadonnées `secret`)

# instance (admin)
GET    /api/v1/instance/workspaces
GET    /api/v1/instance/users
POST   /api/v1/instance/users           (créer un user + password)
POST   /api/v1/instance/workspaces      (créer un workspace)

# workspaces (auth)
GET    /api/v1/workspaces               (mes workspaces)

# workspace-scopés (WorkspaceScope)
GET    /api/v1/workspaces/{id}
PATCH  /api/v1/workspaces/{id}          (rename / status — admin ws)
GET/POST       /api/v1/workspaces/{id}/members
PATCH/DELETE   /api/v1/workspaces/{id}/members/{userId}
GET/POST       /api/v1/workspaces/{id}/teams
GET/PATCH/DELETE /api/v1/teams/{id}     (delete si vide — admin ws)
GET/POST       /api/v1/teams/{id}/members
PATCH/DELETE   /api/v1/teams/{id}/members/{userId}
GET/POST/DELETE /api/v1/workspaces/{id}/sso-bindings
GET/PUT        /api/v1/workspaces/{id}/settings    (M1 : defaults)
... M1 : /projects, /agents, /skills, /policy-definitions, /seeds, /routines
... M2 : /seeds/{id}/runs, /runs/{id}/events, /approvals/{id}/decide, /repos
```

Conventions : erreurs JSON `{"error":{"code","message","details"}}` ;
404 = hors scope (pas 403) pour ne pas révéler l'existence ; 409 = contexte
absent ; 422 = contrainte de domaine (dernier admin, spec verrouillée…).

## 9. Console (web/)

React 19 + Vite + Tailwind 4 + HeroUI + TanStack Query + lucide (stack et
design portés de GitSeed, Apache-2.0 → NOTICE).
- Layout : sidebar (sélecteur workspace, navigation), topbar (profil), dark/light.
- M0 : Login/Register · Overview (mes workspaces) · Workspace (info, members,
  teams) · Profil (PAT) · Admin instance (users, workspaces).
- M1 : Projects, Agents, Skills, Policies, Seeds (kanban par stage), Routines.
- M2 : Seed detail (timeline de run, artefacts, approvals), repos.
- Le profil personnel (agent préféré, clés, agents/skills perso) est **hors
  sélecteur de workspace** (invariant §2) : jamais de "votre clé pour ce
  workspace". Les endpoints AI partagés restent administrables par instance
  ou workspace ; le compte ne gère plus de PAT provider personnel — les clés provider proviennent des définitions/overrides effectifs.

## 10. Sécurité

- Argon2id (m=64Mo, t=3, p=4) ; JWT HS256 30 j cookie httpOnly + PAT `pac_`
  (sha256 au repos) ; rate-limit sur /auth (M3).
- Secrets (token repo, client_secret OIDC) : AES-256-GCM, clé =
  `PACWAI_SECRET_KEY` ; jamais logués, jamais dans les réponses API, jamais
  dans le container agent (phase 2).
- **Credentials write-only** : tous les credentials Git et tous les PAT
  (y compris les PAT API/CLI `pac_…`) sont write-only — le plaintext ne
  circule que dans la requête, les réponses portent uniquement les
  métadonnées (`secret`, `repo`, `project_repo`), sans clé `token`. La
  création de nouveaux PAT API est désactivée dans le MVP (`POST /pats` →
  409, message stable) ; les PAT existants restent valides pour
  l'authentification, listables et révocables. Le provisioning de nouveaux
  PAT se fait hors bande (follow-up).
- Tokens éphémères `gsa_` scopés seed/stage, jamais de droits humains.
- Audit hash-chained (M3) sur : auth, membership, policy, approvals, delivery.

## 11. Migrations

Migrations SQL versionnées embarquées (`internal/migrate/*.sql`, runner
`schema_migrations`), appliquées au démarrage (idempotent, ordre numérique).
Chaque milestone = un lot de migrations réversibles (down.sql fourni).

## 12. Phasage

| Phase | Contenu | Démo |
|---|---|---|
| **M0** | Squelette Go + React, schema M0, auth (email+PAT), workspaces/teams/RBAC, `WorkspaceScope`, sso-bindings API, console skeleton (design GitSeed), Dockerfile + compose + CI | login → workspace → team → invitation |
| **M1** | Domaine : projects, agents (+perso), skills, policy definitions + stage rules, seeds (machine à états), routines (scheduler), workspace settings | domaine complet navigable |
| **M2** | Runner K8s 3 phases, orchestration 5 stages + approvals, delivery Gitea, timeline, repos, matrice d'isolation E2E | seed → 5 stages → PR approuvée |
| **M3** | SSO OIDC (group claims → bindings), provider GitHub, audit hash-chained, rate-limit Redis, Helm, polish OSS | produit SaaS/on-prem |

## 13. Licence

AGPL-3.0 (repo). Code/UI dérivé de GitSeed (Apache-2.0) : attribution dans
NOTICE — Apache-2.0 est compatible AGPLv3.
