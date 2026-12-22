const BASE = '/api/v1'

export class ApiError extends Error {
  status: number
  code: string
  constructor(status: number, code: string, message: string) {
    super(message)
    this.status = status
    this.code = code
  }
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const res = await fetch(`${BASE}${path}`, {
    credentials: 'same-origin',
    headers: { 'Content-Type': 'application/json', ...(init?.headers || {}) },
    ...init,
  })
  if (res.status === 204) return undefined as T
  const body = await res.json().catch(() => ({}))
  if (!res.ok) {
    const e = (body || {}).error || {}
    throw new ApiError(res.status, e.code || 'error', e.message || res.statusText)
  }
  return body as T
}

const get = <T>(p: string) => request<T>(p)
const post = <T>(p: string, data?: unknown) =>
  request<T>(p, { method: 'POST', body: data === undefined ? undefined : JSON.stringify(data) })
const patch = <T>(p: string, data?: unknown) =>
  request<T>(p, { method: 'PATCH', body: JSON.stringify(data) })
const put = <T>(p: string, data?: unknown) =>
  request<T>(p, { method: 'PUT', body: JSON.stringify(data) })
const del = <T>(p: string) => request<T>(p, { method: 'DELETE' })

/**
 * `?path=…` only when a path was given: a root listing/write must stay
 * query-free so the server sees the same request the caller intended.
 */
const fileQuery = (path?: string) => (path ? `?path=${encodeURIComponent(path)}` : '')

// ---------- types ----------

export interface User {
  id: string
  email: string
  display_name: string
  org_role: string
  status: string
  preferred_agent: string
  created_at: string
}

export interface Workspace {
  id: string
  slug: string
  name: string
  status: string
  settings?: WorkspaceSettings
  created_by: string | null
  created_at: string
}

export interface WorkspaceWithRole {
  workspace: Workspace
  role: string
  team_count: number
  member_count: number
}

export interface Team {
  id: string
  workspace_id: string
  slug: string
  name: string
  created_by: string | null
  created_at: string
  member_count?: number
}

export interface TeamForUser {
  team: Team
  role: string
}

export interface Member {
  user_id: string
  email: string
  display_name: string
  role: string
  source: string
}

export interface Pat {
  id: string
  user_id: string
  name: string
  token?: string
  expires_at: string | null
  created_at: string
}

export type SecretKind = 'git' | 'provider'

export interface UserSecret {
  id: string
  user_id: string
  kind: SecretKind
  created_at: string
  updated_at: string
}

export interface SsoBinding {
  id: string
  workspace_id: string
  group_claim: string
  team_id: string | null
  role: string
  created_at: string
}

// ---------- M1 domain types ----------

export interface Project {
  id: string
  workspace_id: string
  team_id: string
  name: string
  slug: string
  repo_url?: string
  repo_provider?: string
  visibility: string
  created_by: string | null
  created_at: string
}

export interface ProjectWithRole {
  project: Project
  role: string
}

export interface Agent {
  id: string
  workspace_id: string | null
  name: string
  description: string
  model: string
  system_prompt: string
  tool_config?: unknown
  owner_user_id: string | null
  created_by: string | null
  created_at: string
}

export interface Skill {
  id: string
  workspace_id: string | null
  slug: string
  name: string
  description: string
  body_md: string
  owner_user_id: string | null
  archived_at?: string
  created_by: string | null
  created_at: string
}

export interface PolicyDefinition {
  id: string
  workspace_id: string | null
  name: string
  slug: string
  is_default: boolean
  created_by: string | null
  created_at: string
}

export interface Policy {
  id: string
  policy_definition_id: string
  project_id: string | null
  stage: string
  agent_id?: string | null
  enabled?: boolean | null
  requires_approval?: boolean | null
  min_approvers?: number | null
  min_approver_role?: string | null
  allow_auto_approve?: boolean | null
  allow_self_approval?: boolean | null
  max_attempts?: number | null
  timeout_minutes?: number | null
}

export interface ResolvedStage {
  stage: string
  rule: Policy
  inherited: boolean
}

export interface BundleStage {
  stage: string
  rule: Policy | null
}

export type ProviderType = 'anthropic' | 'openai' | 'openai_compatible' | 'other'
export type ProviderScope = 'instance' | 'workspace' | 'project' | 'user'

export interface ProviderModel {
  id: string
  enabled: boolean
  is_default: boolean
}

export interface ModelProvider {
  id: string
  workspace_id: string | null
  project_id: string | null
  owner_user_id: string | null
  name: string
  slug: string
  provider_type: ProviderType
  is_default: boolean
  base_url: string
  models: ProviderModel[]
  api_key_set: boolean
  created_by: string | null
  created_at: string
}

export interface ModelProviderPreset {
  id: string
  name: string
  slug: string
  provider_type: ProviderType
  base_url: string
}

export interface EffectiveModelProvider extends ModelProvider {
  origin_scope: ProviderScope
  inherited: boolean
  is_effective_default: boolean
  key_source: 'own' | 'override' | 'inherited' | 'none'
}

export interface ProviderModelsResponse {
  model_provider: ModelProvider
  models: ProviderModel[]
  default_model: string
}

/**
 * Success reply of POST /model-providers/{id}/models/discover. The backend
 * proxy fetches the provider's upstream model list: `models` carries the
 * sanitized upstream IDs (trimmed, deduped, discovery order kept); `skipped`
 * counts IDs the server rejected or saw twice; `truncated` reports that the
 * upstream list held more results than the reply could carry.
 */
export interface ProviderModelsDiscoveryResponse {
  models: string[]
  skipped: number
  truncated: boolean
}

/**
 * Create payload for a local provider definition. Every endpoint field is
 * optional because a preset-only create is valid: the server resolves
 * name/slug/base_url/provider_type from the public catalog (`preset`) and
 * stores an absent `api_key` as a keyless provider. A custom endpoint sends
 * name/slug/base_url/provider_type explicitly.
 */
export interface ProviderInput {
  /** Public catalog ID from api.providers.presets.list; 'custom' = caller-supplied. */
  preset?: string
  name?: string
  /** Immutable once created — it anchors later project references. */
  slug?: string
  provider_type?: ProviderType
  base_url?: string
  /** Optional at creation; omit it rather than sending an empty secret. */
  api_key?: string
  is_default?: boolean
}

export interface ProviderKeyOverrideInput {
  api_key?: string
  cleared?: boolean
}

export interface ProviderKeyOverride {
  provider_id: string
  workspace_id?: string | null
  project_id?: string | null
  owner_user_id?: string | null
  cleared: boolean
  api_key_set: boolean
}

/**
 * Route anchor and, for a personal override, the resolution context. `ref` is
 * the workspace slug/project id used by workspace/project routes. The
 * `projectId`/`workspace` fields are sent as query parameters on /me routes so
 * a user can override a key for a provider visible in that context.
 */
export interface ProviderOverrideOptions {
  ref?: string
  projectId?: string
  workspace?: string
}

export interface Seed {
  id: string
  project_id: string
  title: string
  body_md: string
  specification?: string
  current_stage?: string
  status: string
  blocked_reason?: string
  policy_definition_id?: string
  started_by?: string
  created_by: string | null
  created_at: string
  updated_at: string
}

export interface SeedTask {
  id: string
  seed_id: string
  title: string
  description: string
  status: string
  agent_id?: string
  position: number
  created_by: string | null
  created_at: string
  updated_at: string
}

export interface Routine {
  id: string
  workspace_id: string
  project_id?: string
  name: string
  slug: string
  cron: string
  prompt_md: string
  agent_id: string
  max_cost_per_run?: number
  overlap_policy: string
  max_attempts: number
  timeout_minutes: number
  enabled: boolean
  next_run_at?: string | null
  consecutive_failures: number
  created_by: string | null
  created_at: string
}

export interface RoutineRun {
  id: string
  routine_id: string
  status: string
  seed_id?: string
  started_at?: string
  finished_at?: string
  error?: string
}

// ---------- M2 execution types (S8 timeline) ----------

export interface Run {
  id: string
  seed_id: string
  stage: string
  attempt: number
  status: string
  k8s_namespace?: string | null
  k8s_pod?: string | null
  model?: string | null
  agent_id?: string | null
  started_at?: string | null
  finished_at?: string | null
  // Non-NULL only on scan-validated succeeded runs (the run.output
  // invariant): failed/stopped/timeout runs carry NULL and their
  // diagnostics live in the run events instead.
  output?: Record<string, unknown> | null
  created_at: string
}

export interface RunEvent {
  id: number
  run_id: string
  kind: string
  // Free-form per kind (log/stage_output: {message}; error: {error};
  // artifact: the artefact map; approval_*: decision fields).
  payload?: Record<string, unknown> | null
  created_at: string
}

export interface RunApproval {
  id: string
  run_id: string
  stage: string
  status: string
  requested_by?: string | null
  decided_by?: string | null
  justification?: string | null
  decision_note?: string | null
  decided_at?: string | null
  timeout_at: string
}

export interface AgentSession {
  id: string
  user_id: string
  project_id: string
  agent_id: string | null
  title: string
  ref: string | null
  status: string
  saved: boolean
  /** True when the session workspace lives on the (user, project) PVC. */
  persistent_storage: boolean
  /** Effective PVC size as a Kubernetes quantity; null for emptyDir sessions. */
  storage_size: string | null
  k8s_namespace?: string | null
  k8s_pod?: string | null
  created_at: string
  updated_at: string
}

/**
 * POST /projects/{id}/agent-sessions body. `persistent_storage` and
 * `storage_size` are optional: absent or false keeps the historic emptyDir
 * session, true mounts the ReadWriteOnce PVC for the (user, project) pair —
 * only while an instance admin has enabled persistent storage. An absent
 * `storage_size` makes the server apply the admin minimum
 * (`min_storage_size`); an explicit size must stay within the admin
 * [min_storage_size, max_storage_size] range; an explicit null travels
 * verbatim. Omitted fields stay absent on the wire — the client never
 * injects defaults.
 */
export interface SessionCreateInput {
  title: string
  ref?: string
  persistent_storage?: boolean
  /** Kubernetes quantity, e.g. "10Gi"; omit to use the admin minimum. */
  storage_size?: string | null
}

export interface WorkspaceSettings {
  default_policy_definition_id: string | null
}

/**
 * GET/PUT /instance/settings/session-storage (instance admin) — exactly
 * {enabled, min_storage_size, max_storage_size}. The initial/disabled shape
 * is {enabled:false, min_storage_size:null, max_storage_size:null}; an
 * enabled setting carries two positive Kubernetes quantities with
 * min_storage_size <= max_storage_size, enforced server-side. PUT is an
 * atomic full replacement: disabling sends false with both bounds null and
 * never resizes or removes existing PVCs — it only refuses new persistent
 * starts until re-enabled with explicit bounds.
 */
export interface InstanceSessionStorageSettings {
  enabled: boolean
  min_storage_size: string | null
  max_storage_size: string | null
}

/**
 * GET/PUT /instance/settings/git-clone (instance admin) — exact canonical
 * hosts ("host" or "host:port") that may receive the personal PAT over
 * HTTPS. No wildcards or suffixes; an empty list is a valid fail-closed
 * replacement. PUT replaces the whole list atomically.
 */
export interface InstanceGitCloneSettings {
  allowed_hosts: string[]
}

// ---------- S11b session workspace types ----------

/**
 * One entry of a session workspace listing — the wire shape of
 * internal/models.SessionFileEntry. `dir` separates directories from files;
 * paths are workspace-relative ("notes/hello.txt"), so an entry can be fed
 * straight back to the read/write/delete endpoints.
 */
export interface SessionWorkspaceEntry {
  path: string
  dir: boolean
  size: number
}

/** A UTF-8 text file in the session workspace (read and write payloads). */
export interface SessionWorkspaceFile {
  path: string
  content: string
  size: number
}

/**
 * Owner-reviewed capture of a session's workspace diff — the wire shape of
 * internal/models.SessionDraft. The diff is bounded server-side; `seed_id` is
 * set once the capture has been pushed to a seed.
 */
export interface SessionDraft {
  diff: string
  seed_id?: string | null
  updated_at?: string | null
}

/**
 * POST /push body. Only the fields the caller supplies are sent: the client
 * adds no defaults, so an omitted optional field stays absent on the wire.
 */
export interface SessionPushData {
  title: string
  summary?: string
  acceptance_criteria?: string
  seed_id?: string
  policy_definition_id?: string
}

// ---------- Git repository registry types (workspace repos, project links) ----------

/** Declared capability of a repository credential: read or read_write. */
export type RepoAccess = 'read' | 'read_write'

/**
 * Per-stage access matrix of a workspace repo. A stage absent from the
 * matrix is denied (fail-closed). PATCH /repos/{id} replaces the matrix
 * atomically and may carry a sparse subset of the five stages.
 */
export type StagePermissions = Partial<
  Record<'ideate' | 'plan' | 'review' | 'execute' | 'merge', RepoAccess>
>

/** Which credential a project link resolves to: the workspace token or a project override. */
export type RepoCredentialSource = 'workspace' | 'project'

/**
 * Sanitized workspace-registry row: metadata and presence flags only. List
 * and GET rows never carry a plaintext token or an encrypted credential
 * blob — the token is echoed once on the create/rotate response only.
 * Override state belongs exclusively to project links, never the registry.
 */
export interface Repo {
  id: string
  workspace_id: string
  provider: string
  base_url: string
  owner: string
  name: string
  /** Declared capability of the inherited workspace credential. */
  token_access: RepoAccess
  stage_permissions: StagePermissions
  token_set: boolean
  created_by: string | null
  created_at: string
}

/**
 * Sanitized project-link row: the registry metadata plus the link state.
 * `id` is the repo ID (there is no separate repo_id); `source` names the
 * credential the link resolves to. The override fields appear only here.
 */
export interface ProjectRepo extends Repo {
  project_id: string
  source: RepoCredentialSource
  override_token_set: boolean
  /** Present only when an override exists (override_token_set = true). */
  override_token_access?: RepoAccess
}

/**
 * POST /workspaces/{ref}/repos body. `token` travels in the JSON body only
 * and is shown once in the create response; later reads expose `token_set`.
 * Stage permissions are not settable at creation — they are replaced
 * atomically through PATCH /repos/{id}.
 */
export interface RepoInput {
  provider: string
  base_url: string
  owner: string
  name: string
  token: string
  /** Caps the inherited workspace credential; server default when absent. */
  token_access?: RepoAccess
}

/**
 * PATCH /repos/{id} body. `stage_permissions` replaces the whole matrix
 * atomically (absent = unchanged); `token` rotates the workspace credential
 * and its value is returned once.
 */
export interface RepoPatch {
  base_url?: string
  token?: string
  token_access?: RepoAccess
  stage_permissions?: StagePermissions
}

/** PUT /projects/{id}/repos/{repoId}/token body — create or replace an override. */
export interface ProjectRepoTokenInput {
  token: string
  token_access: RepoAccess
}

// ---------- auth ----------

export interface MeResponse {
  user: User
  workspaces: WorkspaceWithRole[]
  teams: TeamForUser[]
}

function providerOverridePath(
  scope: ProviderScope,
  id: string,
  options?: ProviderOverrideOptions,
): string {
  const ref = scope === 'workspace'
    ? options?.ref ?? options?.workspace ?? ''
    : scope === 'project'
      ? options?.ref ?? options?.projectId ?? ''
      : ''
  const path = scope === 'instance'
    ? `/instance/model-providers/${id}/key-override`
    : scope === 'workspace'
      ? `/workspaces/${ref}/model-providers/${id}/key-override`
      : scope === 'project'
        ? `/projects/${ref}/model-providers/${id}/key-override`
        : `/me/model-providers/${id}/key-override`
  if (scope !== 'user') return path

  const query = new URLSearchParams()
  if (options?.projectId) query.set('project_id', options.projectId)
  else if (options?.workspace) query.set('workspace', options.workspace)
  const encoded = query.toString()
  return encoded ? `${path}?${encoded}` : path
}

export const api = {
  register: (data: { email: string; password: string; display_name: string }) =>
    post<{ user: User }>('/auth/register', data),
  login: (data: { email: string; password: string }) =>
    post<{ user: User }>('/auth/login', data),
  logout: () => post<{ ok: boolean }>('/auth/logout'),
  me: () => get<MeResponse>('/me'),

  account: {
    patch: (data: { preferred_agent: string }) =>
      patch<{ user: User }>('/me', data),
  },

  secrets: {
    list: () => get<{ secrets: UserSecret[] }>('/me/secrets'),
    create: (data: { kind: SecretKind; token: string }) =>
      post<{ secret: UserSecret; token: string }>('/me/secrets', data),
    delete: (kind: SecretKind) => del<void>(`/me/secrets/${kind}`),
  },

  pats: {
    list: () => get<{ pats: Pat[] }>('/pats'),
    create: (data: { name: string; expires_in_days: number }) =>
      post<Pat>('/pats', data),
    delete: (id: string) => del<{ ok: boolean }>(`/pats/${id}`),
  },

  workspaces: {
    mine: () => get<{ workspaces: WorkspaceWithRole[] }>('/workspaces'),
    instanceList: () => get<{ workspaces: Workspace[] }>('/instance/workspaces'),
    create: (data: { slug: string; name: string }) =>
      post<{ workspace: Workspace }>('/instance/workspaces', data),
    get: (ref: string) => get<{ workspace: Workspace; role: string }>(`/workspaces/${ref}`),
    patch: (ref: string, data: { name?: string; status?: string; settings?: WorkspaceSettings }) =>
      patch<{ workspace: Workspace }>(`/workspaces/${ref}`, data),

    members: {
      list: (ref: string) => get<{ members: Member[] }>(`/workspaces/${ref}/members`),
      add: (ref: string, data: { email: string; role: string }) =>
        post<{ member: Member }>(`/workspaces/${ref}/members`, data),
      patch: (ref: string, userId: string, role: string) =>
        patch<{ ok: boolean }>(`/workspaces/${ref}/members/${userId}`, { role }),
      remove: (ref: string, userId: string) =>
        del<{ ok: boolean }>(`/workspaces/${ref}/members/${userId}`),
    },

    teams: {
      list: (ref: string) => get<{ teams: Team[] }>(`/workspaces/${ref}/teams`),
      create: (ref: string, data: { slug: string; name: string }) =>
        post<{ team: Team }>(`/workspaces/${ref}/teams`, data),
    },

    bindings: {
      list: (ref: string) => get<{ bindings: SsoBinding[] }>(`/workspaces/${ref}/sso-bindings`),
      add: (ref: string, data: { group_claim: string; role: string; team_id?: string | null }) =>
        post<{ binding: SsoBinding }>(`/workspaces/${ref}/sso-bindings`, data),
      remove: (ref: string, id: string) =>
        del<{ ok: boolean }>(`/workspaces/${ref}/sso-bindings/${id}`),
    },
  },

  teams: {
    get: (id: string) => get<{ team: Team; role: string }>(`/teams/${id}`),
    patch: (id: string, name: string) => patch<{ team: Team }>(`/teams/${id}`, { name }),
    delete: (id: string) => del<{ ok: boolean }>(`/teams/${id}`),
    members: {
      list: (id: string) => get<{ members: Member[] }>(`/teams/${id}/members`),
      add: (id: string, data: { email: string; role: string }) =>
        post<{ member: Member }>(`/teams/${id}/members`, data),
      patch: (id: string, userId: string, role: string) =>
        patch<{ ok: boolean }>(`/teams/${id}/members/${userId}`, { role }),
      remove: (id: string, userId: string) =>
        del<{ ok: boolean }>(`/teams/${id}/members/${userId}`),
    },
  },

  instance: {
    users: () => get<{ users: User[] }>('/instance/users'),
    createUser: (data: {
      email: string
      password: string
      display_name: string
      org_role: string
    }) => post<{ user: User }>('/instance/users', data),
    patchUser: (id: string, data: { org_role?: string; status?: string }) =>
      patch<{ ok: boolean }>(`/instance/users/${id}`, data),
    policyDefs: {
      list: () => get<{ policy_definitions: PolicyDefinition[] }>('/instance/policy-definitions'),
      create: (data: { name: string; slug: string; is_default?: boolean }) =>
        post<{ policy_definition: PolicyDefinition }>('/instance/policy-definitions', data),
    },
    providers: {
      list: () => get<{ model_providers: ModelProvider[] }>('/instance/model-providers'),
      create: (data: ProviderInput) =>
        post<{ model_provider: ModelProvider }>('/instance/model-providers', data),
    },

    // Instance admin settings: dedicated routes only, no generic key/value
    // API. Both routes sit behind requireInstanceAdmin on the server.
    // get/put relay the settings object verbatim — false and null bounds
    // included — never dropping keys or coercing the payload.
    sessionStorage: {
      get: () => get<InstanceSessionStorageSettings>('/instance/settings/session-storage'),
      put: (data: InstanceSessionStorageSettings) =>
        put<InstanceSessionStorageSettings>('/instance/settings/session-storage', data),
    },
    gitClone: {
      get: () => get<InstanceGitCloneSettings>('/instance/settings/git-clone'),
      /** `allowed_hosts` replaces the list atomically — an empty array is valid. */
      put: (data: InstanceGitCloneSettings) =>
        put<InstanceGitCloneSettings>('/instance/settings/git-clone', data),
    },
  },

  projects: {
    list: (ref: string) => get<{ projects: ProjectWithRole[] }>(`/workspaces/${ref}/projects`),
    create: (ref: string, data: { team_id: string; name: string; slug: string }) =>
      post<{ project: Project }>(`/workspaces/${ref}/projects`, data),
    get: (id: string) => get<{ project: Project; role: string }>(`/projects/${id}`),
    patch: (id: string, data: { name?: string; repo_url?: string; repo_provider?: string; visibility?: string }) =>
      patch<{ project: Project }>(`/projects/${id}`, data),
    delete: (id: string) => del<{ ok: boolean }>(`/projects/${id}`),
    members: {
      list: (id: string) => get<{ members: Member[] }>(`/projects/${id}/members`),
      add: (id: string, data: { email: string; role: string }) =>
        post<{ member: Member }>(`/projects/${id}/members`, data),
      patch: (id: string, userId: string, role: string) =>
        patch<{ ok: boolean }>(`/projects/${id}/members/${userId}`, { role }),
      remove: (id: string, userId: string) =>
        del<{ ok: boolean }>(`/projects/${id}/members/${userId}`),
    },
  },

  agentSessions: {
    list: (projectId: string) =>
      get<{ sessions: AgentSession[] }>(`/projects/${projectId}/agent-sessions`),
    create: (projectId: string, data: SessionCreateInput) =>
      post<{ session: AgentSession }>(`/projects/${projectId}/agent-sessions`, data),
    get: (projectId: string, id: string) =>
      get<{ session: AgentSession }>(`/projects/${projectId}/agent-sessions/${id}`),
    patch: (projectId: string, id: string, data: { title?: string; saved?: boolean; agent_id?: string }) =>
      patch<{ session: AgentSession }>(`/projects/${projectId}/agent-sessions/${id}`, data),
    start: (projectId: string, id: string) =>
      post<{ session: AgentSession }>(`/projects/${projectId}/agent-sessions/${id}/start`),
    stop: (projectId: string, id: string) =>
      post<{ session: AgentSession }>(`/projects/${projectId}/agent-sessions/${id}/stop`),
    delete: (projectId: string, id: string) =>
      del<void>(`/projects/${projectId}/agent-sessions/${id}`),
    openIde: (projectId: string, id: string) =>
      post<{ url: string }>(`/projects/${projectId}/agent-sessions/${id}/open-ide`),

    // S11b — owner-only workspace files and push-to-seed. Every call stays
    // scoped by session id (the server 404s a foreign session) and no call
    // carries credentials in the URL: the file path travels as an encoded
    // query parameter, the content as a JSON body.
    files: (projectId: string, id: string, path?: string) =>
      get<{ files: SessionWorkspaceEntry[] }>(
        `/projects/${projectId}/agent-sessions/${id}/files${fileQuery(path)}`,
      ),
    fileContent: (projectId: string, id: string, path: string) =>
      get<{ file: SessionWorkspaceFile }>(
        `/projects/${projectId}/agent-sessions/${id}/files/content?path=${encodeURIComponent(path)}`,
      ),
    writeFile: (projectId: string, id: string, path: string, content: string) =>
      put<{ file: SessionWorkspaceFile }>(
        `/projects/${projectId}/agent-sessions/${id}/files?path=${encodeURIComponent(path)}`,
        { content },
      ),
    deleteFile: (projectId: string, id: string, path: string) =>
      del<void>(
        `/projects/${projectId}/agent-sessions/${id}/files?path=${encodeURIComponent(path)}`,
      ),
    discardFiles: (projectId: string, id: string, path?: string) =>
      post<void>(
        `/projects/${projectId}/agent-sessions/${id}/files/discard`,
        path ? { path } : undefined,
      ),
    pushDraft: (projectId: string, id: string) =>
      post<{ draft: SessionDraft }>(`/projects/${projectId}/agent-sessions/${id}/push/draft`),
    pushSeed: (projectId: string, id: string, data: SessionPushData) =>
      post<{ seed: Seed }>(`/projects/${projectId}/agent-sessions/${id}/push`, data),
  },

  agents: {
    wsList: (ref: string) => get<{ agents: Agent[] }>(`/workspaces/${ref}/agents`),
    wsCreate: (ref: string, data: {
      name: string; model: string; description?: string; system_prompt?: string
    }) => post<{ agent: Agent }>(`/workspaces/${ref}/agents`, data),
    personalList: () => get<{ agents: Agent[] }>('/me/agents'),
    personalCreate: (data: {
      name: string; model: string; description?: string; system_prompt?: string
    }) => post<{ agent: Agent }>('/me/agents', data),
    get: (id: string) => get<{ agent: Agent }>(`/agents/${id}`),
    patch: (id: string, data: {
      name?: string; model?: string; description?: string; system_prompt?: string
    }) => patch<{ agent: Agent }>(`/agents/${id}`, data),
    delete: (id: string) => del<{ ok: boolean }>(`/agents/${id}`),
    skills: {
      list: (id: string) => get<{ skills: Skill[] }>(`/agents/${id}/skills`),
      attach: (id: string, skillId: string) =>
        post<{ ok: boolean }>(`/agents/${id}/skills`, { skill_id: skillId }),
      detach: (id: string, skillId: string) =>
        del<{ ok: boolean }>(`/agents/${id}/skills/${skillId}`),
    },
  },

  skills: {
    wsList: (ref: string) => get<{ skills: Skill[] }>(`/workspaces/${ref}/skills`),
    wsCreate: (ref: string, data: { slug: string; name: string; description?: string; body_md: string }) =>
      post<{ skill: Skill }>(`/workspaces/${ref}/skills`, data),
    personalList: () => get<{ skills: Skill[] }>('/me/skills'),
    personalCreate: (data: { slug: string; name: string; description?: string; body_md: string }) =>
      post<{ skill: Skill }>('/me/skills', data),
    get: (id: string) => get<{ skill: Skill }>(`/skills/${id}`),
    patch: (id: string, data: { name?: string; description?: string; body_md?: string }) =>
      patch<{ skill: Skill }>(`/skills/${id}`, data),
    archive: (id: string) => post<{ ok: boolean }>(`/skills/${id}/archive`),
    delete: (id: string) => del<{ ok: boolean }>(`/skills/${id}`),
  },

  policyDefs: {
    wsList: (ref: string) => get<{ policy_definitions: PolicyDefinition[] }>(`/workspaces/${ref}/policy-definitions`),
    wsCreate: (ref: string, data: { name: string; slug: string; is_default?: boolean }) =>
      post<{ policy_definition: PolicyDefinition }>(`/workspaces/${ref}/policy-definitions`, data),
    get: (id: string) => get<{ policy_definition: PolicyDefinition }>(`/policy-definitions/${id}`),
    patch: (id: string, data: { name?: string; is_default?: boolean }) =>
      patch<{ policy_definition: PolicyDefinition }>(`/policy-definitions/${id}`, data),
    delete: (id: string) => del<{ ok: boolean }>(`/policy-definitions/${id}`),
    stages: {
      list: (id: string) => get<{ stages: BundleStage[] }>(`/policy-definitions/${id}/stages`),
      bundlePut: (id: string, stage: string, rule: Partial<Policy>) =>
        put<{ policy: Policy }>(`/policy-definitions/${id}/stages/${stage}`, rule),
      bundleDelete: (id: string, stage: string) =>
        del<{ ok: boolean }>(`/policy-definitions/${id}/stages/${stage}`),
      projectList: (projectId: string, defId: string) =>
        get<{ stages: ResolvedStage[] }>(`/projects/${projectId}/policy-definitions/${defId}/stages`),
      projectPut: (projectId: string, defId: string, stage: string, rule: Partial<Policy>) =>
        put<{ policy: Policy }>(`/projects/${projectId}/policy-definitions/${defId}/stages/${stage}`, rule),
      projectDelete: (projectId: string, defId: string, stage: string) =>
        del<{ ok: boolean }>(`/projects/${projectId}/policy-definitions/${defId}/stages/${stage}`),
    },
  },

  providers: {
    presets: {
      list: () => get<{ presets: ModelProviderPreset[] }>('/model-provider-presets'),
    },
    wsList: (ref: string) => get<{ model_providers: ModelProvider[] }>(`/workspaces/${ref}/model-providers`),
    wsEffective: (ref: string) => get<{ model_providers: EffectiveModelProvider[] }>(`/workspaces/${ref}/model-providers/effective`),
    wsCreate: (ref: string, data: ProviderInput) =>
      post<{ model_provider: ModelProvider }>(`/workspaces/${ref}/model-providers`, data),
    projectList: (id: string) => get<{ model_providers: ModelProvider[] }>(`/projects/${id}/model-providers`),
    projectEffective: (id: string) => get<{ model_providers: EffectiveModelProvider[] }>(`/projects/${id}/model-providers/effective`),
    projectCreate: (id: string, data: ProviderInput) =>
      post<{ model_provider: ModelProvider }>(`/projects/${id}/model-providers`, data),
    personalList: () => get<{ model_providers: ModelProvider[] }>('/me/model-providers'),
    personalEffective: () => get<{ model_providers: EffectiveModelProvider[] }>('/me/model-providers/effective'),
    personalCreate: (data: ProviderInput) =>
      post<{ model_provider: ModelProvider }>('/me/model-providers', data),
    get: (id: string) => get<{ model_provider: ModelProvider }>(`/model-providers/${id}`),
    patch: (id: string, data: { name?: string; base_url?: string; provider_type?: ProviderType; api_key?: string; is_default?: boolean }) =>
      patch<{ model_provider: ModelProvider }>(`/model-providers/${id}`, data),
    delete: (id: string) => del<{ ok: boolean }>(`/model-providers/${id}`),
    models: {
      put: (id: string, entries: ProviderModel[]) =>
        put<ProviderModelsResponse>(`/model-providers/${id}/models`, { models: entries }),
      /**
       * Optional backend discovery (operator-gated, POST-only by design).
       * No request body: the server derives everything from the provider
       * definition. Discovery only pre-fills a draft — it never writes the
       * stored catalog.
       */
      discover: (id: string) =>
        post<ProviderModelsDiscoveryResponse>(`/model-providers/${id}/models/discover`),
    },
    override: {
      put: (scope: ProviderScope, id: string, data: ProviderKeyOverrideInput, options?: ProviderOverrideOptions) =>
        put<{ model_provider: ModelProvider; override: ProviderKeyOverride }>(
          providerOverridePath(scope, id, options),
          data,
        ),
      delete: (scope: ProviderScope, id: string, options?: ProviderOverrideOptions) =>
        del<{ ok: boolean }>(providerOverridePath(scope, id, options)),
    },
  },

  // Git repository registry: workspace-scoped repos (show-once tokens) and
  // project links that inherit the workspace credential or override it.
  // Credentials travel in JSON bodies on write calls only — never in URLs —
  // and list/GET rows expose metadata plus token_set/override_token_set
  // presence flags, never plaintext tokens or encrypted blobs.
  repos: {
    wsList: (ref: string) => get<{ repos: Repo[] }>(`/workspaces/${ref}/repos`),
    wsCreate: (ref: string, data: RepoInput) =>
      post<{ repo: Repo; token: string }>(`/workspaces/${ref}/repos`, data),
    get: (id: string) => get<{ repo: Repo }>(`/repos/${id}`),
    /** Token rotation: the rotated value is echoed once, alongside the row. */
    patch: (id: string, data: RepoPatch) => patch<{ repo: Repo; token?: string }>(`/repos/${id}`, data),
    remove: (id: string) => del<{ ok: boolean }>(`/repos/${id}`),
    projectList: (projectId: string) =>
      get<{ repos: ProjectRepo[] }>(`/projects/${projectId}/repos`),
    projectOptions: (projectId: string) =>
      get<{ repos: Repo[] }>(`/projects/${projectId}/repos/options`),
    projectLink: (projectId: string, repoId: string) =>
      post<{ project_repo: ProjectRepo }>(`/projects/${projectId}/repos`, { repo_id: repoId }),
    projectUnlink: (projectId: string, repoId: string) =>
      del<{ ok: boolean }>(`/projects/${projectId}/repos/${repoId}`),
    putProjectToken: (projectId: string, repoId: string, data: ProjectRepoTokenInput) =>
      put<{ project_repo: ProjectRepo; token: string }>(
        `/projects/${projectId}/repos/${repoId}/token`,
        data,
      ),
    clearProjectToken: (projectId: string, repoId: string) =>
      del<{ project_repo: ProjectRepo }>(`/projects/${projectId}/repos/${repoId}/token`),
  },

  seeds: {
    list: (projectId: string) => get<{ seeds: Seed[] }>(`/projects/${projectId}/seeds`),
    create: (projectId: string, data: {
      title: string; body_md?: string; specification?: string; policy_definition_id?: string
    }) => post<{ seed: Seed }>(`/projects/${projectId}/seeds`, data),
    get: (projectId: string, id: string) => get<{ seed: Seed }>(`/projects/${projectId}/seeds/${id}`),
    patch: (projectId: string, id: string, data: {
      title?: string; body_md?: string; specification?: string
    }) => patch<{ seed: Seed }>(`/projects/${projectId}/seeds/${id}`, data),
    delete: (projectId: string, id: string) => del<{ ok: boolean }>(`/projects/${projectId}/seeds/${id}`),
    stage: (projectId: string, id: string) => post<{ seed: Seed }>(`/projects/${projectId}/seeds/${id}/stage`),
    stop: (projectId: string, id: string) => post<{ seed: Seed }>(`/projects/${projectId}/seeds/${id}/stop`),
    close: (projectId: string, id: string) => post<{ seed: Seed }>(`/projects/${projectId}/seeds/${id}/close`),
    runs: (projectId: string, seedId: string) =>
      get<{ runs: Run[] }>(`/projects/${projectId}/seeds/${seedId}/runs`),
    runEvents: (projectId: string, seedId: string, runId: string) =>
      get<{ events: RunEvent[] }>(`/projects/${projectId}/seeds/${seedId}/runs/${runId}/events`),
    runApprovals: (projectId: string, seedId: string, runId: string) =>
      get<{ approvals: RunApproval[] }>(`/projects/${projectId}/seeds/${seedId}/runs/${runId}/approvals`),
    tasks: {
      list: (projectId: string, seedId: string) =>
        get<{ tasks: SeedTask[] }>(`/projects/${projectId}/seeds/${seedId}/tasks`),
      create: (projectId: string, seedId: string, data: {
        title: string; description?: string; status?: string; agent_id?: string
      }) => post<{ task: SeedTask }>(`/projects/${projectId}/seeds/${seedId}/tasks`, data),
      patch: (projectId: string, seedId: string, taskId: string, data: {
        title?: string; description?: string; status?: string; agent_id?: string; position?: number
      }) => patch<{ task: SeedTask }>(`/projects/${projectId}/seeds/${seedId}/tasks/${taskId}`, data),
      delete: (projectId: string, seedId: string, taskId: string) =>
        del<{ ok: boolean }>(`/projects/${projectId}/seeds/${seedId}/tasks/${taskId}`),
    },
  },

  routines: {
    list: (ref: string) => get<{ routines: Routine[] }>(`/workspaces/${ref}/routines`),
    create: (ref: string, data: {
      name: string; slug: string; cron?: string; prompt_md: string; agent_id: string
      project_id?: string; overlap_policy?: string; max_attempts?: number
      timeout_minutes?: number; enabled?: boolean
    }) => post<{ routine: Routine }>(`/workspaces/${ref}/routines`, data),
    get: (ref: string, id: string) => get<{ routine: Routine }>(`/workspaces/${ref}/routines/${id}`),
    patch: (ref: string, id: string, data: {
      name?: string; cron?: string; prompt_md?: string; agent_id?: string
      project_id?: string; overlap_policy?: string; max_attempts?: number
      timeout_minutes?: number; enabled?: boolean
    }) => patch<{ routine: Routine }>(`/workspaces/${ref}/routines/${id}`, data),
    delete: (ref: string, id: string) => del<{ ok: boolean }>(`/workspaces/${ref}/routines/${id}`),
    runs: (ref: string, id: string) => get<{ runs: RoutineRun[] }>(`/workspaces/${ref}/routines/${id}/runs`),
  },
}
