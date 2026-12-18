import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { Modal } from '../components/Modal'
import { Check, ChevronRight, Play, Plus, Trash2, X, XCircle } from 'lucide-react'
import { Link, useParams } from 'react-router-dom'
import { api, type SeedTask } from '../api'
import { useMe } from '../lib/hooks'
import { ErrorBanner, Field, Spinner } from '../components/ui'
import SeedTimeline from '../components/SeedTimeline'
import { StatusChip } from './Project'

const STAGES = ['ideate', 'plan', 'execute', 'review', 'merge']

export default function SeedPage() {
  const { slug, id: projectId, seedId } = useParams()
  const { user } = useMe()
  const qc = useQueryClient()

  const { data: projData } = useQuery({
    queryKey: ['project', projectId],
    queryFn: () => api.projects.get(projectId!),
    enabled: !!projectId,
  })
  const { data, isPending, error } = useQuery({
    queryKey: ['seed', projectId, seedId],
    queryFn: () => api.seeds.get(projectId!, seedId!),
    enabled: !!projectId && !!seedId,
  })
  const { data: tasksData } = useQuery({
    queryKey: ['seed-tasks', projectId, seedId],
    queryFn: () => api.seeds.tasks.list(projectId!, seedId!),
    enabled: !!projectId && !!seedId,
  })
  const { data: agentsData } = useQuery({
    queryKey: ['ws-agents', slug],
    queryFn: () => api.agents.wsList(slug!),
    enabled: !!slug,
  })

  const [editing, setEditing] = useState(false)
  const [title, setTitle] = useState('')
  const [body, setBody] = useState('')
  const [spec, setSpec] = useState('')
  const [err, setErr] = useState('')

  const [taskOpen, setTaskOpen] = useState(false)
  const [taskTitle, setTaskTitle] = useState('')
  const [taskAgent, setTaskAgent] = useState('')
  const [taskErr, setTaskErr] = useState('')

  const role = projData?.role
  const isMaintainer = role === 'maintainer' || user.org_role === 'admin'
  const isDeveloper = isMaintainer || role === 'developer'
  const agents = agentsData?.agents ?? []

  const invalidate = () => {
    qc.invalidateQueries({ queryKey: ['seed', projectId, seedId] })
    qc.invalidateQueries({ queryKey: ['project-seeds', projectId] })
    qc.invalidateQueries({ queryKey: ['seed-tasks', projectId, seedId] })
    qc.invalidateQueries({ queryKey: ['seed-runs', projectId, seedId] })
  }

  const save = useMutation({
    mutationFn: () =>
      api.seeds.patch(projectId!, seedId!, { title, body_md: body, specification: spec || undefined }),
    onSuccess: () => { invalidate(); setEditing(false); setErr('') },
    onError: (e) => setErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const transition = useMutation({
    mutationFn: (fn: 'stage' | 'stop' | 'close') => api.seeds[fn](projectId!, seedId!),
    onSuccess: invalidate,
  })
  const del = useMutation({
    mutationFn: () => api.seeds.delete(projectId!, seedId!),
    onSuccess: () => { invalidate(); window.history.back() },
  })
  const addTask = useMutation({
    mutationFn: () =>
      api.seeds.tasks.create(projectId!, seedId!, {
        title: taskTitle,
        agent_id: taskAgent || undefined,
      }),
    onSuccess: () => { invalidate(); setTaskOpen(false); setTaskTitle(''); setTaskAgent(''); setTaskErr('') },
    onError: (e) => setTaskErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const patchTask = useMutation({
    mutationFn: ({ t, data }: { t: SeedTask; data: Partial<SeedTask> }) =>
      api.seeds.tasks.patch(projectId!, seedId!, t.id, data),
    onSuccess: invalidate,
  })
  const delTask = useMutation({
    mutationFn: (t: SeedTask) => api.seeds.tasks.delete(projectId!, seedId!, t.id),
    onSuccess: invalidate,
  })

  if (isPending) return <Spinner />
  if (error) return <ErrorBanner message={error.message} />

  const s = data!.seed
  const tasks = (tasksData?.tasks ?? []).slice().sort((a, b) => a.position - b.position)
  const editable = s.status === 'staged' && isDeveloper

  const startEdit = () => {
    setTitle(s.title)
    setBody(s.body_md ?? '')
    setSpec(s.specification ?? '')
    setEditing(true)
  }

  return (
    <div className="mx-auto max-w-4xl">
      <nav className="mb-1 flex items-center gap-1.5 text-[12px] text-zinc-500">
        <Link to={`/w/${slug}/projects`} className="hover:text-teal-600">Projects</Link>
        <ChevronRight size={12} />
        <Link to={`/w/${slug}/projects/${projectId}`} className="hover:text-teal-600">{projData?.project.name}</Link>
        <ChevronRight size={12} />
        <span>{s.title}</span>
      </nav>

      <div className="mb-6 flex items-start justify-between gap-4">
        <div className="min-w-0">
          <h1 className="font-heading text-xl font-bold tracking-tight">{s.title}</h1>
          <div className="mt-1.5 flex flex-wrap items-center gap-2">
            <StatusChip status={s.status} />
            {s.current_stage && (
              <span className="rounded-md bg-teal-500/10 px-1.5 py-0.5 text-[11px] font-semibold text-teal-700 dark:text-teal-300">
                stage: {s.current_stage}
              </span>
            )}
            {s.blocked_reason && <span className="text-[12px] text-red-600">{s.blocked_reason}</span>}
          </div>
          {/* stage tracker */}
          <div className="mt-3 flex items-center gap-1">
            {STAGES.map((st, i) => {
              const cur = s.current_stage ? STAGES.indexOf(s.current_stage) : -1
              const done = cur >= 0 && i < cur
              const active = s.current_stage === st
              return (
                <div key={st} className="flex items-center gap-1">
                  {i > 0 && <div className={`h-px w-4 ${done || active ? 'bg-teal-500' : 'bg-zinc-300 dark:bg-zinc-700'}`} />}
                  <span
                    className={`rounded-md px-2 py-0.5 text-[11px] font-medium ${
                      active
                        ? 'bg-teal-600 text-white'
                        : done
                          ? 'bg-teal-500/10 text-teal-700 dark:text-teal-300'
                          : 'bg-zinc-100 text-zinc-400 dark:bg-zinc-800/70 dark:text-zinc-500'
                    }`}
                  >
                    {st}
                  </span>
                </div>
              )
            })}
          </div>
        </div>
        <div className="flex shrink-0 items-center gap-1.5">
          {editable && (
            <Button variant="secondary" size="sm" onPress={startEdit}>Edit</Button>
          )}
          {isMaintainer && s.status === 'staged' && (
            <Button size="sm" isPending={transition.isPending} onPress={() => transition.mutate('stage')}>
              <Play size={14} /> Queue
            </Button>
          )}
          {isMaintainer && s.status === 'queued' && (
            <Button variant="secondary" size="sm" isPending={transition.isPending} onPress={() => transition.mutate('stop')}>
              <X size={14} /> Stop
            </Button>
          )}
          {isMaintainer && (s.status === 'staged' || s.status === 'stopped') && (
            <Button variant="secondary" size="sm" isPending={transition.isPending} onPress={() => transition.mutate('close')}>
              <XCircle size={14} /> Close
            </Button>
          )}
          {isMaintainer && (
            <button
              aria-label="Delete seed"
              className="rounded-lg p-2 text-zinc-400 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-950/40"
              onClick={() => { if (confirm('Delete this seed and its tasks?')) del.mutate() }}
            >
              <Trash2 size={14} />
            </button>
          )}
        </div>
      </div>

      <Card className="mb-8 px-5 py-4">
        <pre className="whitespace-pre-wrap font-sans text-[13.5px] leading-relaxed text-zinc-700 dark:text-zinc-300">
          {s.body_md || <span className="text-zinc-400">No description.</span>}
        </pre>
        {s.specification && (
          <div className="mt-4 border-t border-zinc-100 pt-4 dark:border-zinc-800">
            <p className="mb-2 text-[12px] font-semibold uppercase tracking-wider text-zinc-400">Specification</p>
            <pre className="whitespace-pre-wrap font-sans text-[13px] leading-relaxed text-zinc-600 dark:text-zinc-400">
              {s.specification}
            </pre>
          </div>
        )}
        <p className="mt-4 text-[11.5px] text-zinc-400">
          {s.id} · created by {s.created_by ?? '—'} · policy def {s.policy_definition_id ?? '—'}
        </p>
      </Card>

      <SeedTimeline projectId={projectId!} seedId={seedId!} />

      <h2 className="mb-3 flex items-center justify-between text-[15px] font-semibold">
        <span>Tasks <span className="text-zinc-400">({tasks.length})</span></span>
        {isDeveloper && (
          <Button size="sm" variant="secondary" onPress={() => setTaskOpen(true)}>
            <Plus size={14} /> Add task
          </Button>
        )}
      </h2>
      <Card className="divide-y divide-zinc-100 dark:divide-zinc-800">
        {tasks.map((t) => (
          <div key={t.id} className="flex items-center gap-3 px-5 py-3">
            <button
              aria-label="Toggle task status"
              className="grid h-5 w-5 shrink-0 place-items-center rounded-md border border-zinc-300 text-transparent transition-colors dark:border-zinc-600"
              onClick={() =>
                patchTask.mutate({ t, data: { status: t.status === 'done' ? 'todo' : 'done' } })
              }
              style={t.status === 'done' ? { background: 'rgb(13 148 136)', borderColor: 'rgb(13 148 136)', color: 'white' } : undefined}
            >
              <Check size={12} />
            </button>
            <div className="min-w-0 flex-1">
              <p className={`truncate text-[13.5px] font-medium ${t.status === 'done' ? 'text-zinc-400 line-through' : ''}`}>
                {t.title}
              </p>
              {t.description && <p className="truncate text-[12px] text-zinc-500">{t.description}</p>}
            </div>
            {t.status !== 'done' && (
              <select
                className="rounded-lg border border-zinc-300 bg-white px-2 py-1 text-[12px] dark:border-zinc-700 dark:bg-zinc-900"
                value={t.status}
                onChange={(e) => patchTask.mutate({ t, data: { status: e.target.value } })}
              >
                <option value="todo">todo</option>
                <option value="doing">doing</option>
                <option value="done">done</option>
              </select>
            )}
            <span className="font-mono text-[11px] text-zinc-400">#{t.position}</span>
            {isDeveloper && (
              <button
                aria-label="Delete task"
                className="rounded-lg p-1.5 text-zinc-400 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-950/40"
                onClick={() => { if (confirm('Delete this task?')) delTask.mutate(t) }}
              >
                <Trash2 size={13} />
              </button>
            )}
          </div>
        ))}
        {tasks.length === 0 && (
          <p className="px-5 py-8 text-center text-sm text-zinc-500">No tasks yet.</p>
        )}
      </Card>

      <Modal isOpen={editing} onClose={() => setEditing(false)} title="Edit seed">
        <ErrorBanner message={err} />
        <div className="mt-4 space-y-4">
          <Field label="Title">
            <input className="pw-input" value={title} onChange={(e) => setTitle(e.target.value)} />
          </Field>
          <Field label="Description (markdown)">
            <textarea className="pw-input min-h-28" value={body} onChange={(e) => setBody(e.target.value)} />
          </Field>
          <Field label="Specification (markdown)">
            <textarea className="pw-input min-h-28" value={spec} onChange={(e) => setSpec(e.target.value)} />
          </Field>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setEditing(false)}>Cancel</Button>
            <Button size="sm" isPending={save.isPending} onPress={() => save.mutate()}>Save</Button>
          </div>
        </div>
      </Modal>

      <Modal isOpen={taskOpen} onClose={() => setTaskOpen(false)} title="Add task">
        <ErrorBanner message={taskErr} />
        <div className="mt-4 space-y-4">
          <Field label="Title">
            <input className="pw-input" value={taskTitle} onChange={(e) => setTaskTitle(e.target.value)} placeholder="Write the failing test" />
          </Field>
          <Field label="Agent (optional)">
            <select className="pw-input" value={taskAgent} onChange={(e) => setTaskAgent(e.target.value)}>
              <option value="">No agent</option>
              {agents.map((a) => (
                <option key={a.id} value={a.id}>{a.name}</option>
              ))}
            </select>
          </Field>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setTaskOpen(false)}>Cancel</Button>
            <Button size="sm" isPending={addTask.isPending} isDisabled={!taskTitle.trim()} onPress={() => addTask.mutate()}>
              Add
            </Button>
          </div>
        </div>
      </Modal>
    </div>
  )
}
