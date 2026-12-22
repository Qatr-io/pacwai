/**
 * Dynamic model discovery: expected web API client and catalog-merge contract.
 *
 * Contract source: docs/provider-models-plan.md —
 *   - the action is `POST /model-providers/{id}/models/discover`, no body;
 *     success reply is `{"models":["id",…],"skipped":0,"truncated":false}`;
 *   - discovered IDs merge into the existing draft without changing present
 *     entries (order, enabled, default); new IDs are enabled and non-default;
 *     an empty discovery result never empties the catalog.
 *
 * Run with the repository's dependency-free harness:
 *
 *     node --test web/test/provider-models-discovery.test.ts
 */
import test from 'node:test'
import assert from 'node:assert/strict'

import type { ProviderModel } from '../src/api.ts'
import { api } from '../src/api.ts'
import { MODEL_CATALOG_LIMIT } from '../src/modelCatalog.ts'

// ---------------------------------------------------------------- harness --

type Call = { url: string; method: string; body: unknown }

/** Replace only the network boundary, as in provider-models-api.test.ts. */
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

// ------------------------------------------------------- client surface ----

/** Approved wire shape of the discovery success reply. */
interface DiscoveredModels {
  models: string[]
  skipped: number
  truncated: boolean
}

/** Resolve api.providers.models.discover, failing loudly while it is absent. */
function discoverFn(): (id: string) => Promise<DiscoveredModels> {
  const providers = (api as Record<string, unknown>).providers as Record<string, unknown> | undefined
  const models = providers?.models as Record<string, unknown> | undefined
  const discover = models?.discover as ((id: string) => Promise<DiscoveredModels>) | undefined
  assert.equal(
    typeof discover,
    'function',
    'api.providers.models.discover is missing — discovery client not implemented',
  )
  return discover as (id: string) => Promise<DiscoveredModels>
}

test('api.providers exposes the planned models.discover surface', () => {
  const providers = (api as Record<string, unknown>).providers as Record<string, unknown> | undefined
  assert.ok(providers, 'api.providers is missing')

  const models = providers.models as Record<string, unknown> | undefined
  assert.ok(models, 'api.providers.models is missing')
  assert.equal(
    typeof models.discover,
    'function',
    'api.providers.models.discover is missing — discovery endpoint not implemented',
  )
})

// ------------------------------------------------------------ discovery ----

test('providers.models.discover POSTs the discover route with no body and unwraps the reply', async () => {
  const payload: DiscoveredModels = {
    models: ['claude-sonnet-4.5', 'gpt-5', 'openrouter/meta-llama/llama-3'],
    skipped: 2,
    truncated: true,
  }

  await withFetch(
    () => json(200, payload),
    async (calls) => {
      const discover = discoverFn()
      const result = await discover('mp_1')

      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'POST')
      assert.equal(calls[0].url, '/api/v1/model-providers/mp_1/models/discover')
      assert.equal(calls[0].body, undefined, 'discover must send no request body')

      // The client unwraps the JSON body verbatim: string IDs kept as-is
      // (slashes and casing preserved), skipped/truncated passed through.
      assert.deepEqual(result, payload)
      assert.deepEqual(result.models, ['claude-sonnet-4.5', 'gpt-5', 'openrouter/meta-llama/llama-3'])
      assert.equal(result.skipped, 2)
      assert.equal(result.truncated, true)
    },
  )
})

test('providers.models.discover passes an empty discovery result through unchanged', async () => {
  const payload: DiscoveredModels = { models: [], skipped: 0, truncated: false }

  await withFetch(
    () => json(200, payload),
    async (calls) => {
      const discover = discoverFn()
      const result = await discover('mp_empty')

      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'POST')
      assert.equal(calls[0].url, '/api/v1/model-providers/mp_empty/models/discover')
      assert.equal(calls[0].body, undefined, 'discover must send no request body')
      assert.deepEqual(result, payload)
      assert.deepEqual(result.models, [])
    },
  )
})

// ------------------------------------------------- catalog merge helper ----

/** Load mergeDiscoveredModels from the (planned) pure catalog module. */
async function mergeFn(): Promise<(current: ProviderModel[], discovered: string[]) => ProviderModel[]> {
  const mod = (await import('../src/modelCatalog.ts')) as {
    mergeDiscoveredModels?: (current: ProviderModel[], discovered: string[]) => ProviderModel[]
  }
  assert.equal(
    typeof mod.mergeDiscoveredModels,
    'function',
    'mergeDiscoveredModels is missing from ../src/modelCatalog.ts',
  )
  return mod.mergeDiscoveredModels as (current: ProviderModel[], discovered: string[]) => ProviderModel[]
}

test('mergeDiscoveredModels preserves existing entries, order, and flags, appending only new IDs', async () => {
  const merge = await mergeFn()
  const current: ProviderModel[] = [
    { id: 'claude-sonnet-4.5', enabled: true, is_default: true },
    { id: 'gpt-5', enabled: false, is_default: false },
    { id: 'legacy/model', enabled: true, is_default: false },
  ]
  const snapshot = structuredClone(current)

  const merged = merge(current, ['gpt-5', 'claude-opus-4.6', 'new-model'])

  // Present entries keep order and flags untouched; new IDs append in
  // discovery order as {id, enabled: true, is_default: false}.
  assert.deepEqual(merged, [
    { id: 'claude-sonnet-4.5', enabled: true, is_default: true },
    { id: 'gpt-5', enabled: false, is_default: false },
    { id: 'legacy/model', enabled: true, is_default: false },
    { id: 'claude-opus-4.6', enabled: true, is_default: false },
    { id: 'new-model', enabled: true, is_default: false },
  ])
  assert.deepEqual(current, snapshot, 'the pure helper must not mutate the current catalog')
})

test('mergeDiscoveredModels deduplicates against current entries and within the discovery list', async () => {
  const merge = await mergeFn()
  const current: ProviderModel[] = [
    { id: 'kept-disabled', enabled: false, is_default: false },
    { id: 'kept-default', enabled: true, is_default: true },
  ]

  const merged = merge(current, ['kept-disabled', 'brand-new', 'brand-new'])

  // A discovered ID already present never re-adds the row nor flips its
  // flags; repeats inside the discovery list append the ID only once.
  assert.deepEqual(merged, [
    { id: 'kept-disabled', enabled: false, is_default: false },
    { id: 'kept-default', enabled: true, is_default: true },
    { id: 'brand-new', enabled: true, is_default: false },
  ])
})

test('mergeDiscoveredModels never clears the current catalog on an empty discovery result', async () => {
  const merge = await mergeFn()
  const current: ProviderModel[] = [
    { id: 'a-model', enabled: true, is_default: false },
    { id: 'b-model', enabled: false, is_default: true },
  ]
  const snapshot = structuredClone(current)

  assert.deepEqual(merge(current, []), current, 'an empty result must leave the catalog intact')
  assert.deepEqual(current, snapshot, 'the pure helper must not mutate the current catalog')

  // Degenerate combinations stay coherent.
  assert.deepEqual(merge([], []), [])
  assert.deepEqual(merge([], ['only']), [{ id: 'only', enabled: true, is_default: false }])
})

test('mergeDiscoveredModels stops at the backend catalog limit', async () => {
  const merge = await mergeFn()
  const current: ProviderModel[] = Array.from({ length: MODEL_CATALOG_LIMIT - 1 }, (_, index) => ({
    id: `existing-${index}`,
    enabled: true,
    is_default: false,
  }))
  const snapshot = structuredClone(current)

  const merged = merge(current, ['new-a', 'new-b', 'existing-0'])

  assert.equal(merged.length, MODEL_CATALOG_LIMIT)
  assert.deepEqual(merged.slice(0, -1), current, 'existing rows must remain unchanged and in order')
  assert.deepEqual(merged[merged.length - 1], { id: 'new-a', enabled: true, is_default: false })
  assert.deepEqual(current, snapshot, 'the capped merge must not mutate its input')

  const fromEmpty = merge(
    [],
    Array.from({ length: MODEL_CATALOG_LIMIT + 1 }, (_, index) => `model-${index}`),
  )
  assert.equal(fromEmpty.length, MODEL_CATALOG_LIMIT)
  assert.equal(fromEmpty[fromEmpty.length - 1]?.id, `model-${MODEL_CATALOG_LIMIT - 1}`)
})