/**
 * Session persistent storage and instance admin settings: web API client contract.
 *
 * HARNESS
 * This slice adds no test dependencies. It uses Node's built-in test runner and
 * native TypeScript type stripping, like the other web/test contract tests:
 *
 *     cd web && node --test test/session-storage-git-clone-api.test.ts
 *
 * Only globalThis.fetch is stubbed; every test exercises the real
 * web/src/api.ts request wrapper.
 *
 * CONTRACT SOURCE OF TRUTH
 *   /tmp/opencode/pacwai-session-pvc-clone-plan.md (revised admin contract):
 *     - session creation accepts optional persistent_storage/storage_size; an
 *       omitted storage_size makes the server apply the admin
 *       min_storage_size — the client still omits the field and never injects
 *       a default;
 *     - GET/PUT /api/v1/instance/settings/session-storage exposes exactly
 *       {enabled, min_storage_size, max_storage_size}: the initial/disabled
 *       shape is enabled=false with both bounds null; enabled shapes use
 *       string quantities with min_storage_size <= max_storage_size enforced
 *       server-side. The client must relay the complete object verbatim —
 *       false and null included — never the old max-only object;
 *     - GET/PUT /api/v1/instance/settings/git-clone exposes exactly
 *       allowed_hosts;
 *     - PUT /model-providers/{id}/models remains the sole model-catalog write.
 */
import test from 'node:test'
import assert from 'node:assert/strict'

import { api, ApiError } from '../src/api.ts'

const PROJECT = 'prj_1'
const SESSION = 'sess_1'
const SESSIONS = `/api/v1/projects/${PROJECT}/agent-sessions`
const SESSION_STORAGE = '/api/v1/instance/settings/session-storage'
const GIT_CLONE = '/api/v1/instance/settings/git-clone'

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

type SessionRow = {
  id: string
  user_id: string
  project_id: string
  agent_id: string | null
  title: string
  ref: string | null
  status: string
  saved: boolean
  persistent_storage: boolean
  storage_size: string | null
  created_at: string
  updated_at: string
}

type SessionCreateInput = {
  title: string
  ref?: string
  persistent_storage?: boolean
  storage_size?: string | null
}

/**
 * Revised admin contract — exactly these three keys. The initial/disabled
 * state is {enabled:false, min_storage_size:null, max_storage_size:null};
 * enabled states carry string quantities with min <= max (server-enforced).
 */
type SessionStorageSettings = {
  enabled: boolean
  min_storage_size: string | null
  max_storage_size: string | null
}
type GitCloneSettings = { allowed_hosts: string[] }

type InstanceSettingsClient = {
  sessionStorage: {
    get(): Promise<SessionStorageSettings>
    put(data: SessionStorageSettings): Promise<SessionStorageSettings>
  }
  gitClone: {
    get(): Promise<GitCloneSettings>
    put(data: GitCloneSettings): Promise<GitCloneSettings>
  }
}

function sessionCreateClient(): (projectId: string, data: SessionCreateInput) => Promise<{ session: SessionRow }> {
  const sessions = (api as Record<string, unknown>).agentSessions as Record<string, unknown> | undefined
  assert.ok(sessions, 'api.agentSessions is missing')
  assert.equal(typeof sessions.create, 'function', 'api.agentSessions.create is missing')
  return sessions.create as (projectId: string, data: SessionCreateInput) => Promise<{ session: SessionRow }>
}

function sessionStorageClient(): InstanceSettingsClient['sessionStorage'] {
  const instance = (api as Record<string, unknown>).instance as Record<string, unknown> | undefined
  assert.ok(instance, 'api.instance is missing — instance admin settings client not implemented')

  const sessionStorage = instance.sessionStorage as InstanceSettingsClient['sessionStorage'] | undefined
  assert.ok(sessionStorage, 'api.instance.sessionStorage is missing — session-storage admin settings client not implemented')
  assert.equal(typeof sessionStorage.get, 'function', 'api.instance.sessionStorage.get is missing')
  assert.equal(typeof sessionStorage.put, 'function', 'api.instance.sessionStorage.put is missing')
  return sessionStorage
}

function gitCloneClient(): InstanceSettingsClient['gitClone'] {
  const instance = (api as Record<string, unknown>).instance as Record<string, unknown> | undefined
  assert.ok(instance, 'api.instance is missing — instance admin settings client not implemented')

  const gitClone = instance.gitClone as InstanceSettingsClient['gitClone'] | undefined
  assert.ok(gitClone, 'api.instance.gitClone is missing — git-clone admin settings client not implemented')
  assert.equal(typeof gitClone.get, 'function', 'api.instance.gitClone.get is missing')
  assert.equal(typeof gitClone.put, 'function', 'api.instance.gitClone.put is missing')
  return gitClone
}

function instanceSettingsClient(): InstanceSettingsClient {
  return {
    sessionStorage: sessionStorageClient(),
    gitClone: gitCloneClient(),
  }
}

function sessionRow(over: Partial<SessionRow> = {}): SessionRow {
  return {
    id: SESSION,
    user_id: 'usr_1',
    project_id: PROJECT,
    agent_id: null,
    title: 'Persistent session',
    ref: null,
    status: 'created',
    saved: false,
    persistent_storage: false,
    storage_size: null,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    ...over,
  }
}

// ------------------------------------------------------- client surface ----

test('api exposes session storage and git-clone instance settings contracts', () => {
  instanceSettingsClient()
})

// --------------------------------------------------- session creation ------

test('agentSessions.create sends persistent_storage and storage_size verbatim', async () => {
  const input: SessionCreateInput = {
    title: 'Persistent work',
    ref: 'main',
    persistent_storage: true,
    storage_size: '10Gi',
  }

  await withFetch(() => json(201, { session: sessionRow({ persistent_storage: true, storage_size: '10Gi' }) }), (calls) => {
    return sessionCreateClient()(PROJECT, input).then((res) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'POST')
      assert.equal(calls[0].url, SESSIONS)
      assert.deepEqual(calls[0].body, input)
      assert.equal(res.session.persistent_storage, true)
      assert.equal(res.session.storage_size, '10Gi')
    })
  })
})

test('agentSessions.create omits an absent storage_size so the server applies the admin minimum, and preserves explicit false/null', async () => {
  await withFetch(() => json(201, { session: sessionRow() }), async (calls) => {
    await sessionCreateClient()(PROJECT, { title: 'Legacy ephemeral' })
    await sessionCreateClient()(PROJECT, { title: 'Explicit emptyDir', persistent_storage: false })
    // Omitted storage_size: the client sends nothing for it — the server
    // resolves the admin min_storage_size for the new PVC. The client never
    // injects a default; explicit null still travels verbatim.
    await sessionCreateClient()(PROJECT, { title: 'Admin minimum PVC size', persistent_storage: true, storage_size: null })

    assert.equal(calls.length, 3)
    assert.deepEqual(calls[0].body, { title: 'Legacy ephemeral' })
    assert.ok(!('storage_size' in (calls[0].body as object)), 'absent storage_size must stay absent — the server applies the admin minimum')
    assert.deepEqual(calls[1].body, { title: 'Explicit emptyDir', persistent_storage: false })
    assert.deepEqual(calls[2].body, { title: 'Admin minimum PVC size', persistent_storage: true, storage_size: null })
  })
})

test('agentSessions.create surfaces storage validation and shrink conflicts without retrying', async () => {
  await withFetch(
    (call) => {
      const body = call.body as { storage_size?: string }
      return body.storage_size === 'not-a-size'
        ? json(400, { error: { code: 'invalid', message: 'storage_size must be a Kubernetes quantity' } })
        : json(409, { error: { code: 'conflict', message: 'existing PVC storage is 20Gi' } })
    },
    async (calls) => {
      await assert.rejects(
        sessionCreateClient()(PROJECT, { title: 'Bad size', persistent_storage: true, storage_size: 'not-a-size' }),
        (err: unknown) => {
          assert.ok(err instanceof ApiError)
          assert.equal(err.status, 400)
          assert.equal(err.code, 'invalid')
          return true
        },
      )
      await assert.rejects(
        sessionCreateClient()(PROJECT, { title: 'Shrink', persistent_storage: true, storage_size: '1Gi' }),
        (err: unknown) => {
          assert.ok(err instanceof ApiError)
          assert.equal(err.status, 409)
          assert.equal(err.code, 'conflict')
          return true
        },
      )

      assert.equal(calls.length, 2, 'validation and conflict responses must not trigger a retry')
    },
  )
})

// ------------------------------------------------ instance session storage --

test('instance.sessionStorage.get returns the initial disabled settings verbatim with null bounds', async () => {
  const settings: SessionStorageSettings = { enabled: false, min_storage_size: null, max_storage_size: null }

  await withFetch(() => json(200, settings), async (calls) => {
    const result = await sessionStorageClient().get()

    assert.equal(calls.length, 1)
    assert.equal(calls[0].method, 'GET')
    assert.equal(calls[0].url, SESSION_STORAGE)
    assert.equal(calls[0].body, undefined)
    assert.deepEqual(result, settings)
    assert.deepEqual(Object.keys(result).sort(), ['enabled', 'max_storage_size', 'min_storage_size'])
    assert.equal(result.enabled, false)
    assert.equal(result.min_storage_size, null, 'disabled bounds stay null — never dropped, undefined, or coerced')
    assert.equal(result.max_storage_size, null)
  })
})

test('instance.sessionStorage.get returns enabled settings with quantity bounds verbatim', async () => {
  const settings: SessionStorageSettings = { enabled: true, min_storage_size: '1Gi', max_storage_size: '50Gi' }

  await withFetch(() => json(200, settings), async (calls) => {
    const result = await sessionStorageClient().get()

    assert.equal(calls.length, 1)
    assert.equal(calls[0].method, 'GET')
    assert.equal(calls[0].url, SESSION_STORAGE)
    assert.equal(calls[0].body, undefined)
    assert.deepEqual(result, settings)
    assert.deepEqual(Object.keys(result).sort(), ['enabled', 'max_storage_size', 'min_storage_size'])
    assert.equal(result.enabled, true)
    assert.equal(result.min_storage_size, '1Gi')
    assert.equal(result.max_storage_size, '50Gi')
  })
})

test('instance.sessionStorage.put PUTs the complete enabled object verbatim and returns the persisted setting', async () => {
  const settings: SessionStorageSettings = { enabled: true, min_storage_size: '5Gi', max_storage_size: '100Gi' }

  await withFetch(() => json(200, settings), async (calls) => {
    const result = await sessionStorageClient().put(settings)

    assert.equal(calls.length, 1)
    assert.equal(calls[0].method, 'PUT')
    assert.equal(calls[0].url, SESSION_STORAGE)
    assert.deepEqual(calls[0].body, settings)
    assert.deepEqual(Object.keys(calls[0].body as object).sort(), ['enabled', 'max_storage_size', 'min_storage_size'])
    assert.deepEqual(result, settings)
    assert.deepEqual(Object.keys(result).sort(), ['enabled', 'max_storage_size', 'min_storage_size'])
  })
})

test('instance.sessionStorage.put sends a disabled update with false and null bounds verbatim, not the old max-only object', async () => {
  const settings: SessionStorageSettings = { enabled: false, min_storage_size: null, max_storage_size: null }

  await withFetch(() => json(200, settings), async (calls) => {
    const result = await sessionStorageClient().put(settings)

    assert.equal(calls.length, 1)
    assert.equal(calls[0].method, 'PUT')
    assert.equal(calls[0].url, SESSION_STORAGE)
    assert.deepEqual(calls[0].body, settings)
    assert.deepEqual(Object.keys(calls[0].body as object).sort(), ['enabled', 'max_storage_size', 'min_storage_size'])
    const body = calls[0].body as SessionStorageSettings
    assert.equal(body.enabled, false, 'enabled=false must survive serialization')
    assert.equal(body.min_storage_size, null)
    assert.equal(body.max_storage_size, null)
    assert.deepEqual(result, settings)
  })
})

test('instance.sessionStorage surfaces requireInstanceAdmin and server-side bound validation errors', async () => {
  await withFetch(
    (call) => {
      if (call.method === 'GET') {
        return json(403, { error: { code: 'forbidden', message: 'instance admin required' } })
      }
      const body = call.body as SessionStorageSettings
      if (body.min_storage_size === 'not-a-size') {
        return json(400, { error: { code: 'invalid', message: 'min_storage_size must be a Kubernetes quantity' } })
      }
      return json(400, { error: { code: 'invalid', message: 'min_storage_size must be less than or equal to max_storage_size' } })
    },
    async (calls) => {
      await assert.rejects(sessionStorageClient().get(), (err: unknown) => {
        assert.ok(err instanceof ApiError)
        assert.equal(err.status, 403)
        assert.equal(err.code, 'forbidden')
        return true
      })
      // min > max: the client relays the bounds unchanged — the ordering rule
      // is enforced server-side — and surfaces the 400 without retrying.
      const outOfOrder = { enabled: true, min_storage_size: '10Gi', max_storage_size: '1Gi' }
      await assert.rejects(sessionStorageClient().put(outOfOrder), (err: unknown) => {
        assert.ok(err instanceof ApiError)
        assert.equal(err.status, 400)
        assert.equal(err.code, 'invalid')
        return true
      })
      assert.deepEqual(calls[1].body, outOfOrder, 'rejected bounds must be relayed verbatim, not clamped or rewritten')
      await assert.rejects(
        sessionStorageClient().put({ enabled: true, min_storage_size: 'not-a-size', max_storage_size: '1Gi' }),
        (err: unknown) => {
          assert.ok(err instanceof ApiError)
          assert.equal(err.status, 400)
          assert.equal(err.code, 'invalid')
          return true
        },
      )

      assert.equal(calls.length, 3, 'admin and validation errors must not trigger a retry')
    },
  )
})

// ------------------------------------------------------- instance git clone --

test('instance.gitClone.get GETs the dedicated allowlist route and preserves the initial empty list', async () => {
  const settings: GitCloneSettings = { allowed_hosts: [] }

  await withFetch(() => json(200, settings), async (calls) => {
    const result = await gitCloneClient().get()

    assert.equal(calls.length, 1)
    assert.equal(calls[0].method, 'GET')
    assert.equal(calls[0].url, GIT_CLONE)
    assert.equal(calls[0].body, undefined)
    assert.deepEqual(result, settings)
    assert.deepEqual(Object.keys(result).sort(), ['allowed_hosts'])
  })
})

test('instance.gitClone.put PUTs the exact canonical host list without normalization or wildcard expansion', async () => {
  const settings: GitCloneSettings = {
    allowed_hosts: ['git.example.test', 'git.example.test:8443', 'gitlab.example.test'],
  }

  await withFetch(() => json(200, settings), async (calls) => {
    const result = await gitCloneClient().put(settings)

    assert.equal(calls.length, 1)
    assert.equal(calls[0].method, 'PUT')
    assert.equal(calls[0].url, GIT_CLONE)
    assert.deepEqual(calls[0].body, settings)
    assert.deepEqual(result, settings)
    assert.deepEqual(calls[0].body, settings)
    assert.deepEqual(Object.keys(calls[0].body as object).sort(), ['allowed_hosts'])
    assert.deepEqual(Object.keys(result).sort(), ['allowed_hosts'])
  })
})

test('instance.gitClone.put sends an empty allowlist verbatim as an atomic fail-closed replacement', async () => {
  const settings: GitCloneSettings = { allowed_hosts: [] }

  await withFetch(() => json(200, settings), async (calls) => {
    const result = await gitCloneClient().put(settings)

    assert.equal(calls.length, 1)
    assert.equal(calls[0].method, 'PUT')
    assert.equal(calls[0].url, GIT_CLONE)
    assert.deepEqual(calls[0].body, { allowed_hosts: [] })
    assert.deepEqual(result, { allowed_hosts: [] })
  })
})

test('instance.gitClone surfaces admin and canonical-host validation errors', async () => {
  await withFetch(
    (call) => call.method === 'GET'
      ? json(403, { error: { code: 'forbidden', message: 'instance admin required' } })
      : json(400, { error: { code: 'invalid', message: 'allowed_hosts must contain exact canonical hosts' } }),
    async (calls) => {
      await assert.rejects(gitCloneClient().get(), (err: unknown) => {
        assert.ok(err instanceof ApiError)
        assert.equal(err.status, 403)
        assert.equal(err.code, 'forbidden')
        return true
      })
      await assert.rejects(
        gitCloneClient().put({ allowed_hosts: ['*.example.test'] }),
        (err: unknown) => {
          assert.ok(err instanceof ApiError)
          assert.equal(err.status, 400)
          assert.equal(err.code, 'invalid')
          return true
        },
      )

      assert.equal(calls.length, 2)
    },
  )
})

// --------------------------------------------- provider model preservation --

test('instance settings additions preserve the existing provider model catalog PUT contract', async () => {
  const models = [
    { id: 'claude-sonnet-4.5', enabled: true, is_default: false },
    { id: 'gpt-5', enabled: true, is_default: true },
  ]
  const model_provider = {
    id: 'mp_1',
    workspace_id: null,
    project_id: null,
    owner_user_id: null,
    name: 'Anthropic production',
    slug: 'anthropic-prod',
    provider_type: 'anthropic',
    is_default: true,
    base_url: 'https://api.anthropic.com',
    models,
    api_key_set: true,
    created_by: 'usr_1',
    created_at: '2026-01-01T00:00:00Z',
  }
  const payload = { model_provider, models, default_model: 'gpt-5' }

  await withFetch(() => json(200, payload), async (calls) => {
    const result = await api.providers.models.put('mp_1', models)

    assert.equal(calls.length, 1)
    assert.equal(calls[0].method, 'PUT')
    assert.equal(calls[0].url, '/api/v1/model-providers/mp_1/models')
    assert.deepEqual(calls[0].body, { models })
    assert.deepEqual(result, payload)
    assert.equal(result.default_model, 'gpt-5')
  })
})