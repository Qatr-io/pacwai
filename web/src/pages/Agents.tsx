import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { Modal } from '../components/Modal'
import { Bot, ChevronRight, Plus, Trash2 } from 'lucide-react'
import { Link, useParams } from 'react-router-dom'
import { api, type Agent } from '../api'
import { useMe } from '../lib/hooks'
import { ErrorBanner, Field, Spinner } from '../components/ui'
import { WsNav } from '../components/WsNav'

function SkillPicker({ agentId, slug }: { agentId: string; slug: string }) {
  const qc = useQueryClient()
  const { data } = useQuery({
    queryKey: ['agent-skills', agentId],
    queryFn: () => api.agents.skills.list(agentId),
  })
  const { data: skillsData } = useQuery({
    queryKey: ['ws-skills', slug],
    queryFn: () => api.skills.wsList(slug),
  })
  const attach = useMutation({
    mutationFn: (skillId: string) => api.agents.skills.attach(agentId, skillId),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['agent-skills', agentId] }),
  })
  const detach = useMutation({
    mutationFn: (skillId: string) => api.agents.skills.detach(agentId, skillId),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['agent-skills', agentId] }),
  })

  const attached = new Set((data?.skills ?? []).map((s) => s.id))
  const pool = skillsData?.skills ?? []
  return (
    <div className="max-h-52 space-y-1.5 overflow-y-auto rounded-lg border border-zinc-200 p-2 dark:border-zinc-700">
      {pool.length === 0 && (
        <p className="px-1 py-2 text-[12px] text-zinc-400">No workspace skills yet.</p>
      )}
      {pool.map((s) => (
        <label
          key={s.id}
          className="flex cursor-pointer items-center gap-2.5 rounded-lg px-2 py-1.5 hover:bg-zinc-50 dark:hover:bg-zinc-800/50"
        >
          <input
            type="checkbox"
            className="h-4 w-4 accent-teal-600"
            checked={attached.has(s.id)}
            onChange={(e) => (e.target.checked ? attach.mutate(s.id) : detach.mutate(s.id))}
          />
          <span className="min-w-0 flex-1 truncate text-[13px] font-medium">{s.name}</span>
          <span className="font-mono text-[11px] text-zinc-400">{s.slug}</span>
        </label>
      ))}
    </div>
  )
}

export default function AgentsPage() {
  const { slug } = useParams()
  const { user } = useMe()
  const qc = useQueryClient()

  const { data: wsData } = useQuery({
    queryKey: ['workspace', slug],
    queryFn: () => api.workspaces.get(slug!),
  })
  const { data, isPending, error } = useQuery({
    queryKey: ['ws-agents', slug],
    queryFn: () => api.agents.wsList(slug!),
    enabled: !!slug,
  })

  const isWsAdmin = wsData?.role === 'admin' || user.org_role === 'admin'

  const [createOpen, setCreateOpen] = useState(false)
  const [name, setName] = useState('')
  const [model, setModel] = useState('')
  const [description, setDescription] = useState('')
  const [systemPrompt, setSystemPrompt] = useState('')
  const [err, setErr] = useState('')

  const [editOpen, setEditOpen] = useState(false)
  const [editTarget, setEditTarget] = useState<Agent | null>(null)
  const [eName, setEName] = useState('')
  const [eModel, setEModel] = useState('')
  const [eDescription, setEDescription] = useState('')
  const [eSystemPrompt, setESystemPrompt] = useState('')
  const [editErr, setEditErr] = useState('')

  const invalidate = () => {
    qc.invalidateQueries({ queryKey: ['ws-agents', slug] })
  }

  const create = useMutation({
    mutationFn: () =>
      api.agents.wsCreate(slug!, {
        name,
        model,
        description: description || undefined,
        system_prompt: systemPrompt || undefined,
      }),
    onSuccess: () => {
      invalidate()
      setCreateOpen(false)
      setName('')
      setModel('')
      setDescription('')
      setSystemPrompt('')
      setErr('')
    },
    onError: (e) => setErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const save = useMutation({
    mutationFn: () =>
      api.agents.patch(editTarget!.id, {
        name: eName,
        model: eModel,
        description: eDescription,
        system_prompt: eSystemPrompt,
      }),
    onSuccess: () => {
      invalidate()
      setEditOpen(false)
      setEditTarget(null)
      setEditErr('')
    },
    onError: (e) => setEditErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const del = useMutation({
    mutationFn: (id: string) => api.agents.delete(id),
    onSuccess: invalidate,
  })

  if (isPending) return <Spinner />
  if (error) return <ErrorBanner message={error.message} />

  const agents = data?.agents ?? []

  const startEdit = (a: Agent) => {
    setEditTarget(a)
    setEName(a.name)
    setEModel(a.model)
    setEDescription(a.description)
    setESystemPrompt(a.system_prompt)
    setEditErr('')
    setEditOpen(true)
  }

  return (
    <div className="mx-auto max-w-4xl">
      <div className="mb-4 flex items-center justify-between">
        <div>
          <nav className="mb-1 flex items-center gap-1.5 text-[12px] text-zinc-500">
            <Link to="/" className="hover:text-teal-600">Workspaces</Link>
            <ChevronRight size={12} />
            <span>{wsData?.workspace.name}</span>
          </nav>
          <h1 className="font-heading text-xl font-bold tracking-tight">Agents</h1>
        </div>
        {isWsAdmin && (
          <Button size="sm" onPress={() => setCreateOpen(true)}>
            <Plus size={14} /> New agent
          </Button>
        )}
      </div>
      <WsNav slug={slug!} />

      <Card className="divide-y divide-zinc-100 dark:divide-zinc-800">
        {agents.map((a) => (
          <div key={a.id} className="px-5 py-3.5">
            <div className="flex items-center gap-3">
              <div className="grid h-9 w-9 shrink-0 place-items-center rounded-lg bg-teal-500/10 text-teal-700 dark:text-teal-300">
                <Bot size={16} />
              </div>
              <div className="min-w-0 flex-1">
                <p className="truncate text-[13.5px] font-medium">
                  {a.name}
                  <span className="ml-2 font-mono text-[11.5px] text-zinc-400">{a.model}</span>
                </p>
                {a.description && <p className="truncate text-[12px] text-zinc-500">{a.description}</p>}
              </div>
              {isWsAdmin && (
                <>
                  <button
                    aria-label="Edit agent"
                    className="rounded-lg px-2 py-1.5 text-[12px] font-medium text-zinc-500 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                    onClick={() => startEdit(a)}
                  >
                    Edit
                  </button>
                  <button
                    aria-label="Delete agent"
                    className="rounded-lg p-1.5 text-zinc-400 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-950/40"
                    onClick={() => {
                      if (confirm(`Delete agent "${a.name}"?`)) del.mutate(a.id)
                    }}
                  >
                    <Trash2 size={14} />
                  </button>
                </>
              )}
            </div>
            {a.system_prompt && (
              <pre className="mt-2 max-h-24 overflow-y-auto whitespace-pre-wrap rounded-lg bg-zinc-50 px-3 py-2 font-mono text-[11.5px] text-zinc-500 dark:bg-zinc-800/50">
                {a.system_prompt}
              </pre>
            )}
          </div>
        ))}
        {agents.length === 0 && (
          <p className="px-5 py-10 text-center text-sm text-zinc-500">
            No workspace agents yet. Personal agents live in your profile.
          </p>
        )}
      </Card>

      <Modal isOpen={createOpen} onClose={() => setCreateOpen(false)} title="New agent">
        <ErrorBanner message={err} />
        <div className="mt-4 space-y-4">
          <Field label="Name">
            <input className="pw-input" value={name} onChange={(e) => setName(e.target.value)} placeholder="Builder" />
          </Field>
          <Field label="Model">
            <input className="pw-input" value={model} onChange={(e) => setModel(e.target.value)} placeholder="claude-sonnet-4-5" />
          </Field>
          <Field label="Description">
            <input className="pw-input" value={description} onChange={(e) => setDescription(e.target.value)} placeholder="Short description" />
          </Field>
          <Field label="System prompt">
            <textarea className="pw-input min-h-28" value={systemPrompt} onChange={(e) => setSystemPrompt(e.target.value)} placeholder="You are a careful backend engineer…" />
          </Field>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setCreateOpen(false)}>Cancel</Button>
            <Button size="sm" isPending={create.isPending} isDisabled={!name.trim() || !model.trim()} onPress={() => create.mutate()}>
              Create
            </Button>
          </div>
        </div>
      </Modal>

      <Modal isOpen={editOpen} onClose={() => { setEditOpen(false); setEditTarget(null) }} title="Edit agent">
        <ErrorBanner message={editErr} />
        <div className="mt-4 space-y-4">
          <Field label="Name">
            <input className="pw-input" value={eName} onChange={(e) => setEName(e.target.value)} />
          </Field>
          <Field label="Model">
            <input className="pw-input" value={eModel} onChange={(e) => setEModel(e.target.value)} />
          </Field>
          <Field label="Description">
            <input className="pw-input" value={eDescription} onChange={(e) => setEDescription(e.target.value)} />
          </Field>
          <Field label="System prompt">
            <textarea className="pw-input min-h-28" value={eSystemPrompt} onChange={(e) => setESystemPrompt(e.target.value)} />
          </Field>
          <Field label="Skills">
            {editTarget && <SkillPicker agentId={editTarget.id} slug={slug!} />}
          </Field>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => { setEditOpen(false); setEditTarget(null) }}>Cancel</Button>
            <Button size="sm" isPending={save.isPending} onPress={() => save.mutate()}>
              Save
            </Button>
          </div>
        </div>
      </Modal>
    </div>
  )
}

