import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { Modal } from '../components/Modal'
import { BookOpen, ChevronRight, Plus, Trash2 } from 'lucide-react'
import { Link, useParams } from 'react-router-dom'
import { api, type Skill } from '../api'
import { useMe } from '../lib/hooks'
import { ErrorBanner, Field, Spinner } from '../components/ui'
import { WsNav } from '../components/WsNav'

export default function SkillsPage() {
  const { slug } = useParams()
  const { user } = useMe()
  const qc = useQueryClient()

  const { data: wsData } = useQuery({
    queryKey: ['workspace', slug],
    queryFn: () => api.workspaces.get(slug!),
  })
  const { data, isPending, error } = useQuery({
    queryKey: ['ws-skills', slug],
    queryFn: () => api.skills.wsList(slug!),
    enabled: !!slug,
  })

  const isWsAdmin = wsData?.role === 'admin' || user.org_role === 'admin'

  const [createOpen, setCreateOpen] = useState(false)
  const [name, setName] = useState('')
  const [projSlug, setProjSlug] = useState('')
  const [description, setDescription] = useState('')
  const [body, setBody] = useState('')
  const [err, setErr] = useState('')

  const [editOpen, setEditOpen] = useState(false)
  const [target, setTarget] = useState<Skill | null>(null)
  const [eName, setEName] = useState('')
  const [eDescription, setEDescription] = useState('')
  const [eBody, setEBody] = useState('')
  const [editErr, setEditErr] = useState('')

  const invalidate = () => qc.invalidateQueries({ queryKey: ['ws-skills', slug] })

  const create = useMutation({
    mutationFn: () =>
      api.skills.wsCreate(slug!, {
        name,
        slug: projSlug || name.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '') || 'skill',
        description: description || undefined,
        body_md: body,
      }),
    onSuccess: () => {
      invalidate()
      setCreateOpen(false)
      setName('')
      setProjSlug('')
      setDescription('')
      setBody('')
      setErr('')
    },
    onError: (e) => setErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const save = useMutation({
    mutationFn: () =>
      api.skills.patch(target!.id, { name: eName, description: eDescription, body_md: eBody }),
    onSuccess: () => {
      invalidate()
      setEditOpen(false)
      setTarget(null)
      setEditErr('')
    },
    onError: (e) => setEditErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const archive = useMutation({
    mutationFn: (id: string) => api.skills.archive(id),
    onSuccess: invalidate,
  })
  const del = useMutation({
    mutationFn: (id: string) => api.skills.delete(id),
    onSuccess: invalidate,
  })

  if (isPending) return <Spinner />
  if (error) return <ErrorBanner message={error.message} />

  const skills = data?.skills ?? []

  const startEdit = (s: Skill) => {
    setTarget(s)
    setEName(s.name)
    setEDescription(s.description)
    setEBody(s.body_md)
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
          <h1 className="font-heading text-xl font-bold tracking-tight">Skills</h1>
        </div>
        {isWsAdmin && (
          <Button size="sm" onPress={() => setCreateOpen(true)}>
            <Plus size={14} /> New skill
          </Button>
        )}
      </div>
      <WsNav slug={slug!} />

      <Card className="divide-y divide-zinc-100 dark:divide-zinc-800">
        {skills.map((s) => (
          <div key={s.id} className="px-5 py-3.5">
            <div className="flex items-center gap-3">
              <div className="grid h-9 w-9 shrink-0 place-items-center rounded-lg bg-violet-500/10 text-violet-700 dark:text-violet-300">
                <BookOpen size={16} />
              </div>
              <div className="min-w-0 flex-1">
                <p className="truncate text-[13.5px] font-medium">
                  {s.name}
                  <span className="ml-2 font-mono text-[11.5px] text-zinc-400">{s.slug}</span>
                </p>
                {s.description && <p className="truncate text-[12px] text-zinc-500">{s.description}</p>}
              </div>
              {s.archived_at && (
                <span className="rounded-md bg-zinc-200/70 px-1.5 py-0.5 text-[11px] font-semibold text-zinc-600 dark:bg-zinc-800 dark:text-zinc-400">
                  archived
                </span>
              )}
              {isWsAdmin && !s.archived_at && (
                <button
                  aria-label="Edit skill"
                  className="rounded-lg px-2 py-1.5 text-[12px] font-medium text-zinc-500 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                  onClick={() => startEdit(s)}
                >
                  Edit
                </button>
              )}
              {isWsAdmin && !s.archived_at && (
                <button
                  aria-label="Archive skill"
                  className="rounded-lg px-2 py-1.5 text-[12px] font-medium text-zinc-500 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                  onClick={() => {
                    if (confirm(`Archive skill "${s.name}"?`)) archive.mutate(s.id)
                  }}
                >
                  Archive
                </button>
              )}
              {isWsAdmin && (
                <button
                  aria-label="Delete skill"
                  className="rounded-lg p-1.5 text-zinc-400 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-950/40"
                  onClick={() => {
                    if (confirm(`Delete skill "${s.name}"?`)) del.mutate(s.id)
                  }}
                >
                  <Trash2 size={14} />
                </button>
              )}
            </div>
          </div>
        ))}
        {skills.length === 0 && (
          <p className="px-5 py-10 text-center text-sm text-zinc-500">
            No workspace skills yet. Personal skills live in your profile.
          </p>
        )}
      </Card>

      <Modal isOpen={createOpen} onClose={() => setCreateOpen(false)} title="New skill">
        <ErrorBanner message={err} />
        <div className="mt-4 space-y-4">
          <Field label="Name">
            <input className="pw-input" value={name} onChange={(e) => setName(e.target.value)} placeholder="Go code review" />
          </Field>
          <Field label="Slug">
            <input className="pw-input" value={projSlug} onChange={(e) => setProjSlug(e.target.value)} placeholder="auto-generated from name" />
          </Field>
          <Field label="Description">
            <input className="pw-input" value={description} onChange={(e) => setDescription(e.target.value)} placeholder="What the agent should do with it" />
          </Field>
          <Field label="Body (markdown)">
            <textarea className="pw-input min-h-40 font-mono text-[12.5px]" value={body} onChange={(e) => setBody(e.target.value)} placeholder={'## Instructions\nAlways run the linter…'} />
          </Field>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setCreateOpen(false)}>Cancel</Button>
            <Button size="sm" isPending={create.isPending} isDisabled={!name.trim() || !body.trim()} onPress={() => create.mutate()}>
              Create
            </Button>
          </div>
        </div>
      </Modal>

      <Modal isOpen={editOpen} onClose={() => { setEditOpen(false); setTarget(null) }} title="Edit skill">
        <ErrorBanner message={editErr} />
        <div className="mt-4 space-y-4">
          <Field label="Name">
            <input className="pw-input" value={eName} onChange={(e) => setEName(e.target.value)} />
          </Field>
          <Field label="Description">
            <input className="pw-input" value={eDescription} onChange={(e) => setEDescription(e.target.value)} />
          </Field>
          <Field label="Body (markdown)">
            <textarea className="pw-input min-h-40 font-mono text-[12.5px]" value={eBody} onChange={(e) => setEBody(e.target.value)} />
          </Field>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => { setEditOpen(false); setTarget(null) }}>Cancel</Button>
            <Button size="sm" isPending={save.isPending} onPress={() => save.mutate()}>
              Save
            </Button>
          </div>
        </div>
      </Modal>
    </div>
  )
}
