import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { Modal } from '../components/Modal'
import { Boxes, Plus, Users } from 'lucide-react'
import { Link } from 'react-router-dom'
import { api } from '../api'
import { useMe } from '../lib/hooks'
import { ErrorBanner, Field, RoleChip, Spinner } from '../components/ui'

export default function OverviewPage() {
  const { user } = useMe()
  const { data, isPending, error } = useQuery({
    queryKey: ['workspaces-mine'],
    queryFn: api.workspaces.mine,
  })
  const [createOpen, setCreateOpen] = useState(false)
  const [slug, setSlug] = useState('')
  const [name, setName] = useState('')
  const [formErr, setFormErr] = useState('')
  const qc = useQueryClient()

  const create = useMutation({
    mutationFn: () => api.workspaces.create({ slug, name }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['workspaces-mine'] })
      qc.invalidateQueries({ queryKey: ['me'] })
      setCreateOpen(false)
      setSlug('')
      setName('')
      setFormErr('')
    },
    onError: (e) => setFormErr(e instanceof Error ? e.message : 'Request failed'),
  })

  const workspaces = data?.workspaces ?? []

  return (
    <div className="mx-auto max-w-4xl">
      <div className="mb-6 flex items-center justify-between">
        <div>
          <h1 className="font-heading text-xl font-bold tracking-tight">Workspaces</h1>
          <p className="text-[13.5px] text-zinc-500">
            Your tenants — each isolates teams, projects, agents and settings.
          </p>
        </div>
        {user.org_role === 'admin' && (
          <Button size="sm" onPress={() => setCreateOpen(true)}>
            <Plus size={14} /> New workspace
          </Button>
        )}
      </div>

      {isPending ? (
        <Spinner />
      ) : error ? (
        <ErrorBanner message={error.message} />
      ) : (
        <div className="grid gap-3 sm:grid-cols-2">
          {workspaces.map(({ workspace, role, team_count, member_count }) => (
            <Link key={workspace.id} to={`/w/${workspace.slug}`} className="group">
              <Card className="px-5 py-4 transition-colors group-hover:border-teal-500/50">
                <div className="flex items-center gap-3">
                  <div className="grid h-9 w-9 place-items-center rounded-lg bg-teal-500/10 text-teal-700 dark:text-teal-300">
                    <Boxes size={16} />
                  </div>
                  <div className="min-w-0 flex-1">
                    <p className="truncate text-[14.5px] font-semibold">{workspace.name}</p>
                    <p className="truncate font-mono text-[12px] text-zinc-500">{workspace.slug}</p>
                  </div>
                  <RoleChip role={role} />
                </div>
                <div className="mt-3 flex items-center gap-4 text-[12px] text-zinc-500">
                  <span className="flex items-center gap-1.5">
                    <Users size={13} /> {member_count} members
                  </span>
                  <span className="flex items-center gap-1.5">
                    <Boxes size={13} /> {team_count} teams
                  </span>
                </div>
              </Card>
            </Link>
          ))}
          {workspaces.length === 0 && (
            <div className="col-span-full rounded-2xl border border-dashed border-zinc-300 py-12 text-center text-sm text-zinc-500 dark:border-zinc-700">
              {user.org_role === 'admin'
                ? 'No workspace yet — create one to get started.'
                : 'No workspace yet — an instance admin has to create one and add you.'}
            </div>
          )}
        </div>
      )}

      <Modal isOpen={createOpen} onClose={() => setCreateOpen(false)} title="New workspace">
        <ErrorBanner message={formErr} />
        <div className="mt-4 space-y-4">
          <Field label="Name">
            <input className="pw-input" value={name} onChange={(e) => setName(e.target.value)} placeholder="Platform" />
          </Field>
          <Field label="Slug (url)">
            <input
              className="pw-input font-mono"
              value={slug}
              onChange={(e) => setSlug(e.target.value.toLowerCase())}
              placeholder="platform"
              pattern="^[a-z][a-z0-9-]{1,39}$"
            />
          </Field>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setCreateOpen(false)}>Cancel</Button>
            <Button size="sm" isPending={create.isPending} onPress={() => create.mutate()}>
              Create
            </Button>
          </div>
        </div>
      </Modal>
    </div>
  )
}
