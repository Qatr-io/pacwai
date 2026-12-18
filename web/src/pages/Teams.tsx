import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { Modal } from '../components/Modal'
import { Boxes, ChevronRight, Plus, Users } from 'lucide-react'
import { Link, useParams } from 'react-router-dom'
import { api } from '../api'
import { ErrorBanner, Field, Spinner } from '../components/ui'

export default function TeamsPage() {
  const { slug } = useParams()
  const qc = useQueryClient()

  const { data, isPending, error } = useQuery({
    queryKey: ['teams', slug],
    queryFn: () => api.workspaces.teams.list(slug!),
  })

  const [createOpen, setCreateOpen] = useState(false)
  const [name, setName] = useState('')
  const [slugField, setSlugField] = useState('')
  const [err, setErr] = useState('')

  const create = useMutation({
    mutationFn: () => api.workspaces.teams.create(slug!, { slug: slugField, name }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['teams', slug] })
      setCreateOpen(false)
      setName('')
      setSlugField('')
      setErr('')
    },
    onError: (e) => setErr(e instanceof Error ? e.message : 'Request failed'),
  })

  // Any workspace member may create a team; the creator becomes its admin.
  const canCreate = true

  if (isPending) return <Spinner />
  if (error) return <ErrorBanner message={error.message} />

  const teams = data!.teams ?? []

  return (
    <div className="mx-auto max-w-4xl">
      <div className="mb-6 flex items-center justify-between">
        <div>
          <nav className="mb-1 flex items-center gap-1.5 text-[12px] text-zinc-500">
            <Link to="/" className="hover:text-teal-600">Workspaces</Link>
            <ChevronRight size={12} />
            <Link to={`/w/${slug}`} className="hover:text-teal-600">Workspace</Link>
            <ChevronRight size={12} />
            <span>Teams</span>
          </nav>
          <h1 className="font-heading text-xl font-bold tracking-tight">Teams</h1>
          <p className="text-[13.5px] text-zinc-500">
            Human groupings inside the workspace. Projects (M1) attach to a team.
          </p>
        </div>
        {canCreate && (
          <Button size="sm" onPress={() => setCreateOpen(true)}>
            <Plus size={14} /> New team
          </Button>
        )}
      </div>

      <div className="grid gap-3 sm:grid-cols-2">
        {teams.map((t) => (
          <Link key={t.id} to={`/w/${slug}/teams/${t.id}`} className="group">
            <Card className="px-5 py-4 transition-colors group-hover:border-teal-500/50">
              <div className="flex items-center gap-3">
                <div className="grid h-9 w-9 place-items-center rounded-lg bg-lime-400/10 text-lime-700 dark:text-lime-300">
                  <Boxes size={16} />
                </div>
                <div className="min-w-0 flex-1">
                  <p className="truncate text-[14.5px] font-semibold">{t.name}</p>
                  <p className="truncate font-mono text-[12px] text-zinc-500">{t.slug}</p>
                </div>
                <span className="flex items-center gap-1.5 text-[12px] text-zinc-500">
                  <Users size={13} /> {t.member_count ?? 0}
                </span>
              </div>
            </Card>
          </Link>
        ))}
        {teams.length === 0 && (
          <div className="col-span-full rounded-2xl border border-dashed border-zinc-300 py-12 text-center text-sm text-zinc-500 dark:border-zinc-700">
            No team yet — teams group people; projects will attach to them in M1.
          </div>
        )}
      </div>

      <Modal isOpen={createOpen} onClose={() => setCreateOpen(false)} title="New team">
        <ErrorBanner message={err} />
        <div className="mt-4 space-y-4">
          <Field label="Name">
            <input className="pw-input" value={name} onChange={(e) => setName(e.target.value)} placeholder="Backend" />
          </Field>
          <Field label="Slug">
            <input
              className="pw-input font-mono"
              value={slugField}
              onChange={(e) => setSlugField(e.target.value.toLowerCase())}
              placeholder="backend"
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
