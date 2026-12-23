# pacwai — Plan M2 : exécution

Runner K8s, orchestration des 5 stages, approbations, delivery Gitea.
Le domaine M1 est prêt : les statuts de seed (`running`, `awaiting_approval`,
`blocked`, `failed`, `merged`) et `project.repo_url`/`repo_provider` sont
déjà réservés dans la migration 0002 — M2 est une **extension pure**, aucun
backfill.

Démo cible : **seed → 5 stages → PR Gitea approuvée**.

## Périmètre (rappel design §5–§7)

- 1 pod K8s par run, 3 phases : **prepare** (confiant : clone repo, contexte
  de stage) → **agent** (sandbox : CLI agent, zéro credential git, token
  éphémère `gsa_` scopé au seed) → **finalize** (confiant : validation
  artefacts, secret-scan, push + PR via API provider).
- Policy effective (seed, stage) = bundle du policy_definition du seed,
  surchargé par les lignes `policy` du projet (résolution déjà implémentée M1).
- `execute`/`merge` ne peuvent pas être désactivés.
- `ideate` approuvé → `seed.specification` **verrouillée** (invariant).
- Approbation : `min_approvers` distincts avec `min_approver_role` (rôle
  projet), timeout → décision `timeout`, `changes_requested` → retour au
  stage avec la note.
- Delivery : Gitea via API (token scope `repository`). Pas de git hébergé.
- **Mémoire par projet** (jamais partagée entre projets) : service
  mémoire local dans la stack (StatefulSet + PVC), mémoire de seed
  scopée dans celle du projet ; les agents sandboxés y accèdent via le
  token éphémère `gsa_` étendu (S6).

## Déploiement de base (fourni en amont de M2)

- Chart Helm `deploy/helm/pacwai` : le control plane (Deployment avec
  probes sur `GET /api/v1/healthz`, ConfigMap, Secret auto-généré
  conservé aux upgrades via `lookup`) + PostgreSQL **bundlé**
  (Deployment `Recreate` + PVC) ou **externe** (`postgres.enabled=false`
  + `postgres.external.url`). CI : `docker build` + `helm lint`/`template`
  (les deux variantes DB).
- S5 s'y appuie : ServiceAccount + RBAC par namespace `pacwai-{ws-slug}` ;
  S6 ajoute le StatefulSet + PVC du service mémoire à ce chart.

## Slices

### S1 — Model providers (endpoints AI)

Le runner (S5) a besoin de savoir **où** appeler les modèles. pacwai n'est
pas une gateway : il stocke la config des gateways externes.

- Migration 0003 : table `model_provider` — id `mp_`, `workspace_id` FK
  CASCADE **NULL = instance-level** (même pattern que `policy_definition`),
  `name`, `slug`, `is_default bool` (un par scope, demote+promote transaction
  comme M1), `base_url`, `api_key_encrypted bytea` (AES-256-GCM, clé =
  `PACWAI_SECRET_KEY` — même futur pattern que le token `repo`), `created_by`,
  `created_at`. UNIQUE (scope, slug).
- Résolution des runs de stage : l'agent porte seulement `model` (nom passé
  tel quel au gateway) ; le runner prend le provider `is_default` du scope de
  l'agent (ws → instance). Pas de mapping modèle pour ces runs pour l'instant ;
  la résolution des sessions interactives est décrite ci-dessous.
- API : instance admin `CRUD /instance/model-providers` ; ws admin
  `CRUD /workspaces/{ref}/model-providers` (override) ; les réponses ne
  contiennent jamais la clé en clair (uniquement `api_key_set bool`) ;
  PATCH `api_key` = rotation.
- Web : Instance → **AI providers** (liste, create/edit, clés stockées
  chiffrement sans affichage) + sélecteur « provider par défaut » dans
  Settings du workspace.
- Tests : isolation (provider ws invisible cross-ws, 404), clé jamais
  renvoyée dans une réponse, default unique par scope, rotation.

#### Extension multi-scopes et providers publics (migration 0013)

La configuration locale est disponible aux scopes **instance → workspace →
projet → user**. Une ligne `model_provider` est une définition complète locale
à un seul scope (toutes les colonnes de scope NULL = instance) ; `project_id`
et `owner_user_id` ont `ON DELETE CASCADE`, et au plus une colonne de scope est
renseignée. `provider_type` vaut `anthropic`, `openai`, `openai_compatible`
ou `other`. Le catalogue public expose des presets prêts à l'emploi :
Anthropic Claude, OpenAI, OpenRouter, Google Gemini, Mistral, Groq, plus une
configuration Custom/OpenAI Compatible avec URL libre. Les presets sont des
configurations locales créées par l'utilisateur, pas des secrets partagés. HTTP
et les hôtes privés/loopback sont acceptés pour les gateways auto-hébergés et le
développement local ; le MVP stocke seulement l'URL et ne la fetch pas.

Une clé est optionnelle à la création. Au PATCH, l'absence de `api_key` conserve
la clé, `api_key: ""` l'efface et une valeur non vide la rotate. Les réponses
ne contiennent jamais `api_key`, y compris après création, rotation ou override ;
seul le booléen `api_key_set` indique la présence d'une clé.

Les overrides de clé sont dans `model_provider_key_override`, liés à un
`provider_id` et à un scope, sans `name` ni `base_url`. Un override ne peut pas
remonter vers un scope moins spécifique que la définition. La résolution d'un
provider suit user → projet → workspace → instance ; un override `cleared`
arrête la remontée et signifie « pas de clé », sinon la clé la plus proche
remplace celle de la définition. Une ligne par `(provider_id, scope)` et une
constrainte XOR entre clé chiffrée et `cleared` évitent les états ambigus.
Tant qu'un override existe, `base_url` ne peut pas être modifié (409) : cela
évite de rediriger des clés personnelles vers un endpoint choisi par un admin
de scope inférieur. La suppression des overrides rouvre cette possibilité.

Les listes de gestion restent locales et réservées à leur admin (instance,
workspace, maintainer du projet, ou propriétaire pour user). Les vues
effectives sont lisibles par les membres du contexte et contiennent toutes les
définitions visibles, avec `origin_scope`, `inherited`, `api_key_set` (clé
effective), `key_source` et `is_effective_default`. Le provider par défaut
effectif est le default du scope le plus proche. Une définition héritée est
lecture seule : son nom et son URL ne peuvent pas être modifiés depuis un
scope enfant.

La migration `0015_provider_models` ajoute le catalogue manuel `models` à chaque
définition. Seule la définition locale administrable peut le remplacer via
`PUT /model-providers/{id}/models`; les IDs sont gérés sans découverte réseau.
La configuration OpenCode résultante est transportée par `PACWAI_OPENCODE_CONFIG`
et le préfixe `pacwai-` isole le catalogue des providers intégrés. Le contrat
complet, les validations et les vérifications OpenCode 2.6.6 sont détaillés dans
`docs/provider-models-plan.md`.

**Sécurité des providers dans les sessions :** `StartAgentSession` exige un provider default
effectif résolu et un modèle activé dans son catalogue. Il utilise alors la clé effective de ce
provider (définition ou override le plus proche) pour `PACWAI_PROVIDER_TOKEN` et génère la
configuration OpenCode correspondante. Le credential personnel `user_secret.provider` a été retiré
par la migration `0019` : seul le credential Git personnel est lu. En mode direct, une définition
keyless ou un override `cleared` reste une configuration explicite sans clé, sans repli. En mode
proxy, une définition keyless reste valide, mais un override `cleared` gagnant est refusé (409).
Les endpoints de vue effective exposent les métadonnées assainies, jamais le blob chiffré ni la clé en clair.

**Conséquence de confidentialité :** une clé instance/workspace/projet devient
lisible par l'utilisateur de session dans le pod (variable d'environnement et
processus du même UID), et donc par un agent compromis ou un prompt injecté.
L'override personnel reste la mitigation utilisateur ; `SessionEgressCIDRs`
borne les destinations, mais ne protège pas le gateway lui-même. La
configuration OpenCode ne contient que le placeholder `{env:PACWAI_PROVIDER_TOKEN}`.
Un montage Secret read-only ou un proxy de credentials reste un durcissement
ultérieur, pas une garantie du correctif actuel. Le gateway doit être joignable
depuis le pod via la politique d'egress des sessions.

### S2 — Migration 0004 : exécution + repos

- Tables du design §3 M2 : `run` (`run_`, seed_id, stage, attempt, status
  `pending|preparing|running|awaiting_approval|succeeded|failed|stopped|
  timeout`, k8s_namespace/pod, model, agent_id, output jsonb), `run_event`
  (append-only : `log|artifact|approval_request|approval_decision|error|
  stage_output`), `approval` (`appr_`, status, requested_by/decided_by,
  justification/decision_note, timeout_at), `repo` (ws-scoped :
  provider `gitea|github`, base_url, owner, name, token chiffré, UNIQUE
  (workspace, provider, owner, name)).
- API repos (ws admin) : `CRUD /workspaces/{ref}/repos` ; le token ne
  circule que dans la requête et la réponse ne porte que les métadonnées
  `repo` (write-only : aucune clé `token`, jamais le plaintext) ; link to
  project via `PATCH /projects/{id}` (`repo_url`, `repo_provider` — champs M1).
- Package `internal/provider` : interface `CreateRepo, CreateBranch, Push,
  CreatePR, ListPRs, SetStatus, Comment` ; impl **Gitea** + impl **mock**
  (`PACWAI_GIT_PROVIDER=mock`, in-memory) pour CI/dev/local.

### S3 — Scheduler

- Tick loop (`PACWAI_SCHEDULER_INTERVAL`, défaut 15 s) :
  - routines dues (`enabled`, `next_run_at <= now`) → `routine_run`
    (`pending → running → succeeded|failed|timeout|cancelled` ; `cancelled`
    via `overlap_policy=cancel_previous` ou stop de la routine),
    `overlap_policy` skip,
    `max_attempts`, `timeout_minutes`, recompute `next_run_at` ; une routine
    crée un seed depuis `prompt_md` (`routine_run.seed_id`).
  - seeds `queued` → dispatch à l'orchestrateur (S4).
- `routine_run` devient observable (la liste M1 était vide — scheduler M2).
- Stop idempotent : kill du pod + run `stopped` + seed `stopped`.

### S4 — Orchestrateur (engine 5 stages)

- Pour un seed `queued` : parcourir `ideate → plan → execute → review →
  merge` :
  - policy effective par stage (S1 M1) ; créer le run (attempt), seed
    `running` + `current_stage` ; dispatch runner (S5) ;
  - validation de l'artefact de sortie (schema JSON par stage) ;
  - `attempts > max_attempts` → seed `blocked` (`blocked_reason`), retry
    manuel maintainer ;
  - `review` + `requires_approval` → `approval` (pending, `timeout_at`) +
    seed `awaiting_approval` ; approved → stage suivant ;
    `changes_requested` → re-run du stage avec la note ; timeout → décision
    `timeout` (configurable : decline) ;
  - `ideate` approuvé → `specification` verrouillée (plus de PATCH spec,
    422) ;
  - `merge` succeeded → seed `merged`.
- Approvals API : liste en attente (ws), `POST /approvals/{id}/
  {approve|decline|changes_requested}` avec `decision_note`, contrôle
  `min_approvers` distincts + `min_approver_role` (rôle projet) +
  anti self-approval selon la rule.

### S5 — Runner (seam async, jetons GSA, K8s)

Découpé en sous-tranches (le design §6 « 3 phases » est respecté ; clone
réel + push/PR sont **S7**) :

- **S5-a — seam runner asynchrone + deadline par run** (livré) :
  `Runner.Start`/`Poll` (Outcome) ; deadline tamponnée à l'INSERT du run +
  sweep des runs dépassés → `timeout` (migration 0009). Le mock résout en
  intra-tick ; un vrai runner reste en vol jusqu'au poll suivant (site de
  poll unique dans `driveStage`).
- **S5-b' — jetons `gsa_` scopés run + endpoints internes de report**
  (livré) : le pod sandbox ne reçoit QU'un jeton éphémère `gsa_` (JWT HS256,
  claims `run_id`/`seed_id`/`project_id`/`stage`, TTL = deadline du run + 5 m
  — et non le « 1 h » du design qui supposait le timeout 30 m par défaut).
  `POST /api/v1/internal/runs/{run_id}/events` + `/artifact` : hors auth
  session (middleware `requireGSA`, Bearer `gsa_` uniquement), scope run
  verrouillé — un jeton du run A n'écrit jamais le run B. Le pod a **zéro**
  credential git / gateway (design §6 phase 2).
- **S5-c — runner K8s** (`PACWAI_RUNNER_MODE=mock|k8s`, défaut `mock` ; mode
  k8s sans kubeconfig joignable → erreur de démarrage explicite, jamais de
  fallback silencieux) : 1 pod par run — initContainer **prepare** (staging du
  contexte de stage : seed, specification, prompt) + container **agent**
  (stub MVP : pas de gateway AI en périmètre). Namespace
  `pacwai-{workspace-slug}` créé à la demande (slug K8s-safe : minuscules,
  `[a-z0-9-]`, ≤63, finissant alphanumérique) ; NetworkPolicy ingress
  deny-all + egress DNS + CIDRs opérateur (IPBlock, pas de FQDN).
  Orchestration restart-safe : coordonnées du pod dans
  `run.k8s_namespace`/`k8s_pod` (colonnes déjà présentes — **aucune
  migration**). Sous-tranches : **c1** mécanique (builders purs + Start/Poll,
  tests client-go `fake`, sans cluster — **livré**) ; **c2** secret-scan
  serveur du diff reporté (finalize — **livré**) ; **c3** images stub +
  vérification kind manuelle (**livré** : cluster jetable, scénarios A/B
  17/17 et 15/15). Le mode K8s réel reste testé manuellement (kind — CI
  sans cluster).

S5-c2 — secret-scan serveur (`internal/secretscan`, hook `runscan.go`) :
les lignes AJOUTÉES du diff reporté sont scannées avant acceptation
(lignes contexte/supprimées = contenu préexistant du repo, jamais
scannées) ; table MVP (aws_access_key, github_pat, private_key_pem
[PRIVATE uniquement], jwt, generic_assignment avec exclusion
placeholder insensible à la casse — match-then-filter, RE2 n'a pas de
lookahead) ; **redaction obligatoire** : un finding porte pattern+ligne,
jamais le texte apparié (l'event run_event copie `Error()` verbatim —
une fuite là serait une fuite de credential dans la timeline, pinned au
fragment près). **Invariant `run.output`** (revue fusionnée) : la
colonne n'est persistée que sur le chemin succès validé+scanné ; tout
autre résolution terminale (`failed` / `stopped` / `timeout`) la nullle
— le pod reporte via le chemin GSA AVANT tout verdict
(`ReportRunArtifact`, garde `status='running'`), donc un output de run
échoué est du contenu pod non scanné par définition (diff rejeté,
diff schema-invalide, ou pod crashé après report). Le sweep de deadline
tourne AVANT le drive dans le tick et ne peut pas scanner → fail-closed.
Le diagnostic vit dans `run_event` (canal log), pas dans un blob non
fiable. La couverture regression de ce câblage = scénario B kind
(manuel) — pas de harnais DB en test unitaire (pattern maison : seam
pur + E2E).

S5-c3 — hardening pod + images stub + vérification kind : buildPod émet
`PACWAI_STAGE` (le stub clef son contrat d'artefact) + securityContext
pod/conteneurs (runAsNonRoot, uid/gid/fsGroup 65534 nobody, drop ALL,
readOnlyRootFilesystem — l'emptyDir partagé est le seul chemin writable,
group-writable via FSGroup). Knob `PACWAI_K8S_STUB_EMIT_SECRET`
(stub-only, mort en S7, absent sauf activation explicite — pinned) :
le stub émet un diff porteur d'AKIA aux stages execute/merge → c'est
commençable que le scan serveur se vérifie E2E sur kind. Images
`deploy/images/` : `pacwai-prepare` (alpine, placeholder exit-0 prouvant
le cycle de vie init + le montage volume) et `pacwai-agent` (alpine +
`agent.sh` : events log + un artefact par stage via busybox wget,
reports jamais fatals — le moteur est le vérificateur). Vérification
kind (cluster jetable `pacwai-s5`, kind v0.29.0 / node v1.33.1) :
scénario A 17/17 — seed `merged` via 5 pods réels, namespace+label,
netpol forme conforme, init Completed, securityContext appliqué sur le
pod vivant, env = exactement GSA/API/RUN/STAGE, coordonnées DB, 10 logs
+ 5 artifacts ; scénario B 15/15 — scan E2E : `secret scan failed:
aws_access_key@L5` sans fragment, `run.output` NULL ×3, seed bloqué
après budget, ideate/plan intouchés, `blocked_reason` redacté.
**Correction (Deploy-1, 2026-12-18)** : kindnet *applique bien* les
NetworkPolicies (table nft `kindnet-network-policies` + file userspace
kindnetd ; bypass `meta skuid 0` pour le trafic root). L'enforcement a
été observé sur kind : un pod de run (uid 65534) voyait ses SYN droppés
(timeout) quand l'IP backend DNATée n'était pas dans les CIDRs egress,
tandis qu'un pod témoin root passait (skuid 0). Conséquence pour
`runner.k8s.egressCidrs` : quand `apiUrl` est un Service in-cluster, il
faut y inclure le **CIDR Pods du cluster** (ici `10.244.0.0/24`, pas le
bridge docker `172.19.0.0/16`) — kube-proxy DNAT le ClusterIP vers l'IP
du pod backend *avant* que la policy ne voie le paquet. Le RBAC runner
n'est plus un backlog : le chart fournit ClusterRole+ClusterRoleBinding
(`runner.rbac`, verbs namespaces/netpols/pods get/create/delete).

Follow-ups de revue S5-c1 (backlog, horodatés) :
- **AVANT S7 (requis)** : `sanitizeSlug` n'est pas injectif sur les slugs
  DB-legaux (`"ab"` vs `"ab-"` → même namespace) — perimètre d'impact
  aujourd'hui contenue (ingress deny-all + scope GSA), mais les Secrets
  repo de S7 escaladent. Fix : resserrer `slugRE` à la création (mig +
  validation org) ou queue de hash du slug brut dans `namespaceFor`.
- **AVANT S7 (requis)** : reaping des pods (fenêtre orpheline : pod créé +
  `SetRunPod` échoué → pod vivant hors run résolu) — le sweep de deadline
  résout le run mais pas le pod ; avec des credentials repo dans les pods,
  un run timout garderait la capacité de push.
- **c3 (prérequis)** : securityContext pod (runAsNonRoot, drop ALL,
  readOnlyRootFilesystem — couplé au choix d'image) + vérif RBAC
  (SelfSubjectAccessReview ou manuel kind : namespaces/netpols/pods
  get-create-delete) + confirmation que le CNI applique la NetworkPolicy
  (le fake clientset ne l'applique pas).
- Documenté acceptés : egress DNS 0.0.0.0/0:53 (tunneling DNS — à revisit
  avec l'agent réel), CIDRs opérateur all-ports, dérive NetworkPolicy non
  réconciliée (recrée uniquement si le namespace est supprimé), GSA via env
  var (hardening : Secret K8s).

### S6 — Mémoire projet & seed (service local dans la stack)

- Service **self-hosted dans la stack** : `TencentDB-Agent-Memory`
  (memory-core ; référence — mapping ACL/scopes, empreinte, PVC à
  valider au S0), derrière l'interface `internal/memory` (remplaçable).
  Déploiement K8s : **StatefulSet + PVC** (standalone mono-réplica,
  persistance des données) ; dev/démo : service compose + volume nommé.
  Ce n'est pas un « endpoint configuré dans l'agent » : pacwai
  provisionne, scope et supervise l'accès. Sa clé LLM propre
  (extraction mémoire) vient du `model_provider` (S1) — le pod agent
  reste sans clé.
- **Isolation par projet, stricte** : un namespace mémoire par projet
  (ACL « team »/scope ← `proj_{project_id}`) ; mémoire de seed imbriquée
  (`…/seed_{seed_id}`). Jamais de partage inter-projets — appliqué par
  credential, pas par convention.
- **Accès des agents sandboxés** : le runner émet par run un `gsa_`
  éphémère étendu (claims `{project_id, seed_id, run_id}`, TTL 1 h) que
  le service mémoire n'accepte que sur le namespace projet+seed du run ;
  NetworkPolicy agent : egress mémoire inclus (S5).
- **Usage par stage** : prepare injecte le contexte mémoire (projet +
  seed) ; l'agent lit/écrit sa mémoire de travail ; finalize valide et
  collecte. Mémoire projet = savoir durable (conventions, décisions,
  issues de PR passées), survit entre les seeds ; mémoire seed = savoir
  de travail, borné au seed.
- **Persistance & rétention** : données sur PVC ; mémoire projet = durée
  de vie du projet (GC du namespace à la suppression) ; mémoire seed GC
  au seed `closed` (rétention configurable). Digestion seed → projet au
  `merged` : voir décisions ouvertes.
- **Console** : page « Memory » par projet (lecture/recherche, purge —
  maintainer), minimal en M2.
- **Tests** : mémoire **mock** en CI/smoke (in-memory, même pattern que
  provider/runner mock) : matrice d'isolation inter-projets (token A
  refusé sur B), seed scopé dans son projet, GC au `closed` ;
  persistance PVC réelle testée manuellement (kind).

### S7 — Delivery Gitea

- Phase finalize : push de la branche + `CreatePR` + `SetStatus` +
  `Comment` (interface S2) ; `pr_url` stocké dans `run.output` et remonté
  sur le seed ; branches protectées, token scope `repository`.
- `merge` stage = PR approuvée côté Gitea (polling `ListPRs`) → seed
  `merged`.

### S8 — Timeline & console

- API : `GET /seeds/{id}/runs`, `GET /runs/{id}/events`, endpoints approvals
  (S4), `GET /approvals?status=pending`.
- **Livré (S8a+S8b)** : API nichée sous le projet —
  `GET /projects/{id}/seeds/{seedId}/runs`, `.../runs/{runId}/events`
  (pagination keyset `?after=`/`?limit=`, cap 500/1000) et
  `.../runs/{runId}/approvals` ; scan secret des payloads d'événements au
  write (review M-1) ; console : page Seed = timeline (runs par stage,
  événements, artefacts, approvals, auto-refresh tant qu'un run vit).
  Le lien PR attend S7 (pas de PR en MVP mock) ; la file approvals, les
  routines, les repos, les providers, la memory et les sessions restent
  à venir.
- Console :
  - **Seed detail** : timeline par stage (runs, événements, artefacts,
    lien PR), badges d'état M2 (`running`, `awaiting_approval`, `merged`) ;
  - **Approvals** : file en attente, approve/decline/changes_requested avec
    note ;
  - **Routines** : runs (non vides depuis S3) avec statut/erreur ;
  - **Repos** (ws) : liste, create, link projet ;
  - **AI providers** (S1) : instance + override ws.
  - **Memory** (projet) : lecture/recherche/purge (S6).
  - **Seed detail** : bouton « Open IDE » (S10) ; mode lecture seule pour
    les approbateurs sans rôle d'écriture.
  - **Sessions** (S11) : page par projet — liste, chat agent, fichiers,
    terminal PTY, « Open IDE » (S10), « Push to seed ».

### S9 — Vérification M2

- `smoke/smoke_m2.sh` (contrat M0/M1) : chaîne complète en mode mock —
  seed → 5 stages → approval → `merged` + PR mock ; routine → run → seed ;
  stop mid-run.
- Matrice approvals : `min_approvers` (1 puis 2), `min_approver_role`,
  self-approval refusée, `changes_requested` → retour stage, timeout.
- Matrice scheduler : overlap skip, max_attempts, timeout, recompute
  `next_run_at`.
- Matrice mémoire : isolation inter-projets (token A → refus B), seed
  scopé dans son projet, GC au `closed`, mock en smoke ; persistance PVC
  manuelle (kind).
- Matrice web IDE + PTY (S10) : token de session scopé (refus cross-session,
  révocation au stop), viewer lecture seule (IDE + PTY), idle kill,
  ré-attachement PTY.
- Matrice agent sessions (S11) : isolation projet, push draft → seed,
  stop/delete, viewers lecture seule.
- `go test` : orchestrateur (transitions, spec lock, attempts), scheduler
  (overlap/timeout), provider mock (parité interface), AES-GCM
  roundtrip + clé jamais dans les réponses.
- Playwright : timeline seed, file approvals, page repos, page providers.
- **Validation 2026-12-23** : smoke complet exécuté : instance locale fraîche,
  PostgreSQL jetable `pacwai_smoke`, runner mock et scheduler à 1 s —
  **391 assertions, 0 échec**. Les assertions provider ont été alignées sur
  le contrat « aucune clé provider en clair dans les réponses » et le registre
  Git admin-only. Cela ne valide pas les matrices IDE/PTY/PVC réelles listées
  ci-dessus ni le delivery Gitea réel.

### S10 — Web IDE & terminal (sessions, pattern GitSeed)

- **openvscode-server** (build OSS de VS Code) hébergé **par session**,
  jamais par utilisateur global : instance lancée à la demande depuis la
  console (« Open IDE »), dans le namespace `pacwai-{workspace-slug}`, sur
  le checkout du workspace de la session. La session est **liée à
  l'utilisateur créateur** (owner), pas au projet seul — les autres
  membres du projet ne la voient pas (404), comme les agents personnels.
- **Credentials de session** : la session interactive utilise le **PAT Git du user**
  (stocké chiffré, **write-only** — jamais renvoyé par l'API, révoqué au
  stop/delete) et la configuration du provider default résolu pour le contexte
  du projet. Le secret personnel `user_secret.provider` a été supprimé ; les
  clés provider proviennent uniquement des définitions/overrides effectifs. Les
  commits et PR de la session sortent au nom du user. Distinction clé du modèle :
  les **runs de stage** restent zéro credential (agent non fiable, S5) ; la
  session interactive est le travail du user, pas de l'agent.
- **Profil VS Code préconfiguré** : extensions + `settings.json` par
  user (table dédiée), appliqués au lancement de openvscode-server
  (install des extensions via CLI au boot du container) ; image de base
  avec un set commun d'extensions, profil user en overlay.
- **Proxy par le control plane** : `/api/v1/vscode/{session_id}`
  (HTTP + WebSocket, sub-resources comprises : scripts, WASM, workers,
  extensions) — openvscode-server utilise ce préfixe comme
  `--server-base-path`, donc ses assets absolus restent sous la route.
  L'accès est gated par un **cookie HttpOnly cryptographique par session**
  (claims `{session_id, project_id, user_id}`, révocable au stop/delete),
  distinct du cookie de login, mais les routes IDE exigent aussi une
  session de login valide, un utilisateur actif et les appartenances
  workspace/projet ; le handshake authentifié pose le cookie IDE et
  retourne une URL relative, jamais le token dans l'URL console.
- **Terminal PTY** : WebSocket par session vers le PTY du container
  (l'UI du CLI agent elle-même : OpenCode, Claude Code, …) ; PTY live
  ré-attachable (survit au départ du navigateur), transcript écrit,
  viewers en lecture seule (regardent, ne tapent pas).
- **Cycle de vie** : idle timeout (kill défaut 30 min) + TTL ; instances
  jetables — le repo reste la source de vérité (finalize pousse), l'IDE
  n'est qu'une vue de travail.
- **Sandbox** : le container session n'a pas le token repo du workspace ; il
  reçoit le PAT Git du user et la configuration du provider default résolu
  (ci-dessus). Le run conserve sa NetworkPolicy ; les destinations egress
  supplémentaires des sessions (git/provider) sont dans une policy additive
  limitée aux pods `app=pacwai-session`.
- **Tests** : token A (projet A) refusé sur la session B ; token révoqué
  au stop ; viewer lecture seule (IDE + PTY) ; idle kill ; ré-attachement
  PTY ; proxy + matrice d'accès en smoke.

### S11 — Agent sessions (agent de code personnel, web UI)

- **Sessions interactives** par projet : chat avec un agent de code
  (`POST /projects/{id}/agent-sessions` : agent, runtime, provider/modèle
  (S1), repo + ref optionnels, titre, `is_saved`, message initial,
  `propose_seeds`) — l'agent « personnel » du développeur, distinct des
  stages de seed.
- **Liée à l'utilisateur** : la session appartient à son créateur
  (user_id) — owner-only par défaut (invariant « le domaine personnel
  suit l'user », comme les agents personnels) ; le push-to-seed rend
  l'œuvre visible côté projet, pas la session.
- **Migrations 0010 et 0019** : `agent_session` (id `ses_`, user_id FK, project_id
  FK, agent_id, ref, status, saved bool, timestamps), `user_secret`
  (user_id FK, token_encrypted bytea, UNIQUE (user_id, kind), AES-256-GCM comme
  model_provider), `vscode_profile` (user_id PK, extensions jsonb,
  settings jsonb). La migration `0019` supprime les lignes `kind='provider'`
  sans déchiffrer leurs blobs et restreint `user_secret.kind` à `git` : le
  credential personnel restant est le PAT Git. La migration 0012 ajoute
  `users.preferred_agent` (`opencode` par défaut, allow-list du runtime pour les
  sessions). La préférence est injectée dans le pod puis validée par l'entrypoint
  de l'image de session ; OpenCode est le seul runtime du MVP.
  (Numérotation : 0006 = scheduler (S3), 0007 = approvals, 0008 =
  garde live-runs (S4), 0009 = deadline des runs (S5) ; le 0005 d'origine
  reste libre — les numéros n'ont pas besoin d'être contigus et le loader
  de migrations refuse les doublons.)
- **Workspace par session** : container dédié (clone à la ref), listing /
  lecture / écriture / suppression de fichiers + discard des changements
  via API ; éditeur web + terminal via S10.
- **Push vers un seed** : `POST /{id}/push/draft` (diff) puis
  `POST /{id}/push` → crée ou rattache un seed (titre, summary,
  acceptance criteria) — le travail interactif entre dans le pipeline
  approuvé.
- **Cycle** : liste (`saved_only`, `limit`), get, PATCH (titre / save /
  agent), stop (tue le container), delete ; transcripts PTY conservés.
- **Console** : page « Sessions » par projet — liste, chat, fichiers,
  terminal, « Open IDE » (S10), « Push to seed » ; page profil
  « Mes credentials » (PAT Git uniquement, ajout/révocation, **write-only** :
  l'état affiché est « enregistré » / « révoqué », jamais le token) +
  préférence de compte « agent préféré » (OpenCode pour le MVP,
  propagée au pod) + « Mon VS Code » (extensions, settings).
- **Tests** : isolation projet (session A invisible de B, 404), isolation
  owner (session d'un autre user → 404 même maintainer), viewers lecture
  seule, push draft → seed, stop/delete, transcript PTY, credentials user
  jamais dans les réponses API.
- **Attribution** : pattern inspiré de GitSeed (Apache-2.0) —
  implémentation originale, aucun code copié (NOTICE inchangé).

### S12 — Observabilité (métriques, logs, traces)

- **Prometheus** : `GET /metrics` (même mux, path interne documenté) —
  client_golang : métriques RED par route (histogram de durée, in-flight,
  codes de statut), compteurs domaine (seeds par statut, runs, approvals,
  routines), runtime Go. Chart : annotations de scrape K8s.
- **Logs configurables** : `PACWAI_LOG_FORMAT=text|json` (défaut `text`,
  `json` pour la prod), `PACWAI_LOG_LEVEL=debug|info|warn|error`, sink
  `PACWAI_LOG_SYSLOG=1` (syslog RFC 5424) sinon stderr. `log/slog` déjà
  en place — c'est du câblage de config.
- **Traces OpenTelemetry (opt-in)** : `PACWAI_OTEL=1` + variables
  standard `OTEL_EXPORTER_OTLP_ENDPOINT` / `OTEL_SERVICE_NAME` —
  instrumentation chi (span par requête, propagation W3C), pgx (spans
  SQL), phases du runner (spans prepare/agent/finalize). SDK OTel Go,
  exporter OTLP ; **désactivé par défaut** — zéro trafic réseau quand
  off (le « pas de call-home » reste vrai).
- **Chart** : values `observability.*` (annotations scrape, activer
  OTel).
- **Tests** : `/metrics` expose les compteurs attendus ; logs `json`
  parsables ; spans émis en mode OTel (exporter stdout en CI).

## Conventions (reprises M0/M1)

- Scope ws par path `{ref}` ; 404 = hors périmètre / pas de fuite ;
  409 = pas de contexte / état invalide ; 422 = contrainte domaine ;
  403 = autorisé à voir, pas à faire.
- Services dans `internal/domain` ; runner dans `internal/runner`,
  providers dans `internal/provider` ; secrets chiffrés AES-256-GCM,
  jamais logués, jamais en réponse API, **write-only** : le plaintext ne
  circule que dans la requête, la réponse ne porte que les métadonnées
  (`secret`, `repo`, `project_repo`) sans clé `token`.
- **Credentials write-only (slice préalable)** : tous les credentials Git et
  tous les PAT — y compris les PAT API/CLI `pac_…` — sont write-only. La
  création de nouveaux PAT API est **désactivée** dans le MVP :
  `POST /api/v1/pats` répond `409 conflict` avec le message stable
  « PAT creation is disabled; existing tokens remain valid and provisioning is
  handled out of band » (pour tout body, valide, vide, malformé ou à champ
  inconnu), sans insérer de ligne ni générer de token ; un appel non
  authentifié reste `401`. Les PAT **existants** demeurent valides pour
  l'authentification, listables en métadonnées et révocables. Le
  provisioning de nouveaux PAT se fera **hors bande** (follow-up, hors de ce
  slice) ; `auth.GeneratePAT` reste la primitive de ce provisioning.
- **Validation UI du slice (2026-12-23)** : smoke Playwright manuel contre
  Vite (`npm run dev -- --host 127.0.0.1 --port 5173`) avec réponses API
  mockées en métadonnées seules. `/profile` ne propose ni création de PAT ni
  reveal/copie ; les modales de création/rotation Git utilisent des champs
  `password` sans plaintext ni ciphertext affiché.
- CI : pas de cluster K8s ni de Gitea → tout en mode mock ; les modes réels
  sont testés manuellement (kind + Gitea de démo).

## Décisions ouvertes (trancher au S0 de M2)

1. ~~Client K8s : `client-go` ou API REST directe~~ → **tranché (S5-c1) :
   `client-go` v0.37.1** (fake clientset testable hors cluster, typage
   complet, house pattern).
2. ~~Format du token `gsa_`~~ → **tranché (S5-b') : JWT HS256 compact**
   (claims typ/run_id/seed_id/project_id/stage, exp requis) ; TTL =
   deadline du run + 5 m (pas « 1 h » — aligné sur le timeout réel) ;
   middlewares internes dédiés (`requireGSA`), scope run verrouillé.
3. Multi-gateways : S1 part sur un provider `is_default` par scope ;
   l'ajout d'un `model_provider_id` sur l'agent n'est prévu que si un cas
   réel apparaît (YAGNI).
4. `kind` en CI (e2e K8s réel) : coûteux — à activer seulement si le mode
   mock couvre déjà la chaîne (objectif).
5. Mémoire : valider `TencentDB-Agent-Memory` au S0 (mapping ACL
   projet/seed, footprint du standalone + PVC, clé LLM d'extraction) vs
   alternative (ex. pgvector) ; digestion seed → projet au `merged`
   (auto ou manuelle) ; quotas par projet.
6. Répercuter la mémoire (S6) dans `design.md` §6–§7 au S0.
7. Cycle de vie `DeleteTeam` : les projets d'une équipe supprimée
   actuellement disparaissent en cascade (`project.team_id` ON DELETE
   CASCADE) — envisager réaffectation des projets vers une autre équipe
   de le workspace avant suppression, ou interdiction si projets non vides.
