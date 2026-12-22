/**
 * Manual model catalogs: expected web API type and client contract.
 *
 * Contract source: docs/provider-models-plan.md — a provider carries only
 * `models: ProviderModel[]`, where each row is `{id, enabled, is_default}`.
 * `default_model` is derived by the API and returned alongside the sanitized
 * provider; it is never a stored ModelProvider field.
 *
 * Run with the repository's dependency-free harness:
 *
 *     node --test web/test/provider-models-api.test.ts
 */
import test from 'node:test'
import assert from 'node:assert/strict'

import type { ModelProvider, ProviderModel } from '../src/api.ts'
import { api } from '../src/api.ts'

// ---------------------------------------------------------------- harness --

type Call = { url: string; method: string; body: unknown }

/** Replace only the network boundary, as in providers-api.test.ts. */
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

function model(id: string, enabled: boolean, isDefault: boolean): ProviderModel {
  return { id, enabled, is_default: isDefault }
}

function provider(over: { models?: ProviderModel[] } = {}): ModelProvider {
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
    models: over.models ?? [],
    api_key_set: false,
    created_by: 'usr_1',
    created_at: '2026-01-01T00:00:00Z',
  }
}

function assertNoCredentialFields(row: Record<string, unknown>, label: string): void {
  for (const field of ['api_key', 'apiKey', 'token', 'access_token', 'secret', 'credential', 'api_key_encrypted']) {
    assert.ok(!(field in row), `${label} must not require or carry ${field}`)
  }
}

// ------------------------------------------------------- client surface ----

test('api.providers exposes the planned models.put surface', () => {
  const providers = (api as Record<string, unknown>).providers as Record<string, unknown> | undefined
  assert.ok(providers, 'api.providers is missing')

  const models = providers.models as Record<string, unknown> | undefined
  assert.ok(models, 'api.providers.models is missing — manual model catalog surface not implemented')
  assert.equal(typeof models.put, 'function', 'api.providers.models.put is missing')
})

// ------------------------------------------------------------- catalog -----

test('providers.models.put sends the exact non-empty array and unwraps the derived response', async () => {
  // The client must preserve IDs (including slashes and casing), order, and
  // every required flag. The explicit non-first default is supplied by the API
  // as default_model; the client must not replace it with the first enabled ID.
  const entries: ProviderModel[] = [
    model('claude-sonnet-4.5', true, false),
    model('gpt-5', true, true),
    model('disabled/model', false, false),
  ]
  const returnedProvider = provider({ models: entries })
  const payload = {
    model_provider: returnedProvider,
    models: entries,
    default_model: 'gpt-5',
  }

  await withFetch(
    () => json(200, payload),
    async (calls) => {
      const result = await api.providers.models.put('mp_1', entries)

      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'PUT')
      assert.equal(calls[0].url, '/api/v1/model-providers/mp_1/models')
      assert.deepEqual(calls[0].body, { models: entries })
      assert.deepEqual((calls[0].body as { models: ProviderModel[] }).models, entries)

      assert.deepEqual(result, payload)
      assert.deepEqual(result.model_provider.models, entries)
      assert.equal(result.default_model, 'gpt-5')

      for (const row of result.models) {
        assert.deepEqual(Object.keys(row).sort(), ['enabled', 'id', 'is_default'])
        assertNoCredentialFields(row as Record<string, unknown>, 'model row')
      }
    },
  )
})

test('providers.models.put sends an empty catalog verbatim and preserves the empty derived default', async () => {
  const entries: ProviderModel[] = []
  const returnedProvider = provider({ models: entries })
  const payload = {
    model_provider: returnedProvider,
    models: entries,
    default_model: '',
  }

  await withFetch(
    () => json(200, payload),
    async (calls) => {
      const result = await api.providers.models.put('mp_empty', entries)

      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'PUT')
      assert.equal(calls[0].url, '/api/v1/model-providers/mp_empty/models')
      assert.deepEqual(calls[0].body, { models: [] })
      assert.deepEqual(result, payload)
      assert.deepEqual(result.models, [])
      assert.equal(result.default_model, '')
    },
  )
})

test('providers.models.put preserves disabled entries and has no default for an all-disabled catalog', async () => {
  const entries: ProviderModel[] = [
    model('legacy-model', false, false),
    model('another/disabled', false, false),
  ]
  const returnedProvider = provider({ models: entries })
  const payload = {
    model_provider: returnedProvider,
    models: entries,
    default_model: '',
  }

  await withFetch(
    () => json(200, payload),
    async (calls) => {
      const result = await api.providers.models.put('mp_disabled', entries)

      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'PUT')
      assert.equal(calls[0].url, '/api/v1/model-providers/mp_disabled/models')
      assert.deepEqual(calls[0].body, { models: entries })
      assert.deepEqual(result.models, entries)
      assert.ok(result.models.every((row) => row.enabled === false))
      assert.equal(result.default_model, '')

      for (const row of result.models) {
        assertNoCredentialFields(row as Record<string, unknown>, 'disabled model row')
      }
    },
  )
})