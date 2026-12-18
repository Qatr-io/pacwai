# M1 — Plan de travail (domaine SDLC)

Objectif : « domaine complet navigable » — CRUD + règles métier + console,
sans exécution (le runner K8s et l'orchestration sont M2).

## Slices (ordre d'implémentation)

### S1 — Schéma + modèles
- Migration `0002_domain` (up/down) : project, project_member, agent, skill,
  agent_skill, policy_definition, policy, seed, seed_task, routine,
  routine_run + `workspace.settings jsonb`.
- `internal/models` : types + ID prefixes (prj_, agt_, skl_, pld_, pol_,
  sd_, st_ (seed task), rut_, rrun_).
- Invariants SQL : team↔workspace cohérence project, agent perso XOR
  workspace, CHECK stages/status.

### S2 — Projects
- Service : Create/Get/Patch/Delete + members (role maintainer/developer/
  viewer), last-maintainer guard non requis (pas de "dernier admin" ici).
- API : `/workspaces/{ref}/projects/...` (scoped), `/projects/{id}/...`.
  Visibilité : private = members du projet uniquement (404 sinon) ;
  workspace = tous les membres du ws.
- Web : page Projects (liste ws), page Project (détail, members, seed list).

### S3 — Agents + Skills (workspace + personnels)
- Agent : ws-level (`/workspaces/{ref}/agents`) + personnel
  (`/me/agents`). Invariant : owner_user_id XOR workspace_id (SQL + service).
- Skill : ws-level + personnel (`/me/skills`), slug unique partial (active).
- agent_skill : attach/detach (skills accessibles = ws ∪ perso owner).
- Web : pages Agents (liste ws + perso, détail avec skills attachées), Skills
  (éditeur body_md), section Profile « Mes agents/skills ».

### S4 — Policies (definitions + stage rules)
- policy_definition : ws-level + « Default » d'instance créé par migration ?
  Non : bootstrap lazy — 1ère résolution de policy d'un ws sans définition →
  409 `no_policy` (l'admin doit en créer une). (Simplicité, pas de magie.)
- policy : règles par stage (5 stages), NULL = hériter de la définition
  parente ; résolution = project rules ?? definition rules.
- Contraintes : execute/merge `enabled` jamais false ; min_approvers 1..5 ;
  allow_self_approval + min_approver_role cohérents (validation service).
- API : `/workspaces/{ref}/policy-definitions/...`,
  `/policy-definitions/{id}/stages/{stage}`,
  `/projects/{id}/policy-definitions/{pldId}/stages/{stage}` (overrides).
- Web : page Policies dans le workspace (definitions + règles par stage),
  overrides project-level.

### S5 — Seeds (+ tasks)
- seed : CRUD, stage courant, status (M1 : staged → queued → stopped/failed/
  closed ; running/awaiting_approval arrivent avec M2 mais sont dans l'enum).
- Transitions M1 : `stage` (staged→queued), `stop` (queued→stopped),
  `close` (staged/stopped→closed) ; validation : policy_definition résolvable,
  project role ≥ developer pour créer.
- specification : text, verrou après approval ideate (M2) — M1 : éditable tant
  que status=staged.
- seed_task : CRUD simple (title, description, status todo/doing/done,
  optional agent), rattaché au seed.
- Web : page Seeds dans le project (liste + Kanban simple par status ? Non —
  liste + detail), détail seed (body, specification, tasks, timeline vide
  M1).

### S6 — Routines
- routine : CRUD ws-level (optionnel project), cron (validation + next_run_at
  via robfig/cron v2), agent requis (ws ou perso owner), overlap_policy,
  enabled, next_run_at.
- routine_run : créé uniquement par le scheduler (M2) ; M1 : table + liste
  (vide) pour la console.
- Scheduler : M1 = **pas de tick** (pas de runner) ; next_run_at maintenu à
  la création/patch/cron change. Le loop de déclenchement arrive en M2.
- Web : page Routines dans le workspace (liste, create/edit, enable/disable,
  history vide).

### S7 — Workspace settings
- `workspace.settings jsonb` (M1 : { "default_policy_definition_id": string|null })
  minimal — le reste attend M2/M3.
- API : dans le PATCH workspace existant (+ field settings).
- Web : section Settings dans la page Workspace.

### S8 — Vérification M1
- Smoke M1 (smoke/smoke_m1.sh) : matrice d'isolation du design §4 appliquée
  au domaine (cross-ws 404, private 404/200 visibility, perso 200/403/404,
  admin sans team context 409 sur route qui l'exige, policy inheritance,
  seed transitions, routine cron).
- go test : service (transitions seed, résolution policy, garde agent perso).
- Web : tsc + build.

## Hors périmètre M1 (garder les routes prêtes mais inertes)
- Exécution runner, stage runs, approvals UI, delivery Gitea, audit.
- SSO activé, rate-limit.

## Conventions reprises de M0
- Scope ws par path `{ref}` (slug ou wsp_).
- 404 = hors périmètre / existence non révélée ; 409 = pas de contexte /
  conflict ; 422 = contrainte domaine ; 403 = autorisé à voir, pas à faire.
- Services dans `internal/org` (ou `internal/domain` si service.go dépasse
  ~1500 lignes → décision à S2 : je préfère créer `internal/domain` pour
  les types/services M1, en laissant `internal/org` à l'identité).
- Front : mêmes composants (Modal, Field, RoleChip, Spinner), TanStack Query.

## Résultats S8 (validation finale)
- E2E API : 176/176 via `smoke/smoke_m1.sh` (base URL en param, DB fraîche,
  open register — même contrat que `smoke/smoke.sh`). Dont 6 checks sur la
  référence repo projet (lien gitea, persistance, viewer→403, scheme
  invalide→422, trim, unlink).
- Go : `go vet` + `go test` verts (machine à états seed, résolution policy
  404/409, accès perso, scope attach skill, decodeJSON Go 1.27 → 422).
- Console : `tsc --noEmit` + build verts ; walkthrough Playwright 44/44 sur
  toutes les pages M1 (seed complet créé/transitions/tasks, section repo
  projet link/unlink, agent + skill
  attach, règle bundle ideate, routine cron, settings default, instance,
  profile + PAT).
- Bug console corrigé en route : modal edit agent crashait au 1er render
  (`editTarget!` non gardé dans les children du Modal) — gardé comme
  `editTarget && <SkillPicker …/>` (pattern Routines).
- Revue @check (verdict initial BLOCK) : findings #1 (auth devant
  register/login), #5 (cron non validé à la création) et #6 (settings
  sans schéma) infirmés par le code + E2E ; #4 (delete seed quel que
  soit le statut) = comportement spec (pas d'état in-flight en M1).
  Correctifs appliqués : 500 -> message générique + log serveur (pas de
  fuite d'erreurs brutes), body > 1 MiB -> 413, JSON malformé -> 422.
  Re-validé : go test 41/41, smoke M0 27/27, smoke M1 170/170 (176/176 au
  S8, +6 checks référence repo).
- Ajout post-revue (demande utilisateur, pattern GitSeed) : section
  « Repository » sur la page projet (card + modal provider gitea/github +
  URL, unlink par URL vide) — le backend acceptait déjà `repo_url` /
  `repo_provider` au PATCH projet depuis M1, seul le console manquait.
  Auto-audit pré-commit : `repo_url` étant le seul `href` contrôlé
  utilisateur de la console → lien rendu seulement si `^https?://`
  (sinon texte brut) ; vérifié en démo qu'une URL `javascript:` ne
  devient pas un lien cliquable (4/4 Playwright ciblé).
  Revue @check du delta : verdict ACCEPTABLE, 3 findings corrigés —
  (1) MEDIUM validation backend : `repo_url` non vide doit matcher
  `^https?://` sinon 422 (service PatchProject) ; (2) LOW trim
  serveur de `repo_url`/`repo_provider` (pattern Name) ; (3) LOW modal
  repo fermé au changement de projet (useEffect sur `id`, hazard
  back/forward navigateur). Finding concurrency/ETag reporté (YAGNI M1).
  Re-vérifié en démo : 7/7 (422 + valeur intacte, trim, unlink toujours
  permis, modal fermé sur changement de route client-side).
- Revue @simplify (5 findings advisory) : tous rejetés — les 3
  scope-loaders encodent des règles distinctes (fausse abstraction),
  les forms hétérogènes ne s'uniformisent que par cas particuliers,
  le seul finding défendable (~28 lignes) garde l'idiome local.

## Round de revue pré-push (final)
- Revues : @check → **PUSH_WITH_FIXES** (1 HIGH, 11 MEDIUM ; isolation
  multi-tenant, RBAC, machine à états et transactions tiennent) +
  @simplify → MOSTLY APPROPRIATE (11 findings). Batch 1 @simplify
  appliquée (dead code, seedTransition, compose redis, README, counts).
- Must-fix @check appliqués :
  - **ResolveWorkspace** : ws suspendu/archivé invisible aux membres
    réguliers (404 comme non-membre) ; les instance admins gardent
    l'accès (ils peuvent restaurer).
  - **Scope agents unifié** via `checkAgentUsable` → 404 générique
    (pas de sonde existence/scope/propriétaire) : stage rules (bundle +
    override projet), seed tasks (create + patch), routines. Agent
    personnel d'un autre → 404 (avant : 403/422 fuiteurs).
  - **Mappings d'erreurs** : body vide → 422 (avant : 500), org_role
    invalide à la création → 422, ranges stage rules (min_approvers
    1-5, max_attempts 1-10, timeout 1-1440) → 422 avant l'INSERT,
    DeleteAgent référencé (policy/routine RESTRICT) → 409 message
    clair, backstop pg dans writeErr (23503/23505 → 409, 23514 → 422,
    messages génériques — plus jamais de nom de contrainte fuite),
    UnmarshalTypeError/FieldError → message générique.
  - **Migrations** (éditions in-place, sûres pré-push) : UNIQUE NULLS
    NOT DISTINCT (sso_group_binding, policy_definition slug — NULL ne
    doit pas désactiver l'unicité), `ux_policy_def_default_instance`
    sur expression COALESCE (l'index NULL-only ne contraindait rien),
    CHECK max_cost_per_run >= 0.
  - **RemoveWorkspaceMember** : cascade des memberships team + projet
    de la ws (transaction) — plus d'orphelins après retrait.
  - **Gards admin** : SetUserStatus refusé sur soi-même (422) ;
    guardLastAdmin saute les cibles suspendues (pas de pouvoir actif)
    et exclut la cible du comptage ; SetUserRole instance aligné.
  - **CreateProject** : visibilité validée avant l'INSERT + colonne
    incluse (réponse correcte), projet + grant créateur dans une même
    transaction (avant : 2 statements, réponse périmée si PATCH).
  - **DeletePolicyDef** : purge du pointeur
    `workspace.settings.default_policy_definition_id` (transaction).
  - **Compose** : `PACWAI_SECRET_KEY` obligatoire (`:?`), plus de
    secret dév par défaut ; `.env.example` compose + README à jour.
- **smoke_m1.sh : 192 checks** (+16) : visibilité à la création projet,
  PATCH task agent personnel d'autrui → 404, PATCH body vide → 422,
  delete agent in-use → 409 puis libre → 200, self-suspend → 422,
  org_role invalide → 422, cycle suspend/replay ws (membre → 404,
  instance admin → 200, réversible) ; codes attendus mis à jour
  403/422 → 404 (no-leak). smoke.sh M0 inchangé (27).
- Reportés (documentés) : DeleteTeam lifecycle (question ouverte
  m2-plan), trade-off énumération, fresh-clone embed placeholder,
  gating console vs authz serveur, security headers, Google Fonts,
  timing oracle, race d'inscription, cycle de vie JWT, slug skill
  global (décision M2), batch 2 @simplify.
- Re-vérifié : gofmt/build/vet OK, `go test` 41/41, `tsc --noEmit` OK.
  Re-run complet sur DB jetable (`pacwai_smoke` dans `pacwai-smoke-db`,
  serveur dédié :8081) : **smoke M0 27/27 + smoke M1 192/192 +
  Playwright console 44/44** — migrations éditées appliquées proprement
  sur DB fraîche, tous les nouveaux codes (404 no-leak, 409, 422) et le
  cycle suspend/replay ws validés. Notes : (1) M0 et M1 doivent tourner
  sur des DB fraîches **distinctes** (même utilisateur bootstrap
  `ada@example.com` — M1 sur DB polluée par M0 → 401 en cascade) ;
  (2) le bloc delete-agent du smoke utilise désormais un agent
  jetable — la suite console attend l'agent « Reviewer » de S2 intact.
