/**
 * Account preferences + personal secrets: API client contract.
 *
 * HARNESS
 * web/node_modules ships no JS test runner (no vitest, jest, jsdom or
 * @testing-library) and this slice forbids adding dependencies, so these
 * tests run on Node's built-in runner using Node >=23 native TS type
 * stripping:
 *
 *     cd web && node --test test/account-preferences-api.test.ts
 *
 * The file lives outside `web/src` on purpose: tsconfig include is
 * ["src", "vite.config.ts"], so `npm run typecheck` stays green and needs no
 * @types/node. Only the network boundary is stubbed (globalThis.fetch);
 * everything else exercises the real `web/src/api.ts` module.
 *
 * CONTRACT SOURCE OF TRUTH
 *   /tmp/opencode/pacwai-write-only-spec.md — personal Git credentials remain
 *   write-only: token in the create request, metadata-only {secret} response.
 */
import test from 'node:test'
import assert from 'node:assert/strict'

import { api, ApiError } from '../src/api.ts'
import type { SecretKind } from '../src/api.ts'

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

function assertExactKeys(value: unknown, expected: string[], label: string): void {
  assert.equal(typeof value, 'object', `${label} must be an object`)
  assert.ok(value !== null && !Array.isArray(value), `${label} must be a plain object`)
  const record = value as Record<string, unknown>
  assert.deepEqual(Object.keys(record).sort(), [...expected].sort(), `${label} has the wrong top-level keys`)
}

/** Mirrors internal/models.User on the wire (preferred_agent included). */
function userRow(over: Record<string, unknown> = {}) {
  return {
    id: 'usr_1',
    email: 'ada@example.com',
    display_name: 'Ada',
    org_role: 'member',
    status: 'active',
    preferred_agent: 'opencode',
    created_at: '2026-01-01T00:00:00Z',
    ...over,
  }
}

/** Mirrors internal/models.UserSecret on the wire (metadata only). */
function secretRow(kind: SecretKind, over: Record<string, unknown> = {}) {
  return {
    id: 'usec_1',
    user_id: 'usr_1',
    kind,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    ...over,
  }
}

// ------------------------------------------------------- client surface ----

test('api exposes the account preference and personal secrets surface', () => {
  const account = (api as Record<string, unknown>).account as
    | Record<string, unknown>
    | undefined
  assert.ok(account, 'api.account is missing — account preference update not implemented')
  assert.equal(typeof account.patch, 'function', 'api.account.patch is missing')

  const secrets = (api as Record<string, unknown>).secrets as
    | Record<string, unknown>
    | undefined
  assert.ok(secrets, 'api.secrets is missing — personal secrets surface not implemented')
  for (const method of ['list', 'create', 'delete']) {
    assert.equal(typeof secrets[method], 'function', `api.secrets.${method} is missing`)
  }
})

// ------------------------------------------------- account preference ------

test('account.patch PATCHes /api/v1/me with preferred_agent and unwraps {user}', async () => {
  await withFetch(
    () => json(200, { user: userRow({ preferred_agent: 'opencode' }) }),
    (calls) => {
      return api.account.patch({ preferred_agent: 'opencode' }).then((res: { user: { preferred_agent: string } }) => {
        assert.equal(calls.length, 1)
        assert.equal(calls[0].method, 'PATCH')
        assert.equal(calls[0].url, '/api/v1/me')
        assert.deepEqual(calls[0].body, { preferred_agent: 'opencode' })
        assert.equal(res.user.preferred_agent, 'opencode')
      })
    },
  )
})

test('account.patch surfaces the 400 for a non-allow-listed runtime', async () => {
  // internal/domain validatePreferredAgent: only "opencode" is accepted;
  // anything else is org.ErrInvalidf -> 400 code "invalid". The client must
  // not paper over the rejection.
  await withFetch(
    () => json(400, { error: { code: 'invalid', message: 'preferred_agent must be "opencode"' } }),
    () => {
      return assert
        .rejects(api.account.patch({ preferred_agent: 'claude' }), (err: unknown) => {
          assert.ok(err instanceof ApiError, 'expected an ApiError')
          assert.equal((err as ApiError).status, 400)
          assert.equal((err as ApiError).code, 'invalid')
          return true
        })
        .then(() => undefined)
    },
  )
})

// ------------------------------------------------------ personal secrets ---

test('secrets.list GETs /me/secrets and unwraps the Git-only list', async () => {
  await withFetch(
    () => json(200, { secrets: [secretRow('git')] }),
    (calls) => {
      return api.secrets.list().then((res: { secrets: Array<{ kind: SecretKind }> }) => {
        assert.equal(calls.length, 1)
        assert.equal(calls[0].method, 'GET')
        assert.equal(calls[0].url, '/api/v1/me/secrets')
        assert.deepEqual(
          res.secrets.map((s) => s.kind),
          ['git'],
        )
      })
    },
  )
})

test('secrets.create keeps the token in the request and returns metadata-only {secret}', async () => {
  const token = 'personal-git-credential-never-returned'
  const secret = secretRow('git')

  await withFetch(
    () => json(201, { secret }),
    (calls) => {
      return api.secrets
        .create({ kind: 'git', token })
        .then((res: { secret: { kind: SecretKind } }) => {
          assert.equal(calls.length, 1)
          assert.equal(calls[0].method, 'POST')
          assert.equal(calls[0].url, '/api/v1/me/secrets')
          assert.deepEqual(calls[0].body, { kind: 'git', token })
          assertExactKeys(res, ['secret'], 'secrets.create response')
          assert.deepEqual(res, { secret })
          assert.equal(res.secret.kind, 'git')
          assert.ok(!('token' in res), 'secrets.create response must not contain token')
          assert.ok(!JSON.stringify(res).includes(token), 'secrets.create response must not contain plaintext')
        })
    },
  )
})

test('secrets.create surfaces the 409 when the kind is already stored', async () => {
  // internal/domain CreateUserSecret: UNIQUE(user_id, kind) -> conflict.
  await withFetch(
    () => json(409, { error: { code: 'conflict', message: 'a git credential is already stored' } }),
    () => {
      return assert
        .rejects(api.secrets.create({ kind: 'git', token: 'x' }), (err: unknown) => {
          assert.ok(err instanceof ApiError, 'expected an ApiError')
          assert.equal((err as ApiError).status, 409)
          assert.equal((err as ApiError).code, 'conflict')
          return true
        })
        .then(() => undefined)
    },
  )
})

test('secrets.delete DELETEs /me/secrets/git and resolves on 204', async () => {
  await withFetch(() => new Response(null, { status: 204 }), (calls) => {
    return api.secrets.delete('git').then((res: unknown) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'DELETE')
      assert.equal(calls[0].url, '/api/v1/me/secrets/git')
      assert.equal(res, undefined)
    })
  })
})

test('secrets calls never put the token in the request url', async () => {
  // The token travels in the JSON body only: create must POST to the exact
  // collection path (no ?token=… query), delete to the exact kind path. A
  // query-string leak would change the URL and fail these assertions.
  const token = 'never-place-me-in-a-query-string'
  await withFetch(
    (call) => {
      if (call.method === 'POST' && call.url === '/api/v1/me/secrets') {
        return json(201, { secret: secretRow('git') })
      }
      if (call.method === 'DELETE' && call.url === '/api/v1/me/secrets/git') {
        return new Response(null, { status: 204 })
      }
      throw new Error(`unexpected request: ${call.method} ${call.url}`)
    },
    async (calls) => {
      await api.secrets.create({ kind: 'git', token })
      await api.secrets.delete('git')

      assert.equal(calls.length, 2)
      for (const call of calls) {
        assert.ok(!call.url.includes(token), `credential leaked into ${call.url}`)
        assert.doesNotMatch(call.url, /[?&](token|access_token|api_key)=/i)
      }
    },
  )
})