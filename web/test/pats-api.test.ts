/**
 * PAT API client contract: existing tokens remain listable/revocable, while
 * creation is disabled and PAT responses are metadata-only.
 *
 * Run with:
 *
 *     cd web && node --test test/pats-api.test.ts
 *
 * The public response-shape assertions are runtime checks against the real
 * fetch wrapper. TypeScript-only removal assertions live in
 * `write-only-client-types.test.ts`, which can be checked without adding
 * Node type declarations to this project.
 */
import test from 'node:test'
import assert from 'node:assert/strict'

import { api } from '../src/api.ts'
import type { Pat } from '../src/api.ts'

const BASE = '/api/v1'

type Call = { url: string; method: string; body: unknown }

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

function patRow(over: Partial<Pat> = {}): Pat {
  return {
    id: 'pat_1',
    user_id: 'usr_1',
    name: 'existing CLI token',
    expires_at: null,
    created_at: '2026-01-01T00:00:00Z',
    ...over,
  }
}

function assertExactKeys(value: unknown, expected: string[], label: string): void {
  assert.equal(typeof value, 'object', `${label} must be an object`)
  assert.ok(value !== null && !Array.isArray(value), `${label} must be a plain object`)
  const record = value as Record<string, unknown>
  assert.deepEqual(Object.keys(record).sort(), [...expected].sort(), `${label} has the wrong keys`)
}

test('api.pats keeps list/delete but does not expose the disabled create operation', () => {
  const pats = (api as Record<string, unknown>).pats as Record<string, unknown> | undefined
  assert.ok(pats, 'api.pats is missing')
  assert.equal(typeof pats.list, 'function', 'api.pats.list must remain available')
  assert.equal(typeof pats.delete, 'function', 'api.pats.delete must remain available')
  assert.equal(
    'create' in pats,
    false,
    'api.pats.create must be removed because PAT creation is disabled',
  )
})

test('api.pats.list returns metadata-only PAT rows with no token field or plaintext', async () => {
  const token = 'pac_existing_token_never_returned'
  const pat = patRow()

  await withFetch(() => json(200, { pats: [pat] }), (calls) => {
    return api.pats.list().then((res) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'GET')
      assert.equal(calls[0].url, `${BASE}/pats`)
      assert.equal(calls[0].body, undefined)
      assertExactKeys(res, ['pats'], 'api.pats.list response')
      assert.deepEqual(res, { pats: [pat] })
      assertExactKeys(res.pats[0], ['id', 'user_id', 'name', 'expires_at', 'created_at'], 'PAT row')
      assert.ok(!('token' in res.pats[0]), 'PAT row must not contain token')
      assert.ok(!JSON.stringify(res).includes(token), 'PAT response must not contain plaintext')
    })
  })
})

test('api.pats.delete preserves revocation of an existing PAT', async () => {
  const response = { ok: true }

  await withFetch(() => json(200, response), (calls) => {
    return api.pats.delete('pat_1').then((res) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'DELETE')
      assert.equal(calls[0].url, `${BASE}/pats/pat_1`)
      assert.equal(calls[0].body, undefined)
      assert.deepEqual(res, response)
    })
  })
})