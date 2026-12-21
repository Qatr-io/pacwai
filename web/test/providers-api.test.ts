/**
 * Model providers (multi-scope: instance → workspace → project → user):
 * API client contract.
 *
 * HARNESS
 * web/node_modules ships no JS test runner (no vitest, jest, jsdom or
 * @testing-library) and this slice forbids adding dependencies, so these
 * tests run on Node's built-in runner using Node >=23 native TS type
 * stripping:
 *
 *     cd web && node --test test/providers-api.test.ts
 *
 * The file lives outside `web/src` on purpose: tsconfig include is
 * ["src", "vite.config.ts"], so `npm run typecheck` stays green and needs no
 * @types/node. Only the network boundary is stubbed (globalThis.fetch);
 * everything else exercises the real `web/src/api.ts` module.
 *
 * CONTRACT SOURCE OF TRUTH
 *   docs/m2-plan.md §"Extension multi-scopes et providers publics" —
 *     scopes instance/workspace/projet/user ; catalogue de presets publics ;
 *     clé optionnelle à la création ; au PATCH : api_key absent = conserve,
 *     api_key:"" = efface, valeur non vide = rotate ; les vues effectives
 *     portent origin_scope, inherited, api_key_set, key_source,
 *     is_effective_default — la clé ne voyage jamais dans une liste, un GET
 *     ou une vue effective (jamais dans l'URL non plus).
 *   internal/api/handlers_providers.go — enveloppes {model_providers} /
 *     {model_provider, api_key?} ; la clé en clair est retournée une seule
 *     fois (pattern PAT).
 *   web/src/api.ts — types ModelProvider / ModelProviderPreset /
 *     EffectiveModelProvider (metadata only, api_key_set bool, jamais de
 *     champ api_key/token sur les lignes de liste).
 */
import test from 'node:test'
import assert from 'node:assert/strict'

import { api } from '../src/api.ts'

// ---------------------------------------------------------------- harness --

type Call = { url: string; method: string; body: unknown }

/**
 * Replaces globalThis.fetch for the duration of one test and records every
 * request the client makes. `reply` builds a fresh real Response per call so
 * the production code path (status handling, json parsing) runs unchanged.
 */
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

/** Mirrors the web/src/api.ts ModelProvider wire shape — metadata only, no credential field. */
function providerRow(over: Record<string, unknown> = {}) {
  return {
    id: 'mp_1',
    workspace_id: 'ws_1',
    project_id: null,
    owner_user_id: null,
    name: 'Anthropic production',
    slug: 'anthropic-prod',
    provider_type: 'anthropic',
    is_default: true,
    base_url: 'https://api.anthropic.com',
    api_key_set: true,
    created_by: 'usr_1',
    created_at: '2026-01-01T00:00:00Z',
    ...over,
  }
}

/** Management + effective metadata in one row (EffectiveModelProvider wire shape). */
function effectiveRow(over: Record<string, unknown> = {}) {
  return {
    ...providerRow(),
    origin_scope: 'instance',
    inherited: true,
    is_effective_default: true,
    key_source: 'inherited',
    ...over,
  }
}

/** Mirrors the web/src/api.ts ModelProviderPreset wire shape. */
function presetRow(over: Record<string, unknown> = {}) {
  return {
    id: 'preset_anthropic',
    name: 'Anthropic Claude',
    slug: 'anthropic',
    provider_type: 'anthropic',
    base_url: 'https://api.anthropic.com',
    ...over,
  }
}

// ------------------------------------------------------- client surface ----

test('api.providers exposes the planned multi-scope surface', () => {
  const root = (api as Record<string, unknown>).providers as
    | Record<string, unknown>
    | undefined
  assert.ok(root, 'api.providers is missing')

  const presets = root.presets as Record<string, unknown> | undefined
  assert.ok(presets, 'api.providers.presets is missing — preset catalogue surface not implemented')
  assert.equal(typeof presets.list, 'function', 'api.providers.presets.list is missing')

  for (const method of [
    'wsCreate',
    'projectCreate',
    'personalCreate',
    'wsEffective',
    'projectEffective',
    'personalEffective',
    'patch',
  ]) {
    assert.equal(typeof root[method], 'function', `api.providers.${method} is missing`)
  }
})

// ---------------------------------------------------------- presets --------

test('providers.presets.list GETs /api/v1/model-provider-presets and unwraps {presets}', async () => {
  await withFetch(
    () =>
      json(200, {
        presets: [
          presetRow(),
          presetRow({
            id: 'preset_openai',
            name: 'OpenAI',
            slug: 'openai',
            provider_type: 'openai',
            base_url: 'https://api.openai.com',
          }),
        ],
      }),
    (calls) => {
      return api.providers.presets.list().then((res: { presets: Array<{ slug: string; provider_type: string }> }) => {
        assert.equal(calls.length, 1)
        assert.equal(calls[0].method, 'GET')
        assert.equal(calls[0].url, '/api/v1/model-provider-presets')
        assert.deepEqual(
          res.presets.map((p) => p.slug),
          ['anthropic', 'openai'],
        )
        assert.equal(res.presets[0].provider_type, 'anthropic')
      })
    },
  )
})

// ------------------------------------------------- scoped creation ---------

test('providers.wsCreate POSTs /workspaces/{ref}/model-providers and passes the create payload through', async () => {
  // Create data may carry a preset (server fills provider_type/base_url) or
  // an explicit provider_type, and the api_key is OPTIONAL: a preset-only
  // create must go out without an api_key field, never as null/"".
  await withFetch(
    () => json(201, { model_provider: providerRow({ api_key_set: false }) }),
    (calls) => {
      const presetOnly = { preset: 'anthropic', name: 'claude-prod', slug: 'claude-prod' }
      return api.providers.wsCreate('acme', presetOnly).then((res: { model_provider: { id: string } }) => {
        assert.equal(calls.length, 1)
        assert.equal(calls[0].method, 'POST')
        assert.equal(calls[0].url, '/api/v1/workspaces/acme/model-providers')
        assert.deepEqual(calls[0].body, presetOnly)
        assert.ok(!('api_key' in (calls[0].body as object)), 'omitted api_key must stay absent on the wire')
        assert.equal(res.model_provider.id, 'mp_1')
      })
    },
  )

  // Same endpoint, explicit provider_type + api_key in the body.
  await withFetch(
    () => json(201, { model_provider: providerRow(), api_key: 'sk-test-once' }),
    (calls) => {
      const explicit = {
        provider_type: 'openai',
        name: 'gpt-prod',
        slug: 'gpt-prod',
        base_url: 'https://api.openai.com',
        api_key: 'sk-test-once',
      }
      return api.providers.wsCreate('acme', explicit).then((res: { model_provider: { id: string }; api_key: string }) => {
        assert.equal(calls.length, 1)
        assert.equal(calls[0].method, 'POST')
        assert.equal(calls[0].url, '/api/v1/workspaces/acme/model-providers')
        assert.deepEqual(calls[0].body, explicit)
        assert.equal(res.model_provider.id, 'mp_1')
        // The plaintext key is returned exactly once at creation (PAT pattern).
        assert.equal(res.api_key, 'sk-test-once')
      })
    },
  )
})

test('providers.projectCreate POSTs /projects/{id}/model-providers and unwraps {model_provider}', async () => {
  await withFetch(
    () => json(201, { model_provider: providerRow({ workspace_id: null, project_id: 'prj_1', api_key_set: false }) }),
    (calls) => {
      const data = { preset: 'openai', name: 'project key', slug: 'project-key', api_key: 'sk-project' }
      return api.providers.projectCreate('prj_1', data).then((res: { model_provider: { id: string; project_id: string | null } }) => {
        assert.equal(calls.length, 1)
        assert.equal(calls[0].method, 'POST')
        assert.equal(calls[0].url, '/api/v1/projects/prj_1/model-providers')
        assert.deepEqual(calls[0].body, data)
        assert.equal(res.model_provider.id, 'mp_1')
        assert.equal(res.model_provider.project_id, 'prj_1')
      })
    },
  )
})

test('providers.personalCreate POSTs /me/model-providers and unwraps {model_provider}', async () => {
  await withFetch(
    () => json(201, { model_provider: providerRow({ workspace_id: null, project_id: null, owner_user_id: 'usr_1' }) }),
    (calls) => {
      // No api_key at all: a personal provider may be created key-less.
      const data = { provider_type: 'openai_compatible', name: 'my gateway', slug: 'my-gateway', base_url: 'https://gw.example.com' }
      return api.providers.personalCreate(data).then((res: { model_provider: { id: string; owner_user_id: string | null } }) => {
        assert.equal(calls.length, 1)
        assert.equal(calls[0].method, 'POST')
        assert.equal(calls[0].url, '/api/v1/me/model-providers')
        assert.deepEqual(calls[0].body, data)
        assert.equal(res.model_provider.id, 'mp_1')
        assert.equal(res.model_provider.owner_user_id, 'usr_1')
      })
    },
  )
})

// ------------------------------------------------------ effective views ----

test('providers.wsEffective GETs /workspaces/{ref}/model-providers/effective and unwraps {model_providers}', async () => {
  await withFetch(() => json(200, { model_providers: [effectiveRow()] }), (calls) => {
    return api.providers.wsEffective('acme').then(
      (res: { model_providers: Array<{ id: string; origin_scope: string; inherited: boolean; key_source: string; is_effective_default: boolean }> }) => {
        assert.equal(calls.length, 1)
        assert.equal(calls[0].method, 'GET')
        assert.equal(calls[0].url, '/api/v1/workspaces/acme/model-providers/effective')
        assert.equal(res.model_providers.length, 1)
        assert.equal(res.model_providers[0].origin_scope, 'instance')
        assert.equal(res.model_providers[0].inherited, true)
      },
    )
  })
})

test('providers.projectEffective GETs /projects/{id}/model-providers/effective and unwraps {model_providers}', async () => {
  await withFetch(() => json(200, { model_providers: [effectiveRow({ origin_scope: 'workspace', inherited: true, key_source: 'inherited' })] }), (calls) => {
    return api.providers.projectEffective('prj_1').then(
      (res: { model_providers: Array<{ id: string; origin_scope: string; inherited: boolean; key_source: string; is_effective_default: boolean }> }) => {
        assert.equal(calls.length, 1)
        assert.equal(calls[0].method, 'GET')
        assert.equal(calls[0].url, '/api/v1/projects/prj_1/model-providers/effective')
        assert.equal(res.model_providers.length, 1)
        assert.equal(res.model_providers[0].origin_scope, 'workspace')
        assert.equal(res.model_providers[0].key_source, 'inherited')
      },
    )
  })
})

test('providers.personalEffective GETs /me/model-providers/effective and unwraps {model_providers}', async () => {
  await withFetch(() => json(200, { model_providers: [effectiveRow({ origin_scope: 'user', inherited: false, key_source: 'own', is_effective_default: true })] }), (calls) => {
    return api.providers.personalEffective().then(
      (res: { model_providers: Array<{ id: string; origin_scope: string; inherited: boolean; key_source: string; is_effective_default: boolean }> }) => {
        assert.equal(calls.length, 1)
        assert.equal(calls[0].method, 'GET')
        assert.equal(calls[0].url, '/api/v1/me/model-providers/effective')
        assert.equal(res.model_providers.length, 1)
        assert.equal(res.model_providers[0].origin_scope, 'user')
        assert.equal(res.model_providers[0].inherited, false)
      },
    )
  })
})

test('effective list rows carry scope metadata with no api_key/token field required', async () => {
  // m2-plan: effective views expose origin_scope, inherited, api_key_set
  // (effective key), key_source and is_effective_default — sanitized
  // metadata only. The client must parse such rows as-is: no credential
  // field may be required (or tolerated) on a list row.
  const rows = [
    effectiveRow({ id: 'mp_own', workspace_id: null, project_id: null, owner_user_id: 'usr_1', origin_scope: 'user', inherited: false, key_source: 'own', is_effective_default: true }),
    effectiveRow({ id: 'mp_inh', workspace_id: null, project_id: null, owner_user_id: null, origin_scope: 'instance', inherited: true, key_source: 'inherited', is_effective_default: false }),
  ]
  await withFetch(() => json(200, { model_providers: rows }), (calls) => {
    return api.providers.personalEffective().then((res: { model_providers: Array<Record<string, unknown>> }) => {
      assert.equal(calls.length, 1)
      assert.deepEqual(res.model_providers, rows)
      const [own, inh] = res.model_providers
      assert.equal(own.key_source, 'own')
      assert.equal(own.api_key_set, true)
      assert.equal(own.is_effective_default, true)
      assert.equal(inh.origin_scope, 'instance')
      assert.equal(inh.inherited, true)
      assert.equal(inh.key_source, 'inherited')
      assert.equal(inh.is_effective_default, false)
      for (const row of res.model_providers) {
        assert.ok(!('api_key' in row), 'list rows must not carry a plaintext key field')
        assert.ok(!('token' in row), 'list rows must not carry a token field')
      }
    })
  })
})

// ------------------------------------------------------------- patching ----

test('providers.patch sends api_key:"" verbatim to clear a stored key', async () => {
  // m2-plan PATCH semantics: absent api_key = keep the key, api_key:"" =
  // clear it, non-empty = rotate. Clearing must therefore send an explicit
  // empty string — the client must not strip falsy values — and an omitted
  // api_key must stay absent from the body.
  await withFetch(
    () => json(200, { model_provider: providerRow() }),
    async (calls) => {
      await api.providers.patch('mp_1', { api_key: '' })
      await api.providers.patch('mp_1', { name: 'renamed' })

      assert.equal(calls.length, 2)
      for (const call of calls) {
        assert.equal(call.method, 'PATCH')
        assert.equal(call.url, '/api/v1/model-providers/mp_1')
      }
      assert.deepEqual(calls[0].body, { api_key: '' })
      assert.ok('api_key' in (calls[0].body as object), 'clearing must send api_key:"" explicitly')
      assert.equal((calls[0].body as { api_key: string }).api_key, '')
      assert.deepEqual(calls[1].body, { name: 'renamed' })
      assert.ok(!('api_key' in (calls[1].body as object)), 'an omitted api_key must stay absent (keep semantics)')
    },
  )
})

// ------------------------------------------------------ key overrides ------

test('personal key overrides carry the selected project/workspace context', async () => {
  await withFetch(
    () => json(200, { model_provider: providerRow(), override: { provider_id: 'mp_1', cleared: false, api_key_set: true } }),
    async (calls) => {
      await api.providers.override.put('user', 'mp_1', { api_key: 'sk-personal' }, { projectId: 'prj_1' })
      await api.providers.override.put('user', 'mp_1', { cleared: true }, { workspace: 'acme' })
      await api.providers.override.put('user', 'mp_1', { api_key: 'sk-precedence' }, { projectId: 'prj_2', workspace: 'ignored' })

      assert.deepEqual(calls.map((call) => call.url), [
        '/api/v1/me/model-providers/mp_1/key-override?project_id=prj_1',
        '/api/v1/me/model-providers/mp_1/key-override?workspace=acme',
        '/api/v1/me/model-providers/mp_1/key-override?project_id=prj_2',
      ])
      assert.deepEqual(calls[0].body, { api_key: 'sk-personal' })
      assert.deepEqual(calls[1].body, { cleared: true })
    },
  )
})

test('scoped key overrides use their route ref and delete keeps the personal context', async () => {
  await withFetch(
    (call) => call.method === 'DELETE'
      ? json(200, { ok: true })
      : json(200, { model_provider: providerRow(), override: { provider_id: 'mp_1', cleared: false, api_key_set: true } }),
    async (calls) => {
      await api.providers.override.put('workspace', 'mp_1', { api_key: 'sk-ws' }, { ref: 'acme' })
      await api.providers.override.put('project', 'mp_1', { api_key: 'sk-project' }, { ref: 'prj_1' })
      await api.providers.override.delete('user', 'mp_1', { projectId: 'prj_1' })

      assert.deepEqual(calls.map((call) => `${call.method} ${call.url}`), [
        'PUT /api/v1/workspaces/acme/model-providers/mp_1/key-override',
        'PUT /api/v1/projects/prj_1/model-providers/mp_1/key-override',
        'DELETE /api/v1/me/model-providers/mp_1/key-override?project_id=prj_1',
      ])
    },
  )
})

// ------------------------------------------------- credential hygiene ------

test('provider calls keep credentials in JSON bodies only, never in URLs', async () => {
  // The api_key travels in the JSON body of creates/patch only: every call
  // must hit its exact collection/resource path (no ?api_key=… / ?token=…
  // query). A query-string leak would change the URL and fail these.
  const secret = 'never-place-me-in-a-query-string'
  const createPaths = new Set([
    '/api/v1/workspaces/acme/model-providers',
    '/api/v1/projects/prj_1/model-providers',
    '/api/v1/me/model-providers',
  ])
  await withFetch(
    (call) => {
      if (call.method === 'POST' && createPaths.has(call.url)) {
        return json(201, { model_provider: providerRow(), api_key: secret })
      }
      if (call.method === 'PATCH' && call.url === '/api/v1/model-providers/mp_1') {
        return json(200, { model_provider: providerRow() })
      }
      throw new Error(`unexpected request: ${call.method} ${call.url}`)
    },
    async (calls) => {
      const data = { preset: 'anthropic', name: 'leaky', slug: 'leaky', api_key: secret }
      await api.providers.wsCreate('acme', data)
      await api.providers.projectCreate('prj_1', data)
      await api.providers.personalCreate(data)
      await api.providers.patch('mp_1', { api_key: secret })

      assert.equal(calls.length, 4)
      for (const call of calls) {
        assert.ok(!call.url.includes(secret), `credential leaked into ${call.url}`)
        assert.doesNotMatch(call.url, /[?&](api_key|token|access_token|key)=/i)
        // The credential did ride in the JSON body (positive control).
        assert.equal((call.body as { api_key?: string }).api_key, secret)
      }
    },
  )
})