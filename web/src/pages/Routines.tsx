import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { Modal } from '../components/Modal'
import { ChevronDown, ChevronRight, ChevronRight as Cr, Clock, Plus, Trash2 } from 'lucide-react'
import { Link, useParams } from 'react-router-dom'
import { api, type Routine } from '../api'
import { useMe } from '../lib/hooks'
import { ErrorBanner, Field, Spinner } from '../components/ui'
import { WsNav } from '../components/WsNav'

const OVERLAP = ['skip', 'queue', 'allow']

function RoutineForm({
  slug,
  initial,
  agents,
  projects,
  onSaved,
  onClose,
}: {
  slug: string
  initial: Routine | null
  agents: { id: string; name: string; mine: boolean }[]
  projects: { id: string; name: string }[]
  onSaved: () => void
  onClose: () => void
}) {
  const [name, setName] = useState(initial?.name ?? '')
  const [rSlug, setRSlug] = useState(initial?.slug ?? '')
  const [cron, setCron] = useState(initial?.cron ?? '')
  const [agent, setAgent] = useState(initial?.agent_id ?? '')
  const [project, setProject] = useState(initial?.project_id ?? '')
  const [prompt, setPrompt] = useState(initial?.prompt_md ?? '')
  const [overlap, setOverlap] = useState(initial?.overlap_policy ?? 'skip')
  const [maxAttempts, setMaxAttempts] = useState(initial?.max_attempts != null ? String(initial.max_attempts) : '')
  const [timeout, setTimeoutMin] = useState(initial?.timeout_minutes != null ? String(initial.timeout_minutes) : '')
  const [enabled, setEnabled] = useState(initial ? initial.enabled : true)
  const [err, setErr] = useState('')

  const save = useMutation({
    mutationFn: () => {
      const data: {
        name?: string
        slug?: string
        cron?: string
        prompt_md: string
        agent_id: string
        project_id?: string
        overlap_policy?: string
        max_attempts?: number
        timeout_minutes?: number
        enabled?: boolean
      } = {
        prompt_md: prompt,
        agent_id: agent,
        overlap_policy: overlap,
        enabled,
      }
      if (cron.trim()) data.cron = cron.trim()
      if (project) data.project_id = project
      if (maxAttempts !== '') data.max_attempts = Number(maxAttempts)
      if (timeout !== '') data.timeout_minutes = Number(timeout)
      if (initial) return api.routines.patch(slug, initial.id, data)
      return api.routines.create(slug, {
        ...data,
        name,
        slug: rSlug || name.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '') || 'routine',
      })
    },
    onSuccess: () => {
      onSaved()
      setErr('')
    },
    onError: (e) => setErr(e instanceof Error ? e.message : 'Request failed'),
  })

  return (
    <div>
      <ErrorBanner message={err} />
      <div className="mt-4 space-y-4">
        {!initial && (
          <div className="grid grid-cols-2 gap-4">
            <Field label="Name">
              <input className="pw-input" value={name} onChange={(e) => setName(e.target.value)} placeholder="Weekly review" />
            </Field>
            <Field label="Slug">
              <input className="pw-input" value={rSlug} onChange={(e) => setRSlug(e.target.value)} placeholder="auto-generated" />
            </Field>
          </div>
        )}
        <Field label="Agent">
          <select className="pw-input" value={agent} onChange={(e) => setAgent(e.target.value)}>
            <option value="">Choose an agent…</option>
            {agents.map((a) => (
              <option key={a.id} value={a.id}>
                {a.name}
                {a.mine ? ' (personal)' : ''}
              </option>
            ))}
          </select>
        </Field>
        <div className="grid grid-cols-2 gap-4">
          <Field label="Cron (empty = on-demand)">
            <input className="pw-input font-mono" value={cron} onChange={(e) => setCron(e.target.value)} placeholder="0 9 * * 1-5" />
          </Field>
          <Field label="Project (optional)">
            <select className="pw-input" value={project} onChange={(e) => setProject(e.target.value)}>
              <option value="">No project</option>
              {projects.map((p) => (
                <option key={p.id} value={p.id}>{p.name}</option>
              ))}
            </select>
          </Field>
          <Field label="Overlap policy">
            <select className="pw-input" value={overlap} onChange={(e) => setOverlap(e.target.value)}>
              {OVERLAP.map((o) => (
                <option key={o} value={o}>{o}</option>
              ))}
            </select>
          </Field>
          <Field label="Max attempts">
            <input className="pw-input" type="number" min={1} value={maxAttempts} onChange={(e) => setMaxAttempts(e.target.value)} placeholder="default" />
          </Field>
          <Field label="Timeout (min)">
            <input className="pw-input" type="number" min={1} value={timeout} onChange={(e) => setTimeoutMin(e.target.value)} placeholder="default" />
          </Field>
          <label className="flex cursor-pointer items-end gap-2.5 pb-2.5 text-[13px]">
            <input type="checkbox" className="h-4 w-4 accent-teal-600" checked={enabled} onChange={(e) => setEnabled(e.target.checked)} />
            Enabled
          </label>
        </div>
        <Field label="Prompt (markdown)">
          <textarea className="pw-input min-h-32 font-mono text-[12.5px]" value={prompt} onChange={(e) => setPrompt(e.target.value)} placeholder="Review the open pull requests and…" />
        </Field>
        <div className="flex justify-end gap-2 pt-1">
          <Button variant="secondary" size="sm" onPress={onClose}>Cancel</Button>
          <Button size="sm" isPending={save.isPending} isDisabled={!agent || !prompt.trim() || (!initial && !name.trim())} onPress={() => save.mutate()}>
            {initial ? 'Save' : 'Create'}
          </Button>
        </div>
      </div>
    </div>
  )
}

export default function RoutinesPage() {
  const { slug } = useParams()
  const { user } = useMe()
  const qc = useQueryClient()

  const { data: wsData } = useQuery({
    queryKey: ['workspace', slug],
    queryFn: () => api.workspaces.get(slug!),
  })
  const { data, isPending, error } = useQuery({
    queryKey: ['ws-routines', slug],
    queryFn: () => api.routines.list(slug!),
    enabled: !!slug,
  })
  const { data: agentsData } = useQuery({
    queryKey: ['ws-agents', slug],
    queryFn: () => api.agents.wsList(slug!),
    enabled: !!slug,
  })
  const { data: personalAgents } = useQuery({
    queryKey: ['personal-agents'],
    queryFn: () => api.agents.personalList(),
  })
  const { data: projectsData } = useQuery({
    queryKey: ['ws-projects', slug],
    queryFn: () => api.projects.list(slug!),
    enabled: !!slug,
  })

  const isWsAdmin = wsData?.role === 'admin' || user.org_role === 'admin'
  const [createOpen, setCreateOpen] = useState(false)
  const [editTarget, setEditTarget] = useState<Routine | null>(null)
  const [openIds, setOpenIds] = useState<Set<string>>(new Set())

  const invalidate = () => qc.invalidateQueries({ queryKey: ['ws-routines', slug] })
  const del = useMutation({
    mutationFn: (id: string) => api.routines.delete(slug!, id),
    onSuccess: invalidate,
  })
  const toggleOpen = (id: string) =>
    setOpenIds((prev) => {
      const next = new Set(prev)
      if (next.has(id)) next.delete(id)
      else next.add(id)
      return next
    })

  if (isPending) return <Spinner />
  if (error) return <ErrorBanner message={error.message} />

  const routines = data?.routines ?? []
  const agents = [
    ...(agentsData?.agents ?? []).map((a) => ({ id: a.id, name: a.name, mine: false })),
    ...(personalAgents?.agents ?? []).map((a) => ({ id: a.id, name: a.name, mine: true })),
  ]
  const projects = (projectsData?.projects ?? []).map((p) => ({ id: p.project.id, name: p.project.name }))

  return (
    <div className="mx-auto max-w-4xl">
      <div className="mb-4 flex items-center justify-between">
        <div>
          <nav className="mb-1 flex items-center gap-1.5 text-[12px] text-zinc-500">
            <Link to="/" className="hover:text-teal-600">Workspaces</Link>
            <Cr size={12} />
            <span>{wsData?.workspace.name}</span>
          </nav>
          <h1 className="font-heading text-xl font-bold tracking-tight">Routines</h1>
        </div>
        {isWsAdmin && (
          <Button size="sm" onPress={() => setCreateOpen(true)}>
            <Plus size={14} /> New routine
          </Button>
        )}
      </div>
      <WsNav slug={slug!} />

      <p className="mb-4 text-[12.5px] text-zinc-500">
        Routines schedule recurring agent work (cron) or run on demand.
        Scheduling is activated in the next milestone; runs are listed here.
      </p>

      <Card className="divide-y divide-zinc-100 dark:divide-zinc-800">
        {routines.map((r) => (
          <div key={r.id} className="px-5 py-3.5">
            <div className="flex items-center gap-3">
              <button
                aria-label="Toggle runs"
                className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                onClick={() => toggleOpen(r.id)}
              >
                {openIds.has(r.id) ? <ChevronDown size={14} /> : <ChevronRight size={14} />}
              </button>
              <div className="grid h-9 w-9 shrink-0 place-items-center rounded-lg bg-sky-500/10 text-sky-700 dark:text-sky-300">
                <Clock size={16} />
              </div>
              <div className="min-w-0 flex-1">
                <p className="truncate text-[13.5px] font-medium">
                  {r.name}
                  <span className="ml-2 font-mono text-[11.5px] text-zinc-400">{r.slug}</span>
                </p>
                <p className="truncate font-mono text-[11.5px] text-zinc-500">
                  {r.cron || 'on-demand'}
                  {r.next_run_at ? ` · next: ${new Date(r.next_run_at).toLocaleString()}` : ''}
                </p>
              </div>
              {!r.enabled && (
                <span className="rounded-md bg-zinc-200/70 px-1.5 py-0.5 text-[11px] font-semibold text-zinc-600 dark:bg-zinc-800 dark:text-zinc-400">
                  disabled
                </span>
              )}
              {r.consecutive_failures > 0 && (
                <span className="rounded-md bg-red-500/10 px-1.5 py-0.5 text-[11px] font-semibold text-red-700 dark:text-red-300">
                  {r.consecutive_failures} failed
                </span>
              )}
              {isWsAdmin && (
                <button
                  aria-label="Edit routine"
                  className="rounded-lg px-2 py-1.5 text-[12px] font-medium text-zinc-500 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                  onClick={() => setEditTarget(r)}
                >
                  Edit
                </button>
              )}
              {isWsAdmin && (
                <button
                  aria-label="Delete routine"
                  className="rounded-lg p-1.5 text-zinc-400 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-950/40"
                  onClick={() => {
                    if (confirm(`Delete routine "${r.name}"?`)) del.mutate(r.id)
                  }}
                >
                  <Trash2 size={14} />
                </button>
              )}
            </div>
            {openIds.has(r.id) && <RoutineRuns slug={slug!} routineId={r.id} />}
          </div>
        ))}
        {routines.length === 0 && (
          <p className="px-5 py-10 text-center text-sm text-zinc-500">
            No routines yet.
          </p>
        )}
      </Card>

      <Modal isOpen={createOpen} onClose={() => setCreateOpen(false)} title="New routine">
        <RoutineForm
          slug={slug!}
          initial={null}
          agents={agents}
          projects={projects}
          onSaved={() => { setCreateOpen(false); invalidate() }}
          onClose={() => setCreateOpen(false)}
        />
      </Modal>
      <Modal isOpen={!!editTarget} onClose={() => setEditTarget(null)} title={editTarget ? `Edit routine · ${editTarget.name}` : ''}>
        {editTarget && (
          <RoutineForm
            key={editTarget.id}
            slug={slug!}
            initial={editTarget}
            agents={agents}
            projects={projects}
            onSaved={() => { setEditTarget(null); invalidate() }}
            onClose={() => setEditTarget(null)}
          />
        )}
      </Modal>
    </div>
  )
}

function RoutineRuns({ slug, routineId }: { slug: string; routineId: string }) {
  const { data, isPending } = useQuery({
    queryKey: ['routine-runs', slug, routineId],
    queryFn: () => api.routines.runs(slug, routineId),
  })
  const runs = data?.runs ?? []
  return (
    <div className="mt-3 ml-12 rounded-lg border border-zinc-200 bg-zinc-50/50 px-3.5 py-2.5 dark:border-zinc-800 dark:bg-zinc-900/40">
      {isPending ? (
        <p className="text-[12px] text-zinc-400">Loading runs…</p>
      ) : runs.length === 0 ? (
        <p className="text-[12px] text-zinc-400">No runs yet (scheduler activates in the next milestone).</p>
      ) : (
        runs.map((r) => (
          <p key={r.id} className="font-mono text-[12px] text-zinc-500">
            {r.id} · {r.status}
            {r.started_at ? ` · ${new Date(r.started_at).toLocaleString()}` : ''}
          </p>
        ))
      )}
    </div>
  )
}
