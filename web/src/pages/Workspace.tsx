import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { Modal } from '../components/Modal'
import { Boxes, ChevronRight, Plus, Trash2, Users } from 'lucide-react'
import { Link, useParams } from 'react-router-dom'
import { api } from '../api'
import { useMe } from '../lib/hooks'
import { ErrorBanner, Field, RoleChip, Spinner } from '../components/ui'
import { WsNav } from '../components/WsNav'

export default function WorkspacePage() {
  const { slug } = useParams()
  const { user } = useMe()
  const qc = useQueryClient()

  const { data: wsData, isPending, error: wsErr } = useQuery({
    queryKey: ['workspace', slug],
    queryFn: () => api.workspaces.get(slug!),
  })
  const { data: membersData } = useQuery({
    queryKey: ['ws-members', slug],
    queryFn: () => api.workspaces.members.list(slug!),
    enabled: !!slug,
  })

  const [addOpen, setAddOpen] = useState(false)
  const [email, setEmail] = useState('')
  const [role, setRole] = useState('member')
  const [error, setError] = useState('')

  const invalidate = () => {
    qc.invalidateQueries({ queryKey: ['ws-members', slug] })
    qc.invalidateQueries({ queryKey: ['workspace', slug] })
    qc.invalidateQueries({ queryKey: ['me'] })
  }

  const add = useMutation({
    mutationFn: () => api.workspaces.members.add(slug!, { email, role }),
    onSuccess: () => { invalidate(); setAddOpen(false); setEmail(''); setRole('member'); setError('') },
    onError: (e) => setError(e instanceof Error ? e.message : 'Request failed'),
  })
  const patchRole = useMutation({
    mutationFn: ({ userId, role }: { userId: string; role: string }) =>
      api.workspaces.members.patch(slug!, userId, role),
    onSuccess: invalidate,
  })
  const remove = useMutation({
    mutationFn: (userId: string) => api.workspaces.members.remove(slug!, userId),
    onSuccess: invalidate,
  })

  const wsRole = wsData?.role
  const isWsAdmin = wsRole === 'admin' || user.org_role === 'admin'
  const members = membersData?.members ?? []

  if (isPending) return <Spinner />
  if (wsErr) return <ErrorBanner message={wsErr.message} />

  const ws = wsData!.workspace

  return (
    <div className="mx-auto max-w-4xl">
      <div className="mb-6 flex items-center justify-between">
        <div>
          <nav className="mb-1 flex items-center gap-1.5 text-[12px] text-zinc-500">
            <Link to="/" className="hover:text-teal-600">Workspaces</Link>
            <ChevronRight size={12} />
            <span>{ws.name}</span>
          </nav>
          <h1 className="font-heading text-xl font-bold tracking-tight">{ws.name}</h1>
          <p className="font-mono text-[12.5px] text-zinc-500">{ws.slug}</p>
        </div>
        <div className="flex items-center gap-2">
          {isWsAdmin && (
            <Button size="sm" onPress={() => setAddOpen(true)}>
              <Plus size={14} /> Add member
            </Button>
          )}
          <Link to={`/w/${slug}/teams`}>
            <Button variant="secondary" size="sm">
              <Boxes size={14} /> Teams
            </Button>
          </Link>
        </div>
      </div>

      <WsNav slug={slug!} />

      <Card className="mb-6 px-5 py-4">
        <p className="text-[13px] text-zinc-500">
          Status: <span className="font-medium text-zinc-700 dark:text-zinc-300">{ws.status}</span>
          {' · '}Your role:{' '}
          <RoleChip role={isWsAdmin ? 'admin' : 'member'} />
        </p>
        <p className="mt-1 text-[12px] text-zinc-400 dark:text-zinc-500">
          Created {new Date(ws.created_at).toLocaleDateString()}
        </p>
      </Card>

      <h2 className="mb-3 flex items-center gap-2 text-[15px] font-semibold">
        <Users size={15} /> Members <span className="text-zinc-400">({members.length})</span>
      </h2>
      <Card className="divide-y divide-zinc-100 dark:divide-zinc-800">
        {members.map((m) => (
          <div key={m.user_id} className="flex items-center gap-3 px-5 py-3">
            <div className="grid h-8 w-8 shrink-0 place-items-center rounded-full bg-teal-500/10 text-[12.5px] font-semibold text-teal-700 dark:text-teal-300">
              {(m.display_name || m.email).slice(0, 1).toUpperCase()}
            </div>
            <div className="min-w-0 flex-1">
              <p className="truncate text-[13.5px] font-medium">{m.display_name || m.email}</p>
              <p className="truncate text-[12px] text-zinc-500">{m.email}</p>
            </div>
            {isWsAdmin ? (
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
            {isWsAdmin && m.user_id !== user.id && (
              <button
                aria-label="Remove member"
                className="rounded-lg p-1.5 text-zinc-400 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-950/40"
                onClick={() => { if (confirm(`Remove ${m.email} from this workspace?`)) remove.mutate(m.user_id) }}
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

      <Modal isOpen={addOpen} onClose={() => setAddOpen(false)} title="Add member">
        <ErrorBanner message={error} />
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
            The user must already have an account on this instance.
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
