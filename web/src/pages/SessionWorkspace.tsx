import { useEffect, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button } from '@heroui/react'
import { CornerLeftUp, FileText, Folder, RefreshCw, RotateCcw, Save, Trash2, Upload } from 'lucide-react'
import { Link } from 'react-router-dom'
import { api, type AgentSession, type SessionWorkspaceEntry } from '../api'
import { Modal } from '../components/Modal'
import { ErrorBanner, Field, Spinner } from '../components/ui'

/**
 * Owner-only workspace panel for one running session (S11b): browse the
 * session's files, read/write/delete one, discard changes, and push the
 * captured diff into the project's seed pipeline.
 *
 * Nothing here polls or retries. Every request is either a user action or one
 * explicit refetch after a mutation, and a failure is surfaced as an error the
 * owner can retry with "Refresh".
 */

/** The listing marks directories with `dir` (internal/models.SessionFileEntry). */
const isDir = (entry: SessionWorkspaceEntry) => entry.dir === true

/** Workspace-relative, as the listing returns it: "notes" -> parent "". */
const parentDir = (path: string) => {
  const cut = path.lastIndexOf('/')
  return cut < 0 ? '' : path.slice(0, cut)
}

const errorMessage = (e: unknown) => (e instanceof Error ? e.message : 'Request failed')

export default function SessionWorkspace({
  projectId,
  slug,
  session,
}: {
  projectId: string
  slug?: string
  session: AgentSession
}) {
  const qc = useQueryClient()
  // '' is the session root, where the API omits ?path entirely.
  const [dir, setDir] = useState('')
  const [selected, setSelected] = useState<string | null>(null)
  const [text, setText] = useState('')

  const listKey = ['session-files', projectId, session.id]
  const fileKey = ['session-file', projectId, session.id]

  const entries = useQuery({
    queryKey: [...listKey, dir],
    queryFn: () => api.agentSessions.files(projectId, session.id, dir || undefined),
    retry: false,
  })
  const file = useQuery({
    queryKey: [...fileKey, selected],
    queryFn: () => api.agentSessions.fileContent(projectId, session.id, selected!),
    enabled: !!selected,
    retry: false,
  })

  // The editor mirrors the file on disk until the owner edits it.
  useEffect(() => {
    setText(file.data?.file.content ?? '')
  }, [file.data])

  const refresh = () => {
    qc.invalidateQueries({ queryKey: listKey })
    qc.invalidateQueries({ queryKey: fileKey })
  }

  const write = useMutation({
    mutationFn: (vars: { path: string; content: string }) =>
      api.agentSessions.writeFile(projectId, session.id, vars.path, vars.content),
    onSuccess: refresh,
  })
  const removeFile = useMutation({
    mutationFn: (path: string) => api.agentSessions.deleteFile(projectId, session.id, path),
    onSuccess: () => {
      setSelected(null)
      refresh()
    },
  })
  const discard = useMutation({
    mutationFn: (path?: string) => api.agentSessions.discardFiles(projectId, session.id, path),
    onSuccess: () => {
      setSelected(null)
      refresh()
    },
  })

  const busy = write.isPending || removeFile.isPending || discard.isPending
  const disk = file.data?.file.content ?? ''
  const dirty = text !== disk

  const list = (entries.data?.files ?? []).slice().sort((a, b) => {
    const dirsFirst = Number(isDir(b)) - Number(isDir(a))
    return dirsFirst || a.path.localeCompare(b.path)
  })

  /** Directory entries navigate; file entries are fed back verbatim to the
   *  read/write/delete endpoints, so the panel never re-based a server path. */
  const openEntry = (entry: SessionWorkspaceEntry) => {
    if (isDir(entry)) {
      setDir(entry.path)
      setSelected(null)
      return
    }
    setSelected(entry.path)
  }

  const discardAll = () => {
    if (confirm('Discard every change in this session workspace? This cannot be undone.')) {
      discard.mutate(undefined)
    }
  }

  const discardPath = () => {
    const path = selected ?? (dir || undefined)
    if (!path) return
    if (confirm(`Discard changes under "${path}"? This cannot be undone.`)) discard.mutate(path)
  }

  // ---- push to seed ----
  const [pushOpen, setPushOpen] = useState(false)
  const [title, setTitle] = useState('')
  const [summary, setSummary] = useState('')
  const [criteria, setCriteria] = useState('')
  const [seedRef, setSeedRef] = useState('')
  const [pushedId, setPushedId] = useState('')

  const captureDraft = useMutation({
    mutationFn: () => api.agentSessions.pushDraft(projectId, session.id),
  })
  const push = useMutation({
    mutationFn: () =>
      api.agentSessions.pushSeed(projectId, session.id, {
        // Only supplied fields go on the wire: blank optional inputs stay out.
        title: title.trim(),
        summary: summary.trim() || undefined,
        acceptance_criteria: criteria.trim() || undefined,
        seed_id: seedRef.trim() || undefined,
      }),
    onSuccess: (res) => {
      setPushedId(res.seed.id)
      qc.invalidateQueries({ queryKey: ['project-seeds', projectId] })
    },
  })

  const openPush = () => {
    setTitle(session.title || '')
    setSummary('')
    setCriteria('')
    setSeedRef('')
    setPushedId('')
    push.reset()
    setPushOpen(true)
    // One capture per open — the owner re-captures explicitly, never on a timer.
    captureDraft.mutate()
  }

  const draft = captureDraft.data?.draft

  return (
    <div className="text-[13px]">
      <div className="flex flex-wrap items-center justify-between gap-2 px-4 py-3">
        <div className="flex min-w-0 items-center gap-2">
          {dir && (
            <button
              type="button"
              className="inline-flex shrink-0 items-center gap-1 text-[12px] text-zinc-500 hover:text-teal-600"
              onClick={() => {
                setDir(parentDir(dir))
                setSelected(null)
              }}
            >
              <CornerLeftUp size={12} /> {parentDir(dir) || 'root'}
            </button>
          )}
          <span className="truncate font-mono text-[12px] text-zinc-500">{dir || 'session root'}</span>
        </div>
        <div className="flex shrink-0 flex-wrap gap-2">
          <Button size="sm" variant="secondary" isPending={entries.isFetching} isDisabled={busy} onPress={refresh}>
            <RefreshCw size={13} /> Refresh
          </Button>
          <Button size="sm" variant="secondary" isPending={discard.isPending} isDisabled={busy} onPress={discardAll}>
            <RotateCcw size={13} /> Discard all
          </Button>
          {(selected || dir) && (
            <Button size="sm" variant="secondary" isPending={discard.isPending} isDisabled={busy} onPress={discardPath}>
              <RotateCcw size={13} /> Discard path
            </Button>
          )}
          <Button size="sm" onPress={openPush}>
            <Upload size={13} /> Push to seed
          </Button>
        </div>
      </div>

      <div className="border-t border-zinc-100 dark:border-zinc-800">
        {entries.error && <div className="px-4 pt-3"><ErrorBanner message={errorMessage(entries.error)} /></div>}
        {entries.isPending && <div className="px-4 py-3"><Spinner /></div>}
        {!entries.isPending && !entries.error && list.length === 0 && (
          <p className="px-4 py-6 text-center text-[12.5px] text-zinc-500">No files in this folder yet.</p>
        )}
        <div className="max-h-64 overflow-y-auto">
          {list.map((entry) => {
            const directory = isDir(entry)
            return (
              <button
                key={entry.path}
                type="button"
                className={`flex w-full items-center gap-2 px-4 py-2 text-left transition-colors hover:bg-zinc-50 dark:hover:bg-zinc-800/60 ${
                  selected === entry.path ? 'bg-teal-500/10' : ''
                }`}
                onClick={() => openEntry(entry)}
              >
                {directory ? (
                  <Folder size={13} className="shrink-0 text-amber-500" />
                ) : (
                  <FileText size={13} className="shrink-0 text-zinc-400" />
                )}
                <span className="min-w-0 flex-1 truncate font-mono text-[12.5px]">{entry.path}</span>
                {!directory && (
                  <span className="shrink-0 text-[11px] text-zinc-400">{entry.size} B</span>
                )}
              </button>
            )
          })}
        </div>
      </div>

      {selected && (
        <div className="border-t border-zinc-100 px-4 py-3 dark:border-zinc-800">
          {file.error && <ErrorBanner message={errorMessage(file.error)} />}
          {file.isPending && !file.error && <Spinner />}
          {file.data && (
            <>
              <div className="mb-2 flex flex-wrap items-center justify-between gap-2">
                <p className="min-w-0 truncate font-mono text-[12px] text-zinc-500">{selected}</p>
                <div className="flex shrink-0 gap-2">
                  <Button
                    size="sm"
                    isPending={write.isPending}
                    isDisabled={!dirty || busy}
                    onPress={() => write.mutate({ path: selected, content: text })}
                  >
                    <Save size={13} /> Save
                  </Button>
                  <Button
                    size="sm"
                    variant="secondary"
                    isPending={removeFile.isPending}
                    isDisabled={busy}
                    aria-label={`Delete ${selected} from the session workspace`}
                    onPress={() => {
                      if (confirm(`Delete "${selected}" from the session workspace?`)) removeFile.mutate(selected)
                    }}
                  >
                    <Trash2 size={13} /> Delete
                  </Button>
                </div>
              </div>
              <textarea
                aria-label={`Content of ${selected}`}
                className="pw-input h-56 resize-y font-mono text-[12.5px]"
                value={text}
                onChange={(e) => setText(e.target.value)}
                spellCheck={false}
              />
              <p className="mt-1.5 text-[11.5px] text-zinc-400">
                {dirty ? 'Unsaved changes' : `${file.data.file.size} B on disk`}
              </p>
              {write.error && <div className="mt-2"><ErrorBanner message={errorMessage(write.error)} /></div>}
              {removeFile.error && <div className="mt-2"><ErrorBanner message={errorMessage(removeFile.error)} /></div>}
            </>
          )}
        </div>
      )}

      {discard.error && (
        <div className="border-t border-zinc-100 px-4 py-3 dark:border-zinc-800">
          <ErrorBanner message={errorMessage(discard.error)} />
        </div>
      )}

      <Modal isOpen={pushOpen} onClose={() => setPushOpen(false)} title="Push to seed" size="2xl">
        <div>
          <div className="mb-1.5 flex items-center justify-between gap-2">
            <span className="pw-label mb-0">Captured from the session</span>
            <Button
              size="sm"
              variant="secondary"
              isPending={captureDraft.isPending}
              onPress={() => captureDraft.mutate()}
            >
              <RotateCcw size={13} /> Re-capture
            </Button>
          </div>
          {captureDraft.error && <ErrorBanner message={errorMessage(captureDraft.error)} />}
          {captureDraft.isPending && !captureDraft.error && <Spinner />}
          {draft && (
            <pre className="max-h-56 overflow-auto rounded-xl border border-zinc-200 bg-zinc-50 p-3 font-mono text-[11.5px] leading-relaxed text-zinc-700 dark:border-zinc-800 dark:bg-zinc-950 dark:text-zinc-300">
              {draft.diff || 'No changes to push.'}
            </pre>
          )}
        </div>

        {pushedId ? (
          <div className="space-y-3">
            <p className="text-[13px]">
              The session work is attached to seed <span className="font-mono">{pushedId}</span>.
            </p>
            <div className="flex justify-end gap-2">
              <Button variant="secondary" size="sm" onPress={() => setPushOpen(false)}>Close</Button>
              <Link
                className="text-[13px] font-medium text-teal-700 hover:underline dark:text-teal-300"
                to={`/w/${slug}/projects/${projectId}/seeds/${pushedId}`}
                onClick={() => setPushOpen(false)}
              >
                Open seed →
              </Link>
            </div>
          </div>
        ) : (
          <>
            <ErrorBanner message={push.error ? errorMessage(push.error) : ''} />
            <Field label="Title">
              <input
                aria-label="Seed title"
                className="pw-input"
                value={title}
                onChange={(e) => setTitle(e.target.value)}
                placeholder="Add a session file browser"
              />
            </Field>
            <Field label="Summary (optional)">
              <textarea
                aria-label="Seed summary"
                className="pw-input h-20 resize-y"
                value={summary}
                onChange={(e) => setSummary(e.target.value)}
              />
            </Field>
            <Field label="Acceptance criteria (optional)">
              <textarea
                aria-label="Acceptance criteria"
                className="pw-input h-20 resize-y"
                value={criteria}
                onChange={(e) => setCriteria(e.target.value)}
              />
            </Field>
            <Field label="Attach to existing seed id (optional)">
              <input
                aria-label="Existing seed id"
                className="pw-input font-mono"
                value={seedRef}
                onChange={(e) => setSeedRef(e.target.value)}
                placeholder="seed_…"
              />
            </Field>
            <div className="flex justify-end gap-2 pt-1">
              <Button variant="secondary" size="sm" onPress={() => setPushOpen(false)}>Cancel</Button>
              <Button
                size="sm"
                isPending={push.isPending}
                isDisabled={!title.trim()}
                onPress={() => push.mutate()}
              >
                <Upload size={13} /> Push to seed
              </Button>
            </div>
          </>
        )}
      </Modal>
    </div>
  )
}