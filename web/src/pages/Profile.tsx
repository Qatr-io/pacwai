import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { Modal } from '../components/Modal'
import { BookOpen, Bot, Check, Copy, Cpu, KeyRound, Plus, Save, Trash2 } from 'lucide-react'
import { api, type Pat } from '../api'
import { useMe } from '../lib/hooks'
import { ErrorBanner, Field, Spinner } from '../components/ui'
import { PersonalCredentials } from '../components/PersonalCredentials'
import { ProvidersSection } from '../components/Providers'

function CopyButton({ text }: { text: string }) {
  const [copied, setCopied] = useState(false)
  return (
    <button
      aria-label="Copy"
      className="rounded-lg p-1.5 text-zinc-400 hover:bg-zinc-200/60 dark:hover:bg-zinc-800/60"
      onClick={() => {
        navigator.clipboard.writeText(text)
        setCopied(true)
        setTimeout(() => setCopied(false), 1500)
      }}
    >
      {copied ? <Check size={14} className="text-teal-600" /> : <Copy size={14} />}
    </button>
  )
}

export default function ProfilePage() {
  const { user } = useMe()
  const qc = useQueryClient()
  const { data, isPending, error } = useQuery({
    queryKey: ['pats'],
    queryFn: api.pats.list,
  })

  const [createOpen, setCreateOpen] = useState(false)
  const [name, setName] = useState('')
  const [days, setDays] = useState(90)
  const [err, setErr] = useState('')
  const [fresh, setFresh] = useState<Pat | null>(null)

  const create = useMutation({
    mutationFn: () => api.pats.create({ name, expires_in_days: days }),
    onSuccess: (p) => {
      qc.invalidateQueries({ queryKey: ['pats'] })
      setCreateOpen(false)
      setFresh(p)
      setName('')
      setDays(90)
      setErr('')
    },
    onError: (e) => setErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const del = useMutation({
    mutationFn: (id: string) => api.pats.delete(id),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['pats'] }),
  })

  const pats = data?.pats ?? []

  const [preferredAgent, setPreferredAgent] = useState(user.preferred_agent || 'opencode')
  const [preferenceErr, setPreferenceErr] = useState('')
  const [preferenceSaved, setPreferenceSaved] = useState(false)
  const savePreference = useMutation({
    mutationFn: () => api.account.patch({ preferred_agent: preferredAgent }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['me'] })
      setPreferenceErr('')
      setPreferenceSaved(true)
    },
    onError: (e) => {
      setPreferenceSaved(false)
      setPreferenceErr(e instanceof Error ? e.message : 'Request failed')
    },
  })

  // Personal domain: agents + skills (owner-only, visible to nobody else).
  const { data: pAgents } = useQuery({
    queryKey: ['personal-agents'],
    queryFn: () => api.agents.personalList(),
  })
  const { data: pSkills } = useQuery({
    queryKey: ['personal-skills'],
    queryFn: () => api.skills.personalList(),
  })

  // Personal AI providers: the local list is what this user owns, the
  // effective list also shows the instance providers inherited into it.
  const { data: pProviders } = useQuery({
    queryKey: ['model-providers', 'personal'],
    queryFn: () => api.providers.personalList(),
  })
  const { data: pProvidersEff } = useQuery({
    queryKey: ['model-providers-effective', 'personal'],
    queryFn: () => api.providers.personalEffective(),
  })
  const [provOpen, setProvOpen] = useState(false)

  const [agentOpen, setAgentOpen] = useState(false)
  const [aName, setAName] = useState('')
  const [aModel, setAModel] = useState('')
  const [aDesc, setADesc] = useState('')
  const [aPrompt, setAPrompt] = useState('')
  const [aErr, setAErr] = useState('')
  const createAgent = useMutation({
    mutationFn: () =>
      api.agents.personalCreate({
        name: aName,
        model: aModel,
        description: aDesc || undefined,
        system_prompt: aPrompt || undefined,
      }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['personal-agents'] })
      setAgentOpen(false)
      setAName('')
      setAModel('')
      setADesc('')
      setAPrompt('')
      setAErr('')
    },
    onError: (e) => setAErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const delAgent = useMutation({
    mutationFn: (id: string) => api.agents.delete(id),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['personal-agents'] }),
  })

  const [skillOpen, setSkillOpen] = useState(false)
  const [sName, setSName] = useState('')
  const [sSlug, setSSlug] = useState('')
  const [sDesc, setSDesc] = useState('')
  const [sBody, setSBody] = useState('')
  const [sErr, setSErr] = useState('')
  const createSkill = useMutation({
    mutationFn: () =>
      api.skills.personalCreate({
        name: sName,
        slug: sSlug || sName.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '') || 'skill',
        description: sDesc || undefined,
        body_md: sBody,
      }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['personal-skills'] })
      setSkillOpen(false)
      setSName('')
      setSSlug('')
      setSDesc('')
      setSBody('')
      setSErr('')
    },
    onError: (e) => setSErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const delSkill = useMutation({
    mutationFn: (id: string) => api.skills.delete(id),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['personal-skills'] }),
  })

  return (
    <div className="mx-auto max-w-3xl">
      <h1 className="font-heading text-xl font-bold tracking-tight">Profile & tokens</h1>
      <p className="mb-6 text-[13.5px] text-zinc-500">
        Personal access tokens (API/CLI). The personal domain follows you across workspaces —
        tokens never belong to a workspace.
      </p>

      <Card className="mb-6 px-5 py-4">
        <p className="text-[13.5px] font-medium">{user.display_name || user.email}</p>
        <p className="text-[12.5px] text-zinc-500">{user.email}</p>
        <p className="mt-1 text-[12px] text-zinc-400">
          instance role: <span className="font-medium">{user.org_role}</span>
        </p>
      </Card>

      <Card className="mb-6 px-5 py-4">
        <h2 className="flex items-center gap-2 text-[15px] font-semibold">
          <Bot size={15} /> Account settings
        </h2>
        <p className="mt-1 text-[12.5px] text-zinc-500">
          Choose the coding runtime used for your interactive sessions.
        </p>
        <div className="mt-4 max-w-sm">
          <Field label="Preferred agent">
            <select
              aria-label="Preferred agent"
              className="pw-input"
              value={preferredAgent}
              onChange={(e) => {
                setPreferredAgent(e.target.value)
                setPreferenceSaved(false)
              }}
            >
              <option value="opencode">OpenCode</option>
            </select>
          </Field>
        </div>
        <p className="mt-2 text-[12px] text-zinc-400">
          OpenCode is currently the only available runtime. The preference is sent when a session starts.
        </p>
        <ErrorBanner message={preferenceErr} />
        <div className="mt-3 flex items-center justify-end gap-3">
          {preferenceSaved && <span className="text-[12.5px] font-medium text-teal-600">Saved.</span>}
          <Button size="sm" isPending={savePreference.isPending} onPress={() => savePreference.mutate()}>
            <Save size={14} /> Save preference
          </Button>
        </div>
      </Card>

      <PersonalCredentials />

      <div className="mb-3 flex items-center justify-between">
        <h2 className="flex items-center gap-2 text-[15px] font-semibold">
          <KeyRound size={15} /> Personal access tokens
        </h2>
        <Button size="sm" onPress={() => setCreateOpen(true)}>
          <Plus size={14} /> New token
        </Button>
      </div>

      {isPending ? (
        <Spinner />
      ) : error ? (
        <ErrorBanner message={error.message} />
      ) : (
        <Card className="divide-y divide-zinc-100 dark:divide-zinc-800">
          {pats.map((p) => (
            <div key={p.id} className="flex items-center gap-3 px-5 py-3">
              <div className="min-w-0 flex-1">
                <p className="truncate text-[13.5px] font-medium">{p.name}</p>
                <p className="text-[12px] text-zinc-500">
                  created {new Date(p.created_at).toLocaleDateString()}
                  {p.expires_at ? ` · expires ${new Date(p.expires_at).toLocaleDateString()}` : ' · never expires'}
                </p>
              </div>
              <span className="font-mono text-[11.5px] text-zinc-400">pac_••••</span>
              <button
                aria-label="Revoke token"
                className="rounded-lg p-1.5 text-zinc-400 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-950/40"
                onClick={() => { if (confirm(`Revoke token "${p.name}"?`)) del.mutate(p.id) }}
              >
                <Trash2 size={14} />
              </button>
            </div>
          ))}
          {pats.length === 0 && (
            <p className="px-5 py-8 text-center text-sm text-zinc-500">
              No tokens yet. Use a token to call the API with a workspace header
              (<code className="font-mono">X-Pacwai-Workspace</code>).
            </p>
          )}
        </Card>
      )}

      <div className="mb-3 mt-8 flex items-center justify-between">
        <h2 className="flex items-center gap-2 text-[15px] font-semibold">
          <Bot size={15} /> Personal agents
        </h2>
        <Button size="sm" onPress={() => setAgentOpen(true)}>
          <Plus size={14} /> New agent
        </Button>
      </div>
      <Card className="mb-6 divide-y divide-zinc-100 dark:divide-zinc-800">
        {(pAgents?.agents ?? []).map((a) => (
          <div key={a.id} className="flex items-center gap-3 px-5 py-3">
            <div className="grid h-8 w-8 shrink-0 place-items-center rounded-lg bg-teal-500/10 text-teal-700 dark:text-teal-300">
              <Bot size={14} />
            </div>
            <div className="min-w-0 flex-1">
              <p className="truncate text-[13.5px] font-medium">
                {a.name}
                <span className="ml-2 font-mono text-[11.5px] text-zinc-400">{a.model}</span>
              </p>
              {a.description && <p className="truncate text-[12px] text-zinc-500">{a.description}</p>}
            </div>
            <button
              aria-label="Delete agent"
              className="rounded-lg p-1.5 text-zinc-400 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-950/40"
              onClick={() => { if (confirm(`Delete agent "${a.name}"?`)) delAgent.mutate(a.id) }}
            >
              <Trash2 size={14} />
            </button>
          </div>
        ))}
        {(pAgents?.agents ?? []).length === 0 && (
          <p className="px-5 py-8 text-center text-sm text-zinc-500">
            No personal agents yet. Personal agents are usable from any workspace you join.
          </p>
        )}
      </Card>

      <div className="mb-3 flex items-center justify-between">
        <h2 className="flex items-center gap-2 text-[15px] font-semibold">
          <BookOpen size={15} /> Personal skills
        </h2>
        <Button size="sm" onPress={() => setSkillOpen(true)}>
          <Plus size={14} /> New skill
        </Button>
      </div>
      <Card className="divide-y divide-zinc-100 dark:divide-zinc-800">
        {(pSkills?.skills ?? []).map((s) => (
          <div key={s.id} className="flex items-center gap-3 px-5 py-3">
            <div className="grid h-8 w-8 shrink-0 place-items-center rounded-lg bg-violet-500/10 text-violet-700 dark:text-violet-300">
              <BookOpen size={14} />
            </div>
            <div className="min-w-0 flex-1">
              <p className="truncate text-[13.5px] font-medium">
                {s.name}
                <span className="ml-2 font-mono text-[11.5px] text-zinc-400">{s.slug}</span>
              </p>
              {s.description && <p className="truncate text-[12px] text-zinc-500">{s.description}</p>}
            </div>
            <button
              aria-label="Delete skill"
              className="rounded-lg p-1.5 text-zinc-400 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-950/40"
              onClick={() => { if (confirm(`Delete skill "${s.name}"?`)) delSkill.mutate(s.id) }}
            >
              <Trash2 size={14} />
            </button>
          </div>
        ))}
        {(pSkills?.skills ?? []).length === 0 && (
          <p className="px-5 py-8 text-center text-sm text-zinc-500">
            No personal skills yet.
          </p>
        )}
      </Card>

      <h2 className="mb-3 mt-8 flex items-center justify-between text-[15px] font-semibold">
        <span className="flex items-center gap-2">
          <Cpu size={15} /> Personal AI providers{' '}
          <span className="text-zinc-400">({(pProvidersEff?.model_providers ?? []).length})</span>
        </span>
        <Button size="sm" onPress={() => setProvOpen(true)}>
          <Plus size={14} /> New provider
        </Button>
      </h2>
      <ProvidersSection
        providers={pProvidersEff?.model_providers ?? []}
        manageableIds={(pProviders?.model_providers ?? []).map((p) => p.id)}
        onCreate={(d) => api.providers.personalCreate(d)}
        createOpen={provOpen}
        setCreateOpen={setProvOpen}
        personalOverride={{}}
      />
      <p className="mt-2 text-[12px] text-zinc-400">
        Providers you own, usable from any workspace you join, plus the instance providers
        inherited into your personal context. Inherited definitions are read-only; “My key”
        sets a personal override. Keys are stored encrypted and never returned or displayed.
      </p>

      <Modal isOpen={createOpen} onClose={() => setCreateOpen(false)} title="New personal access token">
        <ErrorBanner message={err} />
        <div className="mt-4 space-y-4">
          <Field label="Name">
            <input className="pw-input" value={name} onChange={(e) => setName(e.target.value)} placeholder="ci-runner" />
          </Field>
          <Field label="Expiration">
            <select className="pw-input" value={days} onChange={(e) => setDays(Number(e.target.value))}>
              <option value={0}>Never</option>
              <option value={30}>30 days</option>
              <option value={90}>90 days</option>
              <option value={365}>1 year</option>
            </select>
          </Field>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setCreateOpen(false)}>Cancel</Button>
            <Button size="sm" isPending={create.isPending} onPress={() => create.mutate()}>
              Create
            </Button>
          </div>
        </div>
      </Modal>

      <Modal isOpen={agentOpen} onClose={() => setAgentOpen(false)} title="New personal agent">
        <ErrorBanner message={aErr} />
        <div className="mt-4 space-y-4">
          <Field label="Name">
            <input className="pw-input" value={aName} onChange={(e) => setAName(e.target.value)} placeholder="My reviewer" />
          </Field>
          <Field label="Model">
            <input className="pw-input" value={aModel} onChange={(e) => setAModel(e.target.value)} placeholder="claude-sonnet-4-5" />
          </Field>
          <Field label="Description">
            <input className="pw-input" value={aDesc} onChange={(e) => setADesc(e.target.value)} placeholder="Short description" />
          </Field>
          <Field label="System prompt">
            <textarea className="pw-input min-h-28" value={aPrompt} onChange={(e) => setAPrompt(e.target.value)} />
          </Field>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setAgentOpen(false)}>Cancel</Button>
            <Button size="sm" isPending={createAgent.isPending} isDisabled={!aName.trim() || !aModel.trim()} onPress={() => createAgent.mutate()}>
              Create
            </Button>
          </div>
        </div>
      </Modal>

      <Modal isOpen={skillOpen} onClose={() => setSkillOpen(false)} title="New personal skill">
        <ErrorBanner message={sErr} />
        <div className="mt-4 space-y-4">
          <Field label="Name">
            <input className="pw-input" value={sName} onChange={(e) => setSName(e.target.value)} placeholder="My code style" />
          </Field>
          <Field label="Slug">
            <input className="pw-input" value={sSlug} onChange={(e) => setSSlug(e.target.value)} placeholder="auto-generated from name" />
          </Field>
          <Field label="Description">
            <input className="pw-input" value={sDesc} onChange={(e) => setSDesc(e.target.value)} placeholder="What the agent should do with it" />
          </Field>
          <Field label="Body (markdown)">
            <textarea className="pw-input min-h-32 font-mono text-[12.5px]" value={sBody} onChange={(e) => setSBody(e.target.value)} />
          </Field>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setSkillOpen(false)}>Cancel</Button>
            <Button size="sm" isPending={createSkill.isPending} isDisabled={!sName.trim() || !sBody.trim()} onPress={() => createSkill.mutate()}>
              Create
            </Button>
          </div>
        </div>
      </Modal>

      <Modal isOpen={!!fresh} onClose={() => setFresh(null)} title="Token created">
        <p className="text-sm text-zinc-600 dark:text-zinc-400">
          Copy this token now — it will not be shown again.
        </p>
        <div className="mt-4 flex items-center gap-2">
          <code className="flex-1 truncate rounded-xl border border-zinc-200 bg-zinc-50 px-3 py-2.5 font-mono text-[12.5px] dark:border-zinc-700 dark:bg-zinc-950">
            {fresh?.token}
          </code>
          {fresh && <CopyButton text={fresh.token ?? ''} />}
        </div>
        <div className="mt-5 flex justify-end">
          <Button size="sm" onPress={() => setFresh(null)}>Done</Button>
        </div>
      </Modal>
    </div>
  )
}
