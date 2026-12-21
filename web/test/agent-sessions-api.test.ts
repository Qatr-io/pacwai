/**
 * B3 — console Sessions / Open IDE: API client contract.
 *
 * HARNESS
 * web/node_modules ships no JS test runner (no vitest, jest, jsdom or
 * @testing-library) and B3 forbids adding dependencies, so these tests run on
 * Node's built-in runner using Node >=23 native TS type stripping:
 *
 *     cd web && node --test test/agent-sessions-api.test.ts
 *
 * The file lives outside `web/src` on purpose: tsconfig include is
 * ["src", "vite.config.ts"], so `npm run typecheck` stays green and needs no
 * @types/node. Only the network boundary is stubbed (globalThis.fetch);
 * everything else exercises the real `web/src/api.ts` module.
 *
 * CONTRACT SOURCE OF TRUTH (read from the Go handlers, not guessed)
 *   internal/api/router.go            routes -> /api/v1/projects/{id}/agent-sessions...
 *   internal/api/handlers_sessions.go envelopes {sessions:[...]} / {session} / 204 delete
 *   internal/api/ide_access.go        open-ide -> {"url": ...}; 503 code session_not_ready
 *   internal/api/httpx.go             409 -> error.code "conflict"
 *   internal/api/ide.go               ideRoutePrefix = "/api/v1/vscode/"
 *   internal/models/sessions.go       status in created|running|stopped|error
 */
import test from 'node:test'
import assert from 'node:assert/strict'

import { api, ApiError } from '../src/api.ts'

const PROJECT = 'proj_1'
const SESSION = 'sess_1'
const SCOPE = `/api/v1/projects/${PROJECT}/agent-sessions`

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

/** Mirrors internal/models.AgentSession on the wire. */
function sessionRow(over: Record<string, unknown> = {}) {
  return {
    id: SESSION,
    user_id: 'user_1',
    project_id: PROJECT,
    agent_id: 'agent_1',
    title: 'Wire up auth',
    ref: 'main',
    status: 'created',
    saved: false,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    ...over,
  }
}

// ------------------------------------------------------- client surface ----

test('api.agentSessions exposes the B3 session surface', () => {
  const group = (api as Record<string, unknown>).agentSessions as
    | Record<string, unknown>
    | undefined

  assert.ok(group, 'api.agentSessions is missing — B3 API client not implemented')
  for (const method of ['list', 'create', 'get', 'patch', 'start', 'stop', 'delete', 'openIde']) {
    assert.equal(
      typeof group[method],
      'function',
      `api.agentSessions.${method} is missing`,
    )
  }
})

// ------------------------------------------------------------- read path ---

test('list GETs the project session collection and unwraps {sessions}', async () => {
  await withFetch(() => json(200, { sessions: [sessionRow(), sessionRow({ id: 'sess_2', status: 'running' })] }), (calls) => {
    return api.agentSessions.list(PROJECT).then((res: { sessions: unknown[] }) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'GET')
      assert.equal(calls[0].url, SCOPE)
      assert.equal(res.sessions.length, 2)
      assert.deepEqual(
        res.sessions.map((s) => (s as { status: string }).status),
        ['created', 'running'],
      )
    })
  })
})

test('get GETs one session and unwraps {session}', async () => {
  await withFetch(() => json(200, { session: sessionRow({ status: 'running' }) }), (calls) => {
    return api.agentSessions.get(PROJECT, SESSION).then((res: { session: { id: string; status: string } }) => {
      assert.equal(calls[0].method, 'GET')
      assert.equal(calls[0].url, `${SCOPE}/${SESSION}`)
      assert.equal(res.session.id, SESSION)
      assert.equal(res.session.status, 'running')
    })
  })
})

// ------------------------------------------------------------ write path ---

test('create POSTs title and git ref only — no agent selector', async () => {
  await withFetch(() => json(201, { session: sessionRow() }), (calls) => {
    return api
      .agentSessions.create(PROJECT, { title: 'Wire up auth', ref: 'main' })
      .then((res: { session: { id: string } }) => {
        assert.equal(calls.length, 1)
        assert.equal(calls[0].method, 'POST')
        assert.equal(calls[0].url, SCOPE)
        // Plan: "create a session (title + optional git ref only)" and
        // "Do not add an agent selector: the current pod launch does not
        // consume agent_id."
        assert.deepEqual(calls[0].body, { title: 'Wire up auth', ref: 'main' })
        assert.equal('agent_id' in (calls[0].body as object), false)
        assert.equal(res.session.id, SESSION)
      })
  })
})

test('create omits ref when the caller leaves it blank', async () => {
  await withFetch(() => json(201, { session: sessionRow({ ref: null }) }), (calls) => {
    return api.agentSessions.create(PROJECT, { title: 'Scratch' }).then(() => {
      assert.deepEqual(calls[0].body, { title: 'Scratch' })
    })
  })
})

test('patch PATCHes the session and unwraps {session}', async () => {
  await withFetch(() => json(200, { session: sessionRow({ title: 'Renamed', saved: true }) }), (calls) => {
    return api
      .agentSessions.patch(PROJECT, SESSION, { title: 'Renamed', saved: true })
      .then((res: { session: { title: string; saved: boolean } }) => {
        assert.equal(calls[0].method, 'PATCH')
        assert.equal(calls[0].url, `${SCOPE}/${SESSION}`)
        assert.deepEqual(calls[0].body, { title: 'Renamed', saved: true })
        assert.equal(res.session.title, 'Renamed')
        assert.equal(res.session.saved, true)
      })
  })
})

for (const action of ['start', 'stop'] as const) {
  test(`${action} POSTs /${action} on the session and unwraps {session}`, async () => {
    const status = action === 'start' ? 'running' : 'stopped'
    await withFetch(() => json(200, { session: sessionRow({ status }) }), (calls) => {
      return api.agentSessions[action](PROJECT, SESSION).then((res: { session: { status: string } }) => {
        assert.equal(calls[0].method, 'POST')
        assert.equal(calls[0].url, `${SCOPE}/${SESSION}/${action}`)
        assert.equal(res.session.status, status)
      })
    })
  })
}

test('delete DELETEs the session and resolves on 204 with no body', async () => {
  await withFetch(() => new Response(null, { status: 204 }), (calls) => {
    return api.agentSessions.delete(PROJECT, SESSION).then((res: unknown) => {
      assert.equal(calls[0].method, 'DELETE')
      assert.equal(calls[0].url, `${SCOPE}/${SESSION}`)
      assert.equal(res, undefined)
    })
  })
})

// -------------------------------------------------------------- Open IDE ---

test('openIde POSTs the handshake once and returns the relative url', async () => {
  await withFetch(() => json(200, { url: `/api/v1/vscode/${SESSION}/` }), (calls) => {
    return api.agentSessions.openIde(PROJECT, SESSION).then((res: { url: string }) => {
      assert.equal(calls.length, 1, 'handshake must be a single request — no client retry/polling')
      assert.equal(calls[0].method, 'POST')
      assert.equal(calls[0].url, `${SCOPE}/${SESSION}/open-ide`)
      assert.equal(res.url, `/api/v1/vscode/${SESSION}/`)
    })
  })
})

test('openIde never puts an IDE token in the request url or the returned url', async () => {
  await withFetch(() => json(200, { url: `/api/v1/vscode/${SESSION}/` }), (calls) => {
    return api.agentSessions.openIde(PROJECT, SESSION).then((res: { url: string }) => {
      for (const call of calls) {
        assert.ok(!/[?&](token|ide_token|auth)=/i.test(call.url), `token leaked into ${call.url}`)
        assert.ok(!call.url.includes('ey'), 'request url should not carry a JWT-ish blob')
      }
      // The handshake sets the token via an HttpOnly cookie server-side, so
      // the url the UI navigates to must stay a clean relative path.
      assert.ok(res.url.startsWith('/'), 'url must stay relative for window.open')
      assert.ok(!/^https?:\/\//i.test(res.url), 'url must not be absolute')
      assert.ok(!res.url.includes('?'), 'url must not carry query parameters')
      assert.ok(!/token/i.test(res.url), 'url must not mention a token')
    })
  })
})

test('openIde surfaces 503 session_not_ready so the UI can offer a retry', async () => {
  // internal/api/ide_access.go writeIDENotReady: 503 + code session_not_ready.
  // The page must distinguish this retryable state from a hard failure.
  await withFetch(
    () =>
      json(503, {
        error: { code: 'session_not_ready', message: 'IDE is starting; retry shortly' },
      }),
    () => {
      return assert
        .rejects(api.agentSessions.openIde(PROJECT, SESSION), (err: unknown) => {
          assert.ok(err instanceof ApiError, 'expected an ApiError')
          assert.equal((err as ApiError).status, 503)
          assert.equal((err as ApiError).code, 'session_not_ready')
          return true
        })
        .then(() => undefined)
    },
  )
})

test('openIde surfaces a stale 409 conflict when the session is no longer running', async () => {
  // OpenIDE returns org.ErrConflictf("session is not running") -> code "conflict".
  await withFetch(
    () => json(409, { error: { code: 'conflict', message: 'session is not running' } }),
    () => {
      return assert
        .rejects(api.agentSessions.openIde(PROJECT, SESSION), (err: unknown) => {
          assert.ok(err instanceof ApiError, 'expected an ApiError')
          assert.equal((err as ApiError).status, 409)
          assert.equal((err as ApiError).code, 'conflict')
          return true
        })
        .then(() => undefined)
    },
  )
})

test('a foreign session 404 stays a 404 and is not retried', async () => {
  // Owner-only scoping is server-side; the client must not paper over it.
  await withFetch(() => json(404, { error: { code: 'not_found', message: 'session not found' } }), (calls) => {
    return assert
      .rejects(api.agentSessions.openIde(PROJECT, 'sess_foreign'), (err: unknown) => {
        assert.ok(err instanceof ApiError, 'expected an ApiError')
        assert.equal((err as ApiError).status, 404)
        assert.equal((err as ApiError).code, 'not_found')
        return true
      })
      .then(() => {
        assert.equal(calls.length, 1, 'a 404 must not trigger a retry loop')
      })
  })
})