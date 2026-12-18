import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { Modal } from '../components/Modal'
import { ChevronRight, Pencil, Plus, Trash2, Users } from 'lucide-react'
import { Link, useParams } from 'react-router-dom'
import { api } from '../api'
import { useMe } from '../lib/hooks'
import { ErrorBanner, Field, RoleChip, Spinner } from '../components/ui'

export default function TeamPage() {
  const { slug, teamId } = useParams()
  const { user } = useMe()
  const qc = useQueryClient()

  const { data, isPending, error } = useQuery({
    queryKey: ['team', teamId],
    queryFn: () => api.teams.get(teamId!),
  })
  const { data: membersData } = useQuery({
    queryKey: ['team-members', teamId],
    queryFn: () => api.teams.members.list(teamId!),
    enabled: !!teamId,
  })

  const team = data?.team
  const canAdmin = (data?.role ?? '') === 'admin' || user.org_role === 'admin'

  const [renameOpen, setRenameOpen] = useState(false)
  const [name, setName] = useState('')
  const [addOpen, setAddOpen] = useState(false)
  const [email, setEmail] = useState('')
  const [role, setRole] = useState('member')
  const [err, setErr] = useState('')

  const invalidate = () => {
    qc.invalidateQueries({ queryKey: ['team', teamId] })
    qc.invalidateQueries({ queryKey: ['team-members', teamId] })
    qc.invalidateQueries({ queryKey: ['teams', slug] })
    qc.invalidateQueries({ queryKey: ['me'] })
  }

  const rename = useMutation({
    mutationFn: () => api.teams.patch(teamId!, name),
    onSuccess: () => { invalidate(); setRenameOpen(false); setErr('') },
    onError: (e) => setErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const del = useMutation({
    mutationFn: () => api.teams.delete(teamId!),
    onSuccess: () => { invalidate(); if (slug) location.assign(`/w/${slug}/teams`) },
    onError: (e) => setErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const add = useMutation({
    mutationFn: () => api.teams.members.add(teamId!, { email, role }),
    onSuccess: () => { invalidate(); setAddOpen(false); setEmail(''); setRole('member'); setErr('') },
    onError: (e) => setErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const patchRole = useMutation({
    mutationFn: ({ userId, role }: { userId: string; role: string }) =>
      api.teams.members.patch(teamId!, userId, role),
    onSuccess: invalidate,
  })
  const remove = useMutation({
    mutationFn: (userId: string) => api.teams.members.remove(teamId!, userId),
    onSuccess: invalidate,
  })

  if (isPending) return <Spinner />
  if (error) return <ErrorBanner message={error.message} />
  if (!team) return null

  const members = membersData?.members ?? []

  return (
    <div className="mx-auto max-w-4xl">
      <nav className="mb-1 flex items-center gap-1.5 text-[12px] text-zinc-500">
        <Link to={`/w/${slug}`} className="hover:text-teal-600">Workspace</Link>
        <ChevronRight size={12} />
        <Link to={`/w/${slug}/teams`} className="hover:text-teal-600">Teams</Link>
        <ChevronRight size={12} />
        <span>{team.name}</span>
      </nav>
      <div className="mb-6 flex items-center justify-between">
        <div>
          <h1 className="font-heading text-xl font-bold tracking-tight">{team.name}</h1>
          <p className="font-mono text-[12.5px] text-zinc-500">{team.slug}</p>
        </div>
        {canAdmin && (
          <div className="flex items-center gap-2">
            <Button variant="secondary" size="sm" onPress={() => { setName(team.name); setRenameOpen(true) }}>
              <Pencil size={13} /> Rename
            </Button>
            <Button variant="secondary" size="sm" onPress={() => {
              if (confirm('Delete this team? It must have no members first.')) del.mutate()
            }}>
              <Trash2 size={13} /> Delete
            </Button>
            <Button size="sm" onPress={() => setAddOpen(true)}>
              <Plus size={14} /> Add member
            </Button>
          </div>
        )}
      </div>

      <ErrorBanner message={err} />

      <h2 className="mb-3 mt-6 flex items-center gap-2 text-[15px] font-semibold">
        <Users size={15} /> Members <span className="text-zinc-400">({members.length})</span>
      </h2>
      <Card className="divide-y divide-zinc-100 dark:divide-zinc-800">
        {members.map((m) => (
          <div key={m.user_id} className="flex items-center gap-3 px-5 py-3">
            <div className="grid h-8 w-8 shrink-0 place-items-center rounded-full bg-lime-400/10 text-[12.5px] font-semibold text-lime-700 dark:text-lime-300">
              {(m.display_name || m.email).slice(0, 1).toUpperCase()}
            </div>
            <div className="min-w-0 flex-1">
              <p className="truncate text-[13.5px] font-medium">{m.display_name || m.email}</p>
              <p className="truncate text-[12px] text-zinc-500">{m.email}</p>
            </div>
            {canAdmin ? (
              <select
                className="rounded-lg border border-zinc-300 bg-white px-2 py-1 text-[12.5px] dark:border-zinc-700 dark:bg-zinc-900"
                value={m.role}
                onChange={(e) => patchRole.mutate({ userId: m.user_id, role: e.target.value })}
              >
                <option value="member">member</option>
                <option value="admin">admin</option>
              </select>
            ) : (
              <RoleChip role={m.role} />
            )}
            {canAdmin && m.user_id !== user.id && (
              <button
                aria-label="Remove member"
                className="rounded-lg p-1.5 text-zinc-400 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-950/40"
                onClick={() => { if (confirm(`Remove ${m.email} from this team?`)) remove.mutate(m.user_id) }}
              >
                <Trash2 size={14} />
              </button>
            )}
          </div>
        ))}
        {members.length === 0 && (
          <p className="px-5 py-8 text-center text-sm text-zinc-500">No members yet.</p>
        )}
      </Card>

      <Modal isOpen={renameOpen} onClose={() => setRenameOpen(false)} title="Rename team">
        <div className="mt-4 space-y-4">
          <Field label="Name">
            <input className="pw-input" value={name} onChange={(e) => setName(e.target.value)} />
          </Field>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setRenameOpen(false)}>Cancel</Button>
            <Button size="sm" isPending={rename.isPending} onPress={() => rename.mutate()}>
              Save
            </Button>
          </div>
        </div>
      </Modal>

      <Modal isOpen={addOpen} onClose={() => setAddOpen(false)} title="Add member to team">
        <ErrorBanner message={err} />
        <div className="mt-4 space-y-4">
          <Field label="Email">
            <input className="pw-input" type="email" value={email} onChange={(e) => setEmail(e.target.value)} placeholder="teammate@company.com" />
          </Field>
          <Field label="Role">
            <select className="pw-input" value={role} onChange={(e) => setRole(e.target.value)}>
              <option value="member">member</option>
              <option value="admin">admin</option>
            </select>
          </Field>
          <p className="text-[12px] text-zinc-400">
            The user must already be a member of the workspace.
          </p>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setAddOpen(false)}>Cancel</Button>
            <Button size="sm" isPending={add.isPending} onPress={() => add.mutate()}>Add</Button>
          </div>
        </div>
      </Modal>
    </div>
  )
}
