import { useEffect, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { Modal } from '../components/Modal'
import { ChevronRight, Cpu, FolderKanban, GitBranch, Monitor, Plus, Sprout, Trash2, Users } from 'lucide-react'
import { Link, useNavigate, useParams } from 'react-router-dom'
import { api, type Project } from '../api'
import { useMe } from '../lib/hooks'
import { ErrorBanner, Field, RoleChip, Spinner } from '../components/ui'
import { ProvidersSection } from '../components/Providers'

const STATUS_STYLE: Record<string, string> = {
  staged: 'bg-zinc-200/70 text-zinc-600 dark:bg-zinc-800 dark:text-zinc-400',
  queued: 'bg-amber-500/10 text-amber-700 dark:text-amber-300',
  running: 'bg-teal-500/10 text-teal-700 dark:text-teal-300',
  awaiting_approval: 'bg-violet-500/10 text-violet-700 dark:text-violet-300',
  failed: 'bg-red-500/10 text-red-700 dark:text-red-300',
  stopped: 'bg-zinc-200/70 text-zinc-600 dark:bg-zinc-800 dark:text-zinc-400',
  closed: 'bg-zinc-200/70 text-zinc-600 dark:bg-zinc-800 dark:text-zinc-400',
  merged: 'bg-emerald-500/10 text-emerald-700 dark:text-emerald-300',
  // Run statuses (S8 timeline) — the same chip renders seeds and runs.
  pending: 'bg-zinc-200/70 text-zinc-600 dark:bg-zinc-800 dark:text-zinc-400',
  preparing: 'bg-amber-500/10 text-amber-700 dark:text-amber-300',
  succeeded: 'bg-emerald-500/10 text-emerald-700 dark:text-emerald-300',
  timeout: 'bg-orange-500/10 text-orange-700 dark:text-orange-300',
}

function StatusChip({ status }: { status: string }) {
  return (
    <span className={`rounded-md px-1.5 py-0.5 text-[11px] font-semibold ${STATUS_STYLE[status] ?? STATUS_STYLE.staged}`}>
      {status}
    </span>
  )
}

export default function ProjectPage() {
  const { slug, id } = useParams()
  const navigate = useNavigate()
  const { user } = useMe()
  const qc = useQueryClient()

  const { data: projData, isPending, error } = useQuery({
    queryKey: ['project', id],
    queryFn: () => api.projects.get(id!),
    enabled: !!id,
  })
  const { data: membersData } = useQuery({
    queryKey: ['project-members', id],
    queryFn: () => api.projects.members.list(id!),
    enabled: !!id,
  })
  const { data: seedsData } = useQuery({
    queryKey: ['project-seeds', id],
    queryFn: () => api.seeds.list(id!),
    enabled: !!id,
  })
  const { data: wsData } = useQuery({
    queryKey: ['workspace', slug],
    queryFn: () => api.workspaces.get(slug!),
    enabled: !!slug,
  })
  const { data: defsData } = useQuery({
    queryKey: ['policy-defs', slug],
    queryFn: () => api.policyDefs.wsList(slug!),
    enabled: !!slug && (wsData?.role === 'admin' || user.org_role === 'admin'),
  })

  const [addOpen, setAddOpen] = useState(false)
  const [email, setEmail] = useState('')
  const [mRole, setMRole] = useState('developer')
  const [err, setErr] = useState('')

  const [seedOpen, setSeedOpen] = useState(false)
  const [sTitle, setSTitle] = useState('')
  const [sBody, setSBody] = useState('')
  const [sSpec, setSSpec] = useState('')
  const [sDefId, setSDefId] = useState('')
  const [seedErr, setSeedErr] = useState('')

  const [repoOpen, setRepoOpen] = useState(false)
  const [rProv, setRProv] = useState('')
  const [rURL, setRURL] = useState('')
  const [repoErr, setRepoErr] = useState('')
  const [createProvOpen, setCreateProvOpen] = useState(false)
  // never keep a modal open across a project switch (browser back/forward)
  useEffect(() => { setRepoOpen(false); setCreateProvOpen(false) }, [id])

  const role = projData?.role
  const isWsAdmin = wsData?.role === 'admin' || user.org_role === 'admin'
  const isMaintainer = role === 'maintainer' || isWsAdmin
  const isDeveloper = isMaintainer || role === 'developer'

  // Local project definitions (maintainer-gated on the server) plus the
  // effective view every member can read — inherited workspace/instance rows
  // are listed read-only.
  const { data: provsData } = useQuery({
    queryKey: ['model-providers', 'project', id],
    queryFn: () => api.providers.projectList(id!),
    enabled: !!id && isMaintainer,
  })
  const { data: provsEff } = useQuery({
    queryKey: ['model-providers-effective', 'project', id],
    queryFn: () => api.providers.projectEffective(id!),
    enabled: !!id,
  })

  const invalidate = () => {
    qc.invalidateQueries({ queryKey: ['project-members', id] })
  }
  const add = useMutation({
    mutationFn: () => api.projects.members.add(id!, { email, role: mRole }),
    onSuccess: () => { invalidate(); setAddOpen(false); setEmail(''); setMRole('developer'); setErr('') },
    onError: (e) => setErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const patchRole = useMutation({
    mutationFn: ({ userId, role }: { userId: string; role: string }) =>
      api.projects.members.patch(id!, userId, role),
    onSuccess: invalidate,
  })
  const remove = useMutation({
    mutationFn: (userId: string) => api.projects.members.remove(id!, userId),
    onSuccess: invalidate,
  })
  const delProject = useMutation({
    mutationFn: () => api.projects.delete(id!),
    onSuccess: () => navigate(`/w/${slug}/projects`),
  })
  const createSeed = useMutation({
    mutationFn: () =>
      api.seeds.create(id!, {
        title: sTitle,
        body_md: sBody || undefined,
        specification: sSpec || undefined,
        policy_definition_id: sDefId || undefined,
      }),
    onSuccess: (r) => {
      qc.invalidateQueries({ queryKey: ['project-seeds', id] })
      setSeedOpen(false)
      setSTitle('')
      setSBody('')
      setSSpec('')
      setSDefId('')
      setSeedErr('')
      navigate(`/w/${slug}/projects/${id}/seeds/${r.seed.id}`)
    },
    onError: (e) => setSeedErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const patchRepo = useMutation({
    mutationFn: () =>
      api.projects.patch(id!, {
        repo_url: rURL.trim(),
        repo_provider: rProv,
      }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['project', id] })
      setRepoOpen(false)
      setRepoErr('')
    },
    onError: (e) => setRepoErr(e instanceof Error ? e.message : 'Request failed'),
  })

  if (isPending) return <Spinner />
  if (error) return <ErrorBanner message={error.message} />

  const project: Project = projData!.project
  const members = membersData?.members ?? []
  const seeds = seedsData?.seeds ?? []

  const openRepo = () => {
    setRProv(project.repo_provider ?? '')
    setRURL(project.repo_url ?? '')
    setRepoErr('')
    setRepoOpen(true)
  }

  return (
    <div className="mx-auto max-w-4xl">
      <div className="mb-6 flex items-center justify-between">
        <div>
          <nav className="mb-1 flex items-center gap-1.5 text-[12px] text-zinc-500">
            <Link to="/" className="hover:text-teal-600">Workspaces</Link>
            <ChevronRight size={12} />
            <Link to={`/w/${slug}`} className="hover:text-teal-600">workspace</Link>
            <ChevronRight size={12} />
            <Link to={`/w/${slug}/projects`} className="hover:text-teal-600">Projects</Link>
            <ChevronRight size={12} />
            <span>{project.name}</span>
          </nav>
          <h1 className="flex items-center gap-2.5 font-heading text-xl font-bold tracking-tight">
            <FolderKanban size={19} className="text-teal-600 dark:text-teal-400" />
            {project.name}
          </h1>
          <p className="font-mono text-[12.5px] text-zinc-500">
            {project.slug} · {project.visibility}
          </p>
        </div>
        <div className="flex shrink-0 items-center gap-2">
          <Button size="sm" variant="secondary" onPress={() => navigate(`/w/${slug}/projects/${project.id}/sessions`)}>
            <Monitor size={14} /> Sessions
          </Button>
          {isMaintainer && (
            <button
              aria-label="Delete project"
              className="rounded-lg p-2 text-zinc-400 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-950/40"
              onClick={() => { if (confirm(`Delete project "${project.name}" and all its seeds?`)) delProject.mutate() }}
            >
              <Trash2 size={15} />
            </button>
          )}
        </div>
      </div>

      <h2 className="mb-3 flex items-center justify-between text-[15px] font-semibold">
        <span className="flex items-center gap-2">
          <GitBranch size={15} /> Repository
        </span>
        {isMaintainer && (
          <Button size="sm" variant="secondary" onPress={openRepo}>
            <GitBranch size={14} /> {project.repo_url ? 'Edit' : 'Link repository'}
          </Button>
        )}
      </h2>
      <Card className="mb-8">
        {project.repo_url ? (
          <div className="flex items-center gap-3 px-5 py-4">
            <div className="grid h-8 w-8 shrink-0 place-items-center rounded-lg bg-teal-500/10 text-teal-700 dark:text-teal-300">
              <GitBranch size={15} />
            </div>
            <div className="min-w-0 flex-1">
              {/^https?:\/\//i.test(project.repo_url) ? (
                <a href={project.repo_url} target="_blank" rel="noreferrer" className="block truncate text-[13.5px] font-medium hover:text-teal-600">
                  {project.repo_url}
                </a>
              ) : (
                <p className="truncate text-[13.5px] font-medium" title="Non-HTTP(S) URL — shown as text, not clickable">{project.repo_url}</p>
              )}
              <p className="text-[11px] uppercase tracking-wide text-zinc-400">{project.repo_provider ?? 'git'}</p>
            </div>
          </div>
        ) : (
          <p className="px-5 py-6 text-center text-sm text-zinc-500">
            No repository linked. Link a Gitea or GitHub repository — the runner (M2) will deliver branches and PRs there.
          </p>
        )}
      </Card>

      <h2 className="mb-3 flex items-center justify-between text-[15px] font-semibold">
        <span className="flex items-center gap-2">
          <Cpu size={15} /> AI providers{' '}
          <span className="text-zinc-400">({(provsEff?.model_providers ?? []).length})</span>
        </span>
        {isMaintainer && (
          <Button size="sm" variant="secondary" onPress={() => setCreateProvOpen(true)}>
            <Plus size={14} /> New provider
          </Button>
        )}
      </h2>
      <ProvidersSection
        providers={provsEff?.model_providers ?? []}
        manageableIds={(provsData?.model_providers ?? []).map((p) => p.id)}
        onCreate={(d) => api.providers.projectCreate(id!, d)}
        createOpen={createProvOpen}
        setCreateOpen={setCreateProvOpen}
        overrideScope="project"
        overrideOptions={{ ref: id }}
        canOverrideScope={isMaintainer}
        personalOverride={{ projectId: id }}
      />
      <p className="mb-8 mt-2 text-[12px] text-zinc-400">
        Project definitions plus everything inherited from the workspace and instance. Inherited
        definitions are read-only here; allowed scope or personal key overrides remain available.
        The effective default is the nearest scope that owns a default.
      </p>

      <h2 className="mb-3 flex items-center justify-between text-[15px] font-semibold">
        <span className="flex items-center gap-2">
          <Sprout size={15} /> Seeds <span className="text-zinc-400">({seeds.length})</span>
        </span>
        {isDeveloper && (
          <Button size="sm" variant="secondary" onPress={() => setSeedOpen(true)}>
            <Plus size={14} /> New seed
          </Button>
        )}
      </h2>
      <Card className="mb-8 divide-y divide-zinc-100 dark:divide-zinc-800">
        {seeds.map((s) => (
          <Link key={s.id} to={`/w/${slug}/projects/${project.id}/seeds/${s.id}`} className="block">
            <div className="flex items-center gap-3 px-5 py-3 transition-colors hover:bg-zinc-50 dark:hover:bg-zinc-800/40">
              <div className="min-w-0 flex-1">
                <p className="truncate text-[13.5px] font-medium">{s.title}</p>
                <p className="font-mono text-[11.5px] text-zinc-500">{s.id}</p>
              </div>
              {s.current_stage && (
                <span className="rounded-md bg-teal-500/10 px-1.5 py-0.5 text-[11px] font-semibold text-teal-700 dark:text-teal-300">
                  {s.current_stage}
                </span>
              )}
              <StatusChip status={s.status} />
            </div>
          </Link>
        ))}
        {seeds.length === 0 && (
          <p className="px-5 py-8 text-center text-sm text-zinc-500">
            No seeds yet. A seed is an SDLC work item flowing through the five stages.
          </p>
        )}
      </Card>

      <h2 className="mb-3 flex items-center justify-between text-[15px] font-semibold">
        <span className="flex items-center gap-2">
          <Users size={15} /> Members <span className="text-zinc-400">({members.length})</span>
        </span>
        {isMaintainer && (
          <Button size="sm" variant="secondary" onPress={() => setAddOpen(true)}>
            <Plus size={14} /> Add member
          </Button>
        )}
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
            {isMaintainer ? (
              <select
                className="rounded-lg border border-zinc-300 bg-white px-2 py-1 text-[12.5px] dark:border-zinc-700 dark:bg-zinc-900"
                value={m.role}
                onChange={(e) => patchRole.mutate({ userId: m.user_id, role: e.target.value })}
              >
                <option value="maintainer">maintainer</option>
                <option value="developer">developer</option>
                <option value="viewer">viewer</option>
              </select>
            ) : (
              <RoleChip role={m.role} />
            )}
            {isMaintainer && m.user_id !== user.id && (
              <button
                aria-label="Remove member"
                className="rounded-lg p-1.5 text-zinc-400 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-950/40"
                onClick={() => { if (confirm(`Remove ${m.email} from this project?`)) remove.mutate(m.user_id) }}
              >
                <Trash2 size={14} />
              </button>
            )}
          </div>
        ))}
        {members.length === 0 && (
          <p className="px-5 py-8 text-center text-sm text-zinc-500">No project members yet.</p>
        )}
      </Card>

      <Modal isOpen={addOpen} onClose={() => setAddOpen(false)} title="Add project member">
        <ErrorBanner message={err} />
        <div className="mt-4 space-y-4">
          <Field label="Email">
            <input className="pw-input" type="email" value={email} onChange={(e) => setEmail(e.target.value)} placeholder="teammate@company.com" />
          </Field>
          <Field label="Role">
            <select className="pw-input" value={mRole} onChange={(e) => setMRole(e.target.value)}>
              <option value="maintainer">maintainer</option>
              <option value="developer">developer</option>
              <option value="viewer">viewer</option>
            </select>
          </Field>
          <p className="text-[12px] text-zinc-400">The user must already be a member of the workspace.</p>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setAddOpen(false)}>Cancel</Button>
            <Button size="sm" isPending={add.isPending} onPress={() => add.mutate()}>Add</Button>
          </div>
        </div>
      </Modal>

      <Modal isOpen={seedOpen} onClose={() => setSeedOpen(false)} title="New seed">
        <ErrorBanner message={seedErr} />
        <div className="mt-4 space-y-4">
          <Field label="Title">
            <input className="pw-input" value={sTitle} onChange={(e) => setSTitle(e.target.value)} placeholder="Add caching layer" />
          </Field>
          <Field label="Description (markdown)">
            <textarea className="pw-input min-h-28" value={sBody} onChange={(e) => setSBody(e.target.value)} />
          </Field>
          <Field label="Specification (markdown)">
            <textarea className="pw-input min-h-24" value={sSpec} onChange={(e) => setSSpec(e.target.value)} />
          </Field>
          <Field label="Policy definition">
            <select className="pw-input" value={sDefId} onChange={(e) => setSDefId(e.target.value)}>
              <option value="">Workspace default</option>
              {(defsData?.policy_definitions ?? []).map((d) => (
                <option key={d.id} value={d.id}>
                  {d.name}
                  {d.workspace_id === null ? ' (instance)' : ''}
                </option>
              ))}
            </select>
          </Field>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setSeedOpen(false)}>Cancel</Button>
            <Button size="sm" isPending={createSeed.isPending} isDisabled={!sTitle.trim()} onPress={() => createSeed.mutate()}>
              Create
            </Button>
          </div>
        </div>
      </Modal>

      <Modal isOpen={repoOpen} onClose={() => setRepoOpen(false)} title="Repository">
        <ErrorBanner message={repoErr} />
        <div className="mt-4 space-y-4">
          <Field label="Provider">
            <select className="pw-input" value={rProv} onChange={(e) => setRProv(e.target.value)}>
              <option value="">— none —</option>
              <option value="gitea">Gitea</option>
              <option value="github">GitHub</option>
            </select>
          </Field>
          <Field label="Repository URL">
            <input className="pw-input" value={rURL} onChange={(e) => setRURL(e.target.value)} placeholder="https://gitea.corp/acme/web-app" />
          </Field>
          <p className="text-[12px] text-zinc-400">
            Reference only in M1 — access tokens are managed at the workspace level in M2.
            Clearing the URL unlinks the repository.
          </p>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setRepoOpen(false)}>Cancel</Button>
            <Button size="sm" isPending={patchRepo.isPending} onPress={() => patchRepo.mutate()}>
              {rURL.trim() ? 'Save' : 'Unlink'}
            </Button>
          </div>
        </div>
      </Modal>
    </div>
  )
}

// re-export for the seed page
export { StatusChip }
