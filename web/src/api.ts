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
const del = <T>(p: string) => request<T>(p, { method: 'DELETE' })

// ---------- types ----------

export interface User {
  id: string
  email: string
  display_name: string
  org_role: string
  status: string
  created_at: string
}

export interface Workspace {
  id: string
  slug: string
  name: string
  status: string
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

export interface SsoBinding {
  id: string
  workspace_id: string
  group_claim: string
  team_id: string | null
  role: string
  created_at: string
}

// ---------- auth ----------

export interface MeResponse {
  user: User
  workspaces: WorkspaceWithRole[]
  teams: TeamForUser[]
}

export const api = {
  register: (data: { email: string; password: string; display_name: string }) =>
    post<{ user: User }>('/auth/register', data),
  login: (data: { email: string; password: string }) =>
    post<{ user: User }>('/auth/login', data),
  logout: () => post<{ ok: boolean }>('/auth/logout'),
  me: () => get<MeResponse>('/me'),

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
    patch: (ref: string, data: { name?: string; status?: string }) =>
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
  },
}
