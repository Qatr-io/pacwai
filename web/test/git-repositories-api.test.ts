/**
 * Git repository registry and project links: API client contract.
 *
 * HARNESS
 * This slice adds no test dependencies. The tests use Node's built-in test
 * runner and native TypeScript type stripping:
 *
 *     cd web && node --test test/git-repositories-api.test.ts
 *
 * Only globalThis.fetch is stubbed; every test exercises the real
 * web/src/api.ts request wrapper.
 *
 * CONTRACT SOURCE OF TRUTH
 *   /tmp/opencode/pacwai-write-only-spec.md — workspace repository creation and
 *   rotation, and optional project token overrides, remain write-only.
 *
 * Secret-bearing calls put credentials in JSON bodies only. Every response —
 * including create and rotation — exposes metadata and presence flags only,
 * never a token field, plaintext token, or encrypted credential blob.
 */
import test from 'node:test'
import assert from 'node:assert/strict'

import { api } from '../src/api.ts'

const PROJECT = 'prj_1'
const REPO = 'repo_1'
const BASE = '/api/v1'
const WS_REPOS = `${BASE}/workspaces/acme/repos`
const REPO_RESOURCE = `${BASE}/repos/${REPO}`
const PROJECT_REPOS = `${BASE}/projects/${PROJECT}/repos`
const PROJECT_REPO = `${PROJECT_REPOS}/${REPO}`

// ---------------------------------------------------------------- harness --

type Call = { url: string; method: string; body: unknown }

/** Replace only the network boundary and record the exact request made. */
async function withFetch(
  reply: (call: Call) => Response,
  fn: (calls: Call[]) => Promise<void> | void,
): Promise<void> {
  const calls: Call[] = []
  const original = globalThis.fetch
  globalThis.fetch = (async (input: unknown, init?: RequestInit) => {
    const url = typeof input === 'string' ? input : String((input as { url?: string })?.url ?? input)
    let body: unknown
    if (typeof init?.body === 'string') {
      try {
        body = JSON.parse(init.body)
      } catch {
        body = init.body
      }
    }
    const call: Call = { url, method: (init?.method ?? 'GET').toUpperCase(), body }
    calls.push(call)
    return reply(call)
  }) as typeof fetch

  try {
    await fn(calls)
  } finally {
    globalThis.fetch = original
  }
}

const json = (status: number, payload: unknown) =>
  new Response(JSON.stringify(payload), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })

function assertExactKeys(value: unknown, expected: string[], label: string): void {
  assert.equal(typeof value, 'object', `${label} must be an object`)
  assert.ok(value !== null && !Array.isArray(value), `${label} must be a plain object`)
  const record = value as Record<string, unknown>
  assert.deepEqual(Object.keys(record).sort(), [...expected].sort(), `${label} has the wrong top-level keys`)
}

/** Expected client surface; the runtime assertion below keeps RED failures explicit. */
type ReposClient = {
  wsList(ref: string): Promise<{ repos: RepoRow[] }>
  wsCreate(
    ref: string,
    data: {
      provider: string
      base_url: string
      owner: string
      name: string
      token: string
      token_access?: RepoAccess
    },
  ): Promise<{ repo: RepoRow }>
  get(id: string): Promise<{ repo: RepoRow }>
  patch(id: string, data: RepoPatch): Promise<{ repo: RepoRow }>
  remove(id: string): Promise<{ ok: boolean }>
  projectList(projectId: string): Promise<{ repos: ProjectRepoRow[] }>
  projectOptions(projectId: string): Promise<{ repos: RepoRow[] }>
  projectLink(projectId: string, repoId: string): Promise<{ project_repo: ProjectRepoRow }>
  projectUnlink(projectId: string, repoId: string): Promise<{ ok: boolean }>
  putProjectToken(
    projectId: string,
    repoId: string,
    data: { token: string; token_access: RepoAccess },
  ): Promise<{ project_repo: ProjectRepoRow }>
  clearProjectToken(projectId: string, repoId: string): Promise<{ project_repo: ProjectRepoRow }>
}

type RepoAccess = 'read' | 'read_write'
type StageName = 'ideate' | 'plan' | 'review' | 'execute' | 'merge'
type StagePermissions = Partial<Record<StageName, RepoAccess>>
type RepoRow = {
  id: string
  workspace_id: string
  provider: string
  base_url: string
  owner: string
  name: string
  token_access: RepoAccess
  stage_permissions: StagePermissions
  token_set: boolean
  created_by: string | null
  created_at: string
}
type ProjectRepoRow = RepoRow & {
  project_id: string
  source: 'workspace' | 'project'
  override_token_set: boolean
  override_token_access?: RepoAccess
}
type RepoPatch = {
  base_url?: string
  token?: string
  token_access?: RepoAccess
  stage_permissions?: StagePermissions
}

function reposClient(): ReposClient {
  const candidate = (api as Record<string, unknown>).repos as ReposClient | undefined
  assert.ok(candidate, 'api.repos is missing — Git repository API client not implemented')
  return candidate
}

const SPARSE_STAGE_PERMISSIONS: StagePermissions = {
  ideate: 'read',
  execute: 'read_write',
}

/** Sanitized workspace-registry row: metadata and token presence only. */
function repoRow(over: Partial<RepoRow> = {}): RepoRow {
  return {
    id: REPO,
    workspace_id: 'ws_1',
    provider: 'github',
    base_url: 'https://git.example.test/acme/app.git',
    owner: 'acme',
    name: 'app',
    token_access: 'read',
    stage_permissions: SPARSE_STAGE_PERMISSIONS,
    token_set: true,
    created_by: 'usr_1',
    created_at: '2026-01-01T00:00:00Z',
    ...over,
  }
}

/** Sanitized project-link row: id is the repo ID; source and override state are link fields. */
function projectRepoRow(over: Partial<ProjectRepoRow> = {}): ProjectRepoRow {
  return {
    ...repoRow(),
    project_id: PROJECT,
    source: 'workspace',
    override_token_set: false,
    ...over,
  }
}

const STAGE_NAMES: readonly StageName[] = ['ideate', 'plan', 'review', 'execute', 'merge']
const SECRET_FIELDS = [
  'token',
  'plaintext_token',
  'encrypted_token',
  'token_encrypted',
  'secrets_encrypted',
  'encrypted_blob',
] as const

function assertStagePermissions(value: unknown, label: string): void {
  assert.equal(typeof value, 'object', `${label} stage_permissions must be an object`)
  assert.ok(value !== null && !Array.isArray(value), `${label} stage_permissions must be a plain object`)
  const matrix = value as Record<string, unknown>
  for (const [stage, access] of Object.entries(matrix)) {
    assert.ok(STAGE_NAMES.includes(stage as StageName), `${label} has unsupported stage ${stage}`)
    assert.ok(access === 'read' || access === 'read_write', `${label} has invalid access for stage ${stage}`)
  }
}

function assertNoSecrets(row: Record<string, unknown>, label: string): void {
  for (const forbidden of SECRET_FIELDS) {
    assert.ok(!(forbidden in row), `${label} must never carry ${forbidden}`)
  }
}

function assertSafeRegistryRow(row: Record<string, unknown>, label: string): void {
  for (const field of [
    'id',
    'workspace_id',
    'provider',
    'base_url',
    'owner',
    'name',
    'token_access',
    'stage_permissions',
    'token_set',
  ]) {
    assert.ok(field in row, `${label} is missing metadata field ${field}`)
  }
  assert.equal(typeof row.token_set, 'boolean')
  assertStagePermissions(row.stage_permissions, label)
  assertNoSecrets(row, label)

  // Override state belongs only to project links, never to the workspace registry.
  assert.ok(!('override_token_set' in row), `${label} must not carry project override_token_set`)
  assert.ok(!('override_token_access' in row), `${label} must not carry project override_token_access`)
  assert.ok(!('credential_source' in row), `${label} must not carry the project-only credential_source`)
  assert.ok(!('repo_id' in row), `${label} must use id as the repo ID, not repo_id`)
}

function assertSafeProjectRow(row: Record<string, unknown>, label: string): void {
  for (const field of [
    'id',
    'workspace_id',
    'provider',
    'base_url',
    'owner',
    'name',
    'token_access',
    'stage_permissions',
    'project_id',
    'source',
    'token_set',
    'override_token_set',
  ]) {
    assert.ok(field in row, `${label} is missing metadata field ${field}`)
  }
  assert.equal(typeof row.token_set, 'boolean')
  assert.equal(typeof row.override_token_set, 'boolean')
  assert.ok(['workspace', 'project'].includes(String(row.source)), `${label} has an invalid source`)
  assertStagePermissions(row.stage_permissions, label)
  assertNoSecrets(row, label)

  if ('override_token_access' in row) {
    const access = row.override_token_access
    assert.ok(access === 'read' || access === 'read_write', `${label} has an invalid override_token_access`)
  }
  if (row.override_token_set === false) {
    assert.ok(
      !('override_token_access' in row),
      `${label} must not carry override_token_access without an override`,
    )
  }
  assert.ok(!('credential_source' in row), `${label} must use source, not credential_source`)
  assert.ok(!('repo_id' in row), `${label} must use id as the repo ID, not repo_id`)
}

// ------------------------------------------------------- client surface ----

test('api.repos exposes the complete Git registry and project-link surface', () => {
  const candidate = (api as Record<string, unknown>).repos as Record<string, unknown> | undefined
  assert.ok(candidate, 'api.repos is missing — Git repository API client not implemented')

  for (const method of [
    'wsList',
    'wsCreate',
    'get',
    'patch',
    'remove',
    'projectList',
    'projectOptions',
    'projectLink',
    'projectUnlink',
    'putProjectToken',
    'clearProjectToken',
  ]) {
    assert.equal(typeof candidate[method], 'function', `api.repos.${method} is missing`)
  }
})

// ------------------------------------------------ workspace registry -------

test('repos.wsList GETs /workspaces/{ref}/repos and returns sanitized {repos}', async () => {
  const rows = [repoRow()]

  await withFetch(() => json(200, { repos: rows }), (calls) => {
    return reposClient().wsList('acme').then((res) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'GET')
      assert.equal(calls[0].url, WS_REPOS)
      assert.equal(calls[0].body, undefined)
      assert.deepEqual(res, { repos: rows })
      for (const row of res.repos) assertSafeRegistryRow(row as unknown as Record<string, unknown>, 'workspace repo list row')
    })
  })
})

test('repos.wsCreate POSTs the token in the body and returns metadata-only {repo}', async () => {
  const token = 'ghp_write_only_create'
  const data = {
    provider: 'github',
    base_url: 'https://git.example.test/acme/app.git',
    owner: 'acme',
    name: 'app',
    token,
  }
  const repo = repoRow({ token_set: true })

  await withFetch(() => json(201, { repo }), (calls) => {
    return reposClient().wsCreate('acme', data).then((res) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'POST')
      assert.equal(calls[0].url, WS_REPOS)
      assert.deepEqual(calls[0].body, data)
      assert.equal((calls[0].body as { token?: string }).token, token)
      assertExactKeys(res, ['repo'], 'repos.wsCreate response')
      assert.deepEqual(res, { repo })
      assert.ok(!('token' in res), 'repos.wsCreate response must not contain token')
      assert.ok(!JSON.stringify(res).includes(token), 'repos.wsCreate response must not contain plaintext')
      assertSafeRegistryRow(res.repo as unknown as Record<string, unknown>, 'created workspace repo')
    })
  })
})

test('repos.wsCreate preserves optional token_access and never accepts stage_permissions', async () => {
  const data = {
    provider: 'github',
    base_url: 'https://git.example.test/acme/app.git',
    owner: 'acme',
    name: 'app',
    token: 'ghp_policy_once',
    token_access: 'read_write' as const,
  }
  const repo = repoRow({ token_access: 'read_write' })

  await withFetch(() => json(201, { repo }), (calls) => {
    return reposClient().wsCreate('acme', data).then((res) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'POST')
      assert.equal(calls[0].url, WS_REPOS)
      assert.deepEqual(calls[0].body, data)
      assertExactKeys(res, ['repo'], 'repos.wsCreate policy response')
      assert.deepEqual(res, { repo })
      assert.ok(
        !('stage_permissions' in (calls[0].body as object)),
        'stage permissions are set through PATCH, not workspace repo creation',
      )
    })
  })
})

test('repos.get GETs /repos/{id} and returns a sanitized repo row', async () => {
  const repo = repoRow()

  await withFetch(() => json(200, { repo }), (calls) => {
    return reposClient().get(REPO).then((res) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'GET')
      assert.equal(calls[0].url, REPO_RESOURCE)
      assert.equal(calls[0].body, undefined)
      assert.deepEqual(res, { repo })
      assertSafeRegistryRow(res.repo as unknown as Record<string, unknown>, 'fetched workspace repo')
    })
  })
})

test('repos.patch PATCHes /repos/{id} with a sparse stage matrix', async () => {
  const stage_permissions: StagePermissions = {
    ideate: 'read',
    execute: 'read_write',
  }
  const data: RepoPatch = {
    base_url: 'https://git.example.test/acme/renamed.git',
    token_access: 'read_write',
    stage_permissions,
  }
  const repo = repoRow({
    base_url: data.base_url,
    token_access: 'read_write',
    stage_permissions,
  })

  await withFetch(() => json(200, { repo }), (calls) => {
    return reposClient().patch(REPO, data).then((res) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'PATCH')
      assert.equal(calls[0].url, REPO_RESOURCE)
      assert.deepEqual(calls[0].body, data)
      assert.deepEqual(res, { repo })
      assertSafeRegistryRow(res.repo as unknown as Record<string, unknown>, 'patched workspace repo')
    })
  })
})

test('repos.patch accepts an empty stage matrix as an atomic replacement', async () => {
  const data: RepoPatch = { stage_permissions: {} }
  const repo = repoRow({ stage_permissions: {} })

  await withFetch(() => json(200, { repo }), (calls) => {
    return reposClient().patch(REPO, data).then((res) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'PATCH')
      assert.equal(calls[0].url, REPO_RESOURCE)
      assert.deepEqual(calls[0].body, { stage_permissions: {} })
      assert.deepEqual(res, { repo })
      assertSafeRegistryRow(res.repo as unknown as Record<string, unknown>, 'empty-matrix workspace repo')
    })
  })
})

test('repos.patch keeps a rotation token in the request and returns metadata-only {repo}', async () => {
  const token = 'ghp_write_only_rotation'
  const data: RepoPatch = { token }
  const repo = repoRow({ token_set: true })

  await withFetch(() => json(200, { repo }), (calls) => {
    return reposClient().patch(REPO, data).then((res) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'PATCH')
      assert.equal(calls[0].url, REPO_RESOURCE)
      assert.deepEqual(calls[0].body, data)
      assert.equal((calls[0].body as { token?: string }).token, token)
      assertExactKeys(res, ['repo'], 'repos.patch rotation response')
      assert.deepEqual(res, { repo })
      assert.ok(!('token' in res), 'repos.patch rotation response must not contain token')
      assert.ok(!JSON.stringify(res).includes(token), 'repos.patch rotation response must not contain plaintext')
      assertSafeRegistryRow(res.repo as unknown as Record<string, unknown>, 'token-rotated workspace repo')
    })
  })
})

test('repos.remove DELETEs /repos/{id} with no body', async () => {
  const response = { ok: true }

  await withFetch(() => json(200, response), (calls) => {
    return reposClient().remove(REPO).then((res) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'DELETE')
      assert.equal(calls[0].url, REPO_RESOURCE)
      assert.equal(calls[0].body, undefined)
      assert.deepEqual(res, response)
    })
  })
})

// ------------------------------------------------------ project links ------

test('repos.projectList GETs /projects/{id}/repos and returns sanitized link rows', async () => {
  const rows = [
    projectRepoRow(),
    projectRepoRow({
      id: 'repo_2',
      source: 'project',
      override_token_set: true,
      override_token_access: 'read_write',
      token_access: 'read_write',
    }),
  ]

  await withFetch(() => json(200, { repos: rows }), (calls) => {
    return reposClient().projectList(PROJECT).then((res) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'GET')
      assert.equal(calls[0].url, PROJECT_REPOS)
      assert.equal(calls[0].body, undefined)
      assert.deepEqual(res, { repos: rows })
      for (const row of res.repos) assertSafeProjectRow(row as unknown as Record<string, unknown>, 'project repo list row')
    })
  })
})

test('repos.projectOptions GETs /projects/{id}/repos/options and returns {repos}', async () => {
  const repos = [repoRow(), repoRow({ id: 'repo_2', name: 'second-app' })]

  await withFetch(() => json(200, { repos }), (calls) => {
    return reposClient().projectOptions(PROJECT).then((res) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'GET')
      assert.equal(calls[0].url, `${PROJECT_REPOS}/options`)
      assert.equal(calls[0].body, undefined)
      assert.deepEqual(res, { repos })
      for (const row of res.repos) assertSafeRegistryRow(row as unknown as Record<string, unknown>, 'project repo option row')
    })
  })
})

test('repos.projectLink POSTs the exact {repo_id} body to the project collection', async () => {
  const linked = projectRepoRow()

  await withFetch(() => json(201, { project_repo: linked }), (calls) => {
    return reposClient().projectLink(PROJECT, REPO).then((res) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'POST')
      assert.equal(calls[0].url, PROJECT_REPOS)
      assert.deepEqual(calls[0].body, { repo_id: REPO })
      assert.deepEqual(res, { project_repo: linked })
      assertSafeProjectRow(res.project_repo as unknown as Record<string, unknown>, 'linked project repo')
    })
  })
})

test('repos.projectUnlink DELETEs the exact nested repo path and returns {ok:true}', async () => {
  const response = { ok: true }

  await withFetch(() => json(200, response), (calls) => {
    return reposClient().projectUnlink(PROJECT, REPO).then((res) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'DELETE')
      assert.equal(calls[0].url, PROJECT_REPO)
      assert.equal(calls[0].body, undefined)
      assert.deepEqual(res, response)
    })
  })
})

test('repos.putProjectToken keeps the override token in the body and returns metadata-only {project_repo}', async () => {
  const token = 'ghp_write_only_project_override'
  const data = { token, token_access: 'read_write' as const }
  const linked = projectRepoRow({
    source: 'project',
    override_token_set: true,
    override_token_access: 'read_write',
    token_access: 'read_write',
  })

  await withFetch(() => json(200, { project_repo: linked }), (calls) => {
    return reposClient().putProjectToken(PROJECT, REPO, data).then((res) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'PUT')
      assert.equal(calls[0].url, `${PROJECT_REPO}/token`)
      assert.deepEqual(calls[0].body, data)
      assert.equal((calls[0].body as { token?: string }).token, token)
      assertExactKeys(res, ['project_repo'], 'repos.putProjectToken response')
      assert.deepEqual(res, { project_repo: linked })
      assert.ok(!('token' in res), 'repos.putProjectToken response must not contain token')
      assert.ok(!JSON.stringify(res).includes(token), 'repos.putProjectToken response must not contain plaintext')
      assertSafeProjectRow(res.project_repo as unknown as Record<string, unknown>, 'project token override row')
    })
  })
})

test('repos.clearProjectToken DELETEs the nested token path with no body', async () => {
  const inherited = projectRepoRow({
    source: 'workspace',
    override_token_set: false,
  })

  await withFetch(() => json(200, { project_repo: inherited }), (calls) => {
    return reposClient().clearProjectToken(PROJECT, REPO).then((res) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'DELETE')
      assert.equal(calls[0].url, `${PROJECT_REPO}/token`)
      assert.equal(calls[0].body, undefined)
      assert.deepEqual(res, { project_repo: inherited })
      assertSafeProjectRow(res.project_repo as unknown as Record<string, unknown>, 'cleared project token override row')
    })
  })
})

// ------------------------------------------------- credential hygiene ------

test('credential-bearing calls keep tokens in JSON bodies, never URLs or sanitized rows', async () => {
  const workspaceToken = 'never-place-me-in-a-url-or-list'
  const projectToken = 'never-place-me-in-a-url-or-list-either'
  const repo = repoRow()
  const linked = projectRepoRow({
    source: 'project',
    override_token_set: true,
    override_token_access: 'read',
  })

  await withFetch(
    (call) => {
      if (call.method === 'POST' && call.url === WS_REPOS) {
        return json(201, { repo })
      }
      if (call.method === 'PUT' && call.url === `${PROJECT_REPO}/token`) {
        return json(200, { project_repo: linked })
      }
      throw new Error(`unexpected request: ${call.method} ${call.url}`)
    },
    async (calls) => {
      const created = await reposClient().wsCreate('acme', {
        provider: 'github',
        base_url: repo.base_url,
        owner: repo.owner,
        name: repo.name,
        token: workspaceToken,
      })
      const overridden = await reposClient().putProjectToken(PROJECT, REPO, {
        token: projectToken,
        token_access: 'read',
      })

      assert.equal(calls.length, 2)
      assertExactKeys(created, ['repo'], 'repos.wsCreate hygiene response')
      assertExactKeys(overridden, ['project_repo'], 'repos.putProjectToken hygiene response')
      assert.ok(!('token' in created), 'workspace create response must not contain token')
      assert.ok(!('token' in overridden), 'project override response must not contain token')
      assert.ok(!JSON.stringify([created, overridden]).includes(workspaceToken), 'workspace plaintext leaked into response')
      assert.ok(!JSON.stringify([created, overridden]).includes(projectToken), 'project plaintext leaked into response')
      for (const call of calls) {
        assert.ok(!call.url.includes(workspaceToken), 'workspace token leaked into URL')
        assert.ok(!call.url.includes(projectToken), 'project token leaked into URL')
        assert.doesNotMatch(call.url, /[?&](token|access_token|api_key)=/i)
      }
      assert.equal((calls[0].body as { token?: string }).token, workspaceToken)
      assert.equal((calls[1].body as { token?: string }).token, projectToken)
    },
  )
})