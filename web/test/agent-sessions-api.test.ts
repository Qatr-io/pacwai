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
const SESSION_SCOPE = `${SCOPE}/${SESSION}`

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

// ------------------------------------------------------ S11b files + push ---

test('api.agentSessions exposes the planned S11b workspace and push surface', () => {
  const group = (api as Record<string, unknown>).agentSessions as
    | Record<string, unknown>
    | undefined

  assert.ok(group, 'api.agentSessions is missing')
  for (const method of [
    'files',
    'fileContent',
    'writeFile',
    'deleteFile',
    'discardFiles',
    'pushDraft',
    'pushSeed',
  ]) {
    assert.equal(typeof group[method], 'function', `api.agentSessions.${method} is missing`)
  }
})

test('files omits the path query for the session root and unwraps {files}', async () => {
  const files = [{ path: 'src/app.ts', type: 'file', size: 42 }]
  await withFetch(() => json(200, { files }), (calls) => {
    return api.agentSessions.files(PROJECT, SESSION).then((res: { files: unknown[] }) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'GET')
      assert.equal(calls[0].url, `${SESSION_SCOPE}/files`)
      assert.equal(calls[0].body, undefined)
      assert.deepEqual(res, { files })
    })
  })
})

test('files percent-encodes the path query value', async () => {
  const path = 'src/a b&c?.md'
  await withFetch(() => json(200, { files: [{ path, type: 'file', size: 7 }] }), (calls) => {
    return api.agentSessions.files(PROJECT, SESSION, path).then((res: { files: Array<{ path: string }> }) => {
      assert.equal(calls[0].method, 'GET')
      assert.equal(calls[0].url, `${SESSION_SCOPE}/files?path=src%2Fa%20b%26c%3F.md`)
      assert.deepEqual(res.files.map((file) => file.path), [path])
    })
  })
})

test('fileContent GETs the exact encoded content URL and unwraps {file}', async () => {
  const path = 'src/a b&c?.md'
  const file = { path, type: 'file', size: 7, content: 'hello\n' }
  await withFetch(() => json(200, { file }), (calls) => {
    return api.agentSessions.fileContent(PROJECT, SESSION, path).then((res: { file: unknown }) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'GET')
      assert.equal(calls[0].url, `${SESSION_SCOPE}/files/content?path=src%2Fa%20b%26c%3F.md`)
      assert.deepEqual(res, { file })
    })
  })
})

test('writeFile PUTs the exact URL and JSON {content} and unwraps {file}', async () => {
  const path = 'src/a b&c?.md'
  const content = 'updated hello\n'
  const file = { path, type: 'file', size: Buffer.byteLength(content), content }
  await withFetch(() => json(200, { file }), (calls) => {
    return api.agentSessions.writeFile(PROJECT, SESSION, path, content).then((res: { file: unknown }) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'PUT')
      assert.equal(calls[0].url, `${SESSION_SCOPE}/files?path=src%2Fa%20b%26c%3F.md`)
      assert.deepEqual(calls[0].body, { content })
      assert.deepEqual(res, { file })
    })
  })
})

test('deleteFile DELETEs the exact encoded URL and resolves to undefined', async () => {
  const path = 'src/a b&c?.md'
  await withFetch(() => new Response(null, { status: 204 }), (calls) => {
    return api.agentSessions.deleteFile(PROJECT, SESSION, path).then((res: unknown) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'DELETE')
      assert.equal(calls[0].url, `${SESSION_SCOPE}/files?path=src%2Fa%20b%26c%3F.md`)
      assert.equal(calls[0].body, undefined)
      assert.equal(res, undefined)
    })
  })
})

test('discardFiles omits the optional path body at the session root', async () => {
  await withFetch(() => new Response(null, { status: 204 }), (calls) => {
    return api.agentSessions.discardFiles(PROJECT, SESSION).then((res: unknown) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'POST')
      assert.equal(calls[0].url, `${SESSION_SCOPE}/files/discard`)
      assert.equal(calls[0].body, undefined)
      assert.equal(res, undefined)
    })
  })
})

test('discardFiles POSTs the exact optional path body', async () => {
  const path = 'src/a b&c?.md'
  await withFetch(() => new Response(null, { status: 204 }), (calls) => {
    return api.agentSessions.discardFiles(PROJECT, SESSION, path).then((res: unknown) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'POST')
      assert.equal(calls[0].url, `${SESSION_SCOPE}/files/discard`)
      assert.deepEqual(calls[0].body, { path })
      assert.equal(res, undefined)
    })
  })
})

test('pushDraft POSTs /push/draft and unwraps {draft}', async () => {
  const draft = { diff: 'diff --git a/src/app.ts b/src/app.ts', files: ['src/app.ts'], truncated: false }
  await withFetch(() => json(200, { draft }), (calls) => {
    return api.agentSessions.pushDraft(PROJECT, SESSION).then((res: { draft: unknown }) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'POST')
      assert.equal(calls[0].url, `${SESSION_SCOPE}/push/draft`)
      assert.equal(calls[0].body, undefined)
      assert.deepEqual(res, { draft })
    })
  })
})

test('pushSeed POSTs only the provided push fields and unwraps {seed}', async () => {
  const data = {
    title: 'Add session file browser',
    summary: 'Lists and edits files from the interactive session.',
    acceptance_criteria: 'A nested file can be written, read, deleted, and discarded.',
    seed_id: 'seed_existing',
    policy_definition_id: 'policy_default',
  }
  const seed = { id: 'seed_existing', project_id: PROJECT, title: data.title, status: 'pending' }

  await withFetch(() => json(200, { seed }), (calls) => {
    return api.agentSessions.pushSeed(PROJECT, SESSION, data).then((res: { seed: unknown }) => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'POST')
      assert.equal(calls[0].url, `${SESSION_SCOPE}/push`)
      assert.deepEqual(calls[0].body, data)
      assert.deepEqual(res, { seed })
    })
  })

  const minimal = { title: 'Attach draft to an existing seed' }
  await withFetch(() => json(200, { seed: { ...seed, title: minimal.title } }), (calls) => {
    return api.agentSessions.pushSeed(PROJECT, SESSION, minimal).then(() => {
      assert.equal(calls.length, 1)
      assert.equal(calls[0].method, 'POST')
      assert.equal(calls[0].url, `${SESSION_SCOPE}/push`)
      assert.deepEqual(calls[0].body, minimal)
    })
  })
})

test('S11b file and push calls never put credentials in request URLs', async () => {
  const credential = 'never-place-me-in-a-query-string'
  await withFetch(
    (call) => {
      if (call.method === 'GET' && call.url === `${SESSION_SCOPE}/files`) return json(200, { files: [] })
      if (call.method === 'GET' && call.url === `${SESSION_SCOPE}/files/content?path=src%2Fapp.ts`) {
        return json(200, { file: { path: 'src/app.ts', content: '' } })
      }
      if (call.method === 'PUT' && call.url === `${SESSION_SCOPE}/files?path=src%2Fapp.ts`) {
        return json(200, { file: { path: 'src/app.ts', content: credential } })
      }
      if (call.method === 'DELETE' && call.url === `${SESSION_SCOPE}/files?path=src%2Fapp.ts`) {
        return new Response(null, { status: 204 })
      }
      if (call.method === 'POST' && call.url === `${SESSION_SCOPE}/files/discard`) {
        return new Response(null, { status: 204 })
      }
      if (call.method === 'POST' && call.url === `${SESSION_SCOPE}/push/draft`) {
        return json(200, { draft: { files: [] } })
      }
      if (call.method === 'POST' && call.url === `${SESSION_SCOPE}/push`) {
        return json(200, { seed: { id: 'seed_1' } })
      }
      throw new Error(`unexpected request: ${call.method} ${call.url}`)
    },
    async (calls) => {
      await api.agentSessions.files(PROJECT, SESSION)
      await api.agentSessions.fileContent(PROJECT, SESSION, 'src/app.ts')
      await api.agentSessions.writeFile(PROJECT, SESSION, 'src/app.ts', credential)
      await api.agentSessions.deleteFile(PROJECT, SESSION, 'src/app.ts')
      await api.agentSessions.discardFiles(PROJECT, SESSION)
      await api.agentSessions.pushDraft(PROJECT, SESSION)
      await api.agentSessions.pushSeed(PROJECT, SESSION, { title: 'Use stored session files' })

      assert.equal(calls.length, 7)
      for (const call of calls) {
        assert.doesNotMatch(call.url, /[?&](token|access_token|id_token|auth|ide_token)=/i)
        assert.ok(!call.url.includes(credential), `credential leaked into ${call.url}`)
      }
    },
  )
})