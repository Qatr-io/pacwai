import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { Modal } from '../components/Modal'
import { ChevronRight, FolderKanban, Plus } from 'lucide-react'
import { Link, useNavigate, useParams } from 'react-router-dom'
import { api } from '../api'
import { useMe } from '../lib/hooks'
import { ErrorBanner, Field, RoleChip, Spinner } from '../components/ui'
import { WsNav } from '../components/WsNav'

export default function ProjectsPage() {
  const { slug } = useParams()
  const navigate = useNavigate()
  const { data: wsData } = useQuery({
    queryKey: ['workspace', slug],
    queryFn: () => api.workspaces.get(slug!),
  })
  const { data: teamsData } = useQuery({
    queryKey: ['ws-teams', slug],
    queryFn: () => api.workspaces.teams.list(slug!),
    enabled: !!slug,
  })
  const { data, isPending, error } = useQuery({
    queryKey: ['ws-projects', slug],
    queryFn: () => api.projects.list(slug!),
    enabled: !!slug,
  })
  const qc = useQueryClient()

  const [createOpen, setCreateOpen] = useState(false)
  const [teamId, setTeamId] = useState('')
  const [name, setName] = useState('')
  const [projSlug, setProjSlug] = useState('')
  const [err, setErr] = useState('')

  const canCreate = wsData?.role === 'admin'

  const create = useMutation({
    mutationFn: () =>
      api.projects.create(slug!, {
        team_id: teamId,
        name,
        slug: projSlug || name.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '') || 'project',
      }),
    onSuccess: (r) => {
      qc.invalidateQueries({ queryKey: ['ws-projects', slug] })
      setCreateOpen(false)
      setName('')
      setProjSlug('')
      navigate(`/w/${slug}/projects/${r.project.id}`)
    },
    onError: (e) => setErr(e instanceof Error ? e.message : 'Request failed'),
  })

  if (isPending) return <Spinner />
  if (error) return <ErrorBanner message={error.message} />

  const projects = data?.projects ?? []
  const teams = teamsData?.teams ?? []

  return (
    <div className="mx-auto max-w-4xl">
      <div className="mb-4 flex items-center justify-between">
        <div>
          <nav className="mb-1 flex items-center gap-1.5 text-[12px] text-zinc-500">
            <Link to="/" className="hover:text-teal-600">Workspaces</Link>
            <ChevronRight size={12} />
            <span>{wsData?.workspace.name}</span>
          </nav>
          <h1 className="font-heading text-xl font-bold tracking-tight">Projects</h1>
        </div>
        {canCreate && (
          <Button size="sm" onPress={() => setCreateOpen(true)}>
            <Plus size={14} /> New project
          </Button>
        )}
      </div>
      <WsNav slug={slug!} />

      <Card className="divide-y divide-zinc-100 dark:divide-zinc-800">
        {projects.map((pw) => (
          <Link key={pw.project.id} to={`/w/${slug}/projects/${pw.project.id}`} className="block">
            <div className="flex items-center gap-3 px-5 py-3.5 transition-colors hover:bg-zinc-50 dark:hover:bg-zinc-800/40">
              <div className="grid h-9 w-9 shrink-0 place-items-center rounded-lg bg-teal-500/10 text-teal-700 dark:text-teal-300">
                <FolderKanban size={16} />
              </div>
              <div className="min-w-0 flex-1">
                <p className="truncate text-[13.5px] font-medium">{pw.project.name}</p>
                <p className="font-mono text-[12px] text-zinc-500">
                  {pw.project.slug}
                  {pw.project.repo_url ? ` · ${pw.project.repo_url}` : ''}
                </p>
              </div>
              <span className="rounded-md bg-zinc-200/70 px-1.5 py-0.5 text-[11px] font-semibold text-zinc-600 dark:bg-zinc-800 dark:text-zinc-400">
                {pw.project.visibility}
              </span>
              <RoleChip role={pw.role} />
            </div>
          </Link>
        ))}
        {projects.length === 0 && (
          <p className="px-5 py-10 text-center text-sm text-zinc-500">
            No projects yet. Projects group the SDLC work (seeds) of a team.
          </p>
        )}
      </Card>

      <Modal isOpen={createOpen} onClose={() => setCreateOpen(false)} title="New project">
        <ErrorBanner message={err} />
        <div className="mt-4 space-y-4">
          <Field label="Team">
            <select className="pw-input" value={teamId} onChange={(e) => setTeamId(e.target.value)}>
              <option value="">Choose a team…</option>
              {teams.map((t) => (
                <option key={t.id} value={t.id}>{t.name}</option>
              ))}
            </select>
          </Field>
          <Field label="Name">
            <input className="pw-input" value={name} onChange={(e) => setName(e.target.value)} placeholder="Core API" />
          </Field>
          <Field label="Slug">
            <input className="pw-input" value={projSlug} onChange={(e) => setProjSlug(e.target.value)} placeholder="auto-generated from name" />
          </Field>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setCreateOpen(false)}>Cancel</Button>
            <Button
              size="sm"
              isPending={create.isPending}
              isDisabled={!teamId || !name.trim()}
              onPress={() => create.mutate()}
            >
              Create
            </Button>
          </div>
        </div>
      </Modal>
    </div>
  )
}
