import { useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { ChevronRight, FolderTree, GitBranch, Monitor, Play, Plus, Square, Trash2 } from 'lucide-react'
import { Link, useParams } from 'react-router-dom'
import { api, ApiError, type AgentSession } from '../api'
import { Modal } from '../components/Modal'
import { ErrorBanner, Field, Spinner } from '../components/ui'
import SessionWorkspace from './SessionWorkspace'

const STATUS_STYLE: Record<string, string> = {
  created: 'bg-amber-500/10 text-amber-700 dark:text-amber-300',
  running: 'bg-teal-500/10 text-teal-700 dark:text-teal-300',
  stopped: 'bg-zinc-200/70 text-zinc-600 dark:bg-zinc-800 dark:text-zinc-400',
  error: 'bg-red-500/10 text-red-700 dark:text-red-300',
}

function StatusChip({ status }: { status: string }) {
  return (
    <span className={`shrink-0 rounded-md px-1.5 py-0.5 text-[11px] font-semibold ${STATUS_STYLE[status] ?? STATUS_STYLE.created}`}>
      {status}
    </span>
  )
}

function closeTab(tab: Window) {
  try {
    tab.close()
  } catch {
    // The user may already have closed the placeholder tab.
  }
}

type StatusAction = 'start' | 'stop'
type OpenIdeVariables = { session: AgentSession; tab: Window }

export default function SessionsPage() {
  const { slug, id } = useParams()
  const qc = useQueryClient()

  const { data: projData } = useQuery({
    queryKey: ['project', id],
    queryFn: () => api.projects.get(id!),
    enabled: !!id,
  })
  const { data, isPending, error } = useQuery({
    queryKey: ['agent-sessions', id],
    queryFn: () => api.agentSessions.list(id!),
    enabled: !!id,
  })

  const [createOpen, setCreateOpen] = useState(false)
  const [title, setTitle] = useState('')
  const [ref, setRef] = useState('')
  const [persistent, setPersistent] = useState(false)
  const [storageSize, setStorageSize] = useState('')
  const [createErr, setCreateErr] = useState('')
  const [actionErr, setActionErr] = useState('')
  // Which running session has its workspace panel open (null = none).
  const [filesFor, setFilesFor] = useState<string | null>(null)
  // A ref closes the small gap before React renders the pending disabled state.
  const idePending = useRef(false)

  const invalidate = () => {
    qc.invalidateQueries({ queryKey: ['agent-sessions', id] })
  }

  const create = useMutation({
    mutationFn: () => api.agentSessions.create(id!, {
      title: title.trim(),
      ref: ref.trim() || undefined,
      // Checkbox off = historic emptyDir: send neither storage field so the
      // wire payload stays exactly the legacy create. Checkbox on: an empty
      // size stays absent so the server applies the admin minimum
      // (min_storage_size) — never inject a client-side default.
      ...(persistent
        ? {
            persistent_storage: true,
            ...(storageSize.trim() ? { storage_size: storageSize.trim() } : {}),
          }
        : {}),
    }),
    onSuccess: () => {
      invalidate()
      setCreateOpen(false)
      setTitle('')
      setRef('')
      setPersistent(false)
      setStorageSize('')
      setCreateErr('')
    },
    onError: (e) => setCreateErr(e instanceof Error ? e.message : 'Request failed'),
  })

  const changeStatus = useMutation({
    mutationFn: ({ session, action }: { session: AgentSession; action: StatusAction }) =>
      action === 'start'
        ? api.agentSessions.start(id!, session.id)
        : api.agentSessions.stop(id!, session.id),
    onSuccess: () => {
      invalidate()
      setActionErr('')
    },
    onError: (e) => setActionErr(e instanceof Error ? e.message : 'Request failed'),
  })

  const remove = useMutation({
    mutationFn: (sessionId: string) => api.agentSessions.delete(id!, sessionId),
    onSuccess: () => {
      invalidate()
      setActionErr('')
    },
    onError: (e) => setActionErr(e instanceof Error ? e.message : 'Request failed'),
  })

  const openIde = useMutation({
    mutationFn: async ({ session }: OpenIdeVariables) => {
      const result = await api.agentSessions.openIde(id!, session.id)
      // The handshake contract is a same-origin, root-relative path with no
      // token-bearing query or fragment. Never navigate to an external URL.
      const destination = new URL(result.url, window.location.origin)
      if (
        !result.url.startsWith('/') || result.url.startsWith('//') ||
        destination.origin !== window.location.origin || destination.search || destination.hash
      ) {
        throw new Error('IDE returned an invalid URL')
      }
      return { url: destination.pathname }
    },
    onSuccess: (result, { tab }) => {
      idePending.current = false
      setActionErr('')
      try {
        tab.location.assign(result.url)
      } catch {
        closeTab(tab)
        setActionErr('The IDE tab could not be opened')
      }
    },
    onError: (e, { tab }) => {
      idePending.current = false
      closeTab(tab)
      if (e instanceof ApiError && e.status === 503 && e.code === 'session_not_ready') {
        setActionErr('IDE is still starting — open again in a moment')
      } else if (e instanceof ApiError && e.status === 409 && e.code === 'conflict') {
        setActionErr('Start the session first, then try again')
      } else {
        setActionErr(e instanceof Error ? e.message : 'Request failed')
      }
    },
  })

  const handleOpenIde = (session: AgentSession) => {
    if (idePending.current || openIde.isPending) return
    if (session.status !== 'running') {
      setActionErr('Start the session first, then try again')
      return
    }

    // Preserve transient user activation. Do not pass noopener: some browsers
    // return null for that feature string, and we need this handle to navigate.
    const tab = window.open('about:blank', '_blank')
    if (!tab) {
      setActionErr('Allow pop-ups for this site to open the IDE')
      return
    }
    try {
      tab.opener = null
      // Static markup only: never interpolate a session title or other data.
      tab.document.write('<!doctype html><html><head><title>Starting IDE…</title></head><body>Starting IDE…</body></html>')
      tab.document.close()
    } catch {
      closeTab(tab)
      setActionErr('The IDE tab could not be opened')
      return
    }

    idePending.current = true
    openIde.mutate({ session, tab })
  }

  if (isPending) return <Spinner />
  if (error) return <ErrorBanner message={error.message} />

  const sessions = data?.sessions ?? []
  const project = projData?.project

  return (
    <div className="mx-auto max-w-4xl">
      <div className="mb-6 flex items-center justify-between gap-4">
        <div>
          <nav className="mb-1 flex items-center gap-1.5 text-[12px] text-zinc-500">
            <Link to="/" className="hover:text-teal-600">Workspaces</Link>
            <ChevronRight size={12} />
            <Link to={`/w/${slug}/projects`} className="hover:text-teal-600">Projects</Link>
            <ChevronRight size={12} />
            <Link to={`/w/${slug}/projects/${id}`} className="hover:text-teal-600">{project?.name ?? 'Project'}</Link>
            <ChevronRight size={12} />
            <span>Sessions</span>
          </nav>
          <h1 className="flex items-center gap-2.5 font-heading text-xl font-bold tracking-tight">
            <Monitor size={19} className="text-teal-600 dark:text-teal-400" />
            Sessions
          </h1>
          <p className="text-[12.5px] text-zinc-500">Your interactive coding sessions in this project.</p>
        </div>
        <Button size="sm" onPress={() => setCreateOpen(true)}>
          <Plus size={14} /> New session
        </Button>
      </div>

      <div className="mb-4"><ErrorBanner message={actionErr} /></div>
      <Card className="divide-y divide-zinc-100 dark:divide-zinc-800">
        {sessions.map((session) => (
          <div key={session.id} className="px-5 py-4">
            <div className="flex items-center gap-3">
              <div className="grid h-9 w-9 shrink-0 place-items-center rounded-lg bg-teal-500/10 text-teal-700 dark:text-teal-300">
                <Monitor size={16} />
              </div>
              <div className="min-w-0 flex-1">
                <p className="truncate text-[13.5px] font-medium">{session.title || 'Untitled session'}</p>
                <p className="truncate font-mono text-[11.5px] text-zinc-500">
                  {session.id}
                  {session.ref && <span className="ml-2 inline-flex items-center gap-1"><GitBranch size={11} />{session.ref}</span>}
                </p>
              </div>
              <StatusChip status={session.status} />
            </div>
            <div className="mt-3 flex flex-wrap justify-end gap-2">
              {session.status === 'running' ? (
                <>
                  <Button
                    size="sm"
                    variant="secondary"
                    isDisabled={openIde.isPending}
                    onPress={() => handleOpenIde(session)}
                  >
                    <Monitor size={14} /> Open IDE
                  </Button>
                  <Button
                    size="sm"
                    variant="secondary"
                    isDisabled={openIde.isPending}
                    aria-label={`${filesFor === session.id ? 'Hide' : 'Show'} files for ${session.title || session.id}`}
                    onPress={() => setFilesFor(filesFor === session.id ? null : session.id)}
                  >
                    <FolderTree size={14} /> Files
                  </Button>
                  <Button
                    size="sm"
                    variant="secondary"
                    isDisabled={changeStatus.isPending || openIde.isPending}
                    onPress={() => changeStatus.mutate({ session, action: 'stop' })}
                  >
                    <Square size={13} /> Stop
                  </Button>
                </>
              ) : (
                <Button
                  size="sm"
                  variant="secondary"
                  isDisabled={changeStatus.isPending || openIde.isPending}
                  onPress={() => changeStatus.mutate({ session, action: 'start' })}
                >
                  <Play size={13} /> Start
                </Button>
              )}
              <Button
                size="sm"
                variant="secondary"
                aria-label={`Delete session ${session.title || session.id}`}
                isDisabled={remove.isPending || openIde.isPending}
                onPress={() => {
                  if (confirm(`Delete session "${session.title || session.id}"?`)) remove.mutate(session.id)
                }}
              >
                <Trash2 size={13} /> Delete
              </Button>
            </div>
            {filesFor === session.id && session.status === 'running' && (
              <div className="mt-3 overflow-hidden rounded-xl border border-zinc-200 dark:border-zinc-800">
                <SessionWorkspace projectId={id!} slug={slug} session={session} />
              </div>
            )}
          </div>
        ))}
        {sessions.length === 0 && (
          <p className="px-5 py-10 text-center text-sm text-zinc-500">
            No sessions yet. Create one to start an interactive coding workspace.
          </p>
        )}
      </Card>

      <Modal isOpen={createOpen} onClose={() => setCreateOpen(false)} title="New session">
        <ErrorBanner message={createErr} />
        <div className="mt-4 space-y-4">
          <Field label="Title">
            <input
              aria-label="Session title"
              className="pw-input"
              value={title}
              onChange={(e) => setTitle(e.target.value)}
              placeholder="Fix authentication"
            />
          </Field>
          <Field label="Git ref (optional)">
            <input
              aria-label="Git ref"
              className="pw-input"
              value={ref}
              onChange={(e) => setRef(e.target.value)}
              placeholder="main"
            />
          </Field>
          <label className="flex cursor-pointer items-start gap-2.5 text-[13px]">
            <input
              type="checkbox"
              className="mt-0.5 h-4 w-4 shrink-0 accent-teal-600"
              checked={persistent}
              onChange={(e) => setPersistent(e.target.checked)}
            />
            <span>
              <span className="font-medium">Persistent storage</span>
              <span className="block text-[12px] text-zinc-500">
                Keep this session's workspace files across stops and restarts on a
                dedicated volume. Persistent storage must be enabled by an instance
                administrator — while it is off, creating a persistent session is
                refused.
              </span>
            </span>
          </label>
          {persistent && (
            <Field label="Storage size (optional)">
              <input
                aria-label="Storage size"
                className="pw-input font-mono"
                value={storageSize}
                onChange={(e) => setStorageSize(e.target.value)}
                placeholder="10Gi"
              />
              <p className="mt-1 text-[12px] text-zinc-400">
                Kubernetes quantity — leave empty for the instance minimum. Explicit
                sizes must stay within the range an instance admin configured. Existing
                volumes can only grow: a smaller size is rejected.
              </p>
            </Field>
          )}
          <p className="text-[12px] text-zinc-400">
            The session uses your stored Git credential and the resolved default model provider.
          </p>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setCreateOpen(false)}>Cancel</Button>
            <Button size="sm" isPending={create.isPending} isDisabled={!title.trim()} onPress={() => create.mutate()}>
              Create
            </Button>
          </div>
        </div>
      </Modal>
    </div>
  )
}
