import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { ChevronRight, Cpu, Plus, Save, Settings } from 'lucide-react'
import { Link, useParams } from 'react-router-dom'
import { api, type WorkspaceSettings } from '../api'
import { useMe } from '../lib/hooks'
import { ErrorBanner, Field, RoleChip, Spinner } from '../components/ui'
import { WsNav } from '../components/WsNav'
import { ProvidersSection } from '../components/Providers'
import { GitRepoRegistry } from '../components/GitRepositories'

export default function WsSettingsPage() {
  const { slug } = useParams()
  const { user } = useMe()
  const qc = useQueryClient()

  const { data, isPending, error } = useQuery({
    queryKey: ['workspace', slug],
    queryFn: () => api.workspaces.get(slug!),
    enabled: !!slug,
  })
  const { data: defsData } = useQuery({
    queryKey: ['policy-defs', slug],
    queryFn: () => api.policyDefs.wsList(slug!),
    enabled: !!slug && (data?.role === 'admin' || user.org_role === 'admin'),
  })
  const { data: provsData } = useQuery({
    queryKey: ['model-providers', slug],
    queryFn: () => api.providers.wsList(slug!),
    enabled: !!slug && (data?.role === 'admin' || user.org_role === 'admin'),
  })
  // Effective view: readable by every member and includes what the workspace
  // inherits from the instance. It drives the default picker and the list,
  // while the local list above decides which rows are administrable.
  const { data: provsEff } = useQuery({
    queryKey: ['model-providers-effective', slug],
    queryFn: () => api.providers.wsEffective(slug!),
    enabled: !!slug,
  })

  const [name, setName] = useState<string | null>(null)
  const [status, setStatus] = useState<string | null>(null)
  const [defId, setDefId] = useState<string | null>(null)
  const [provId, setProvId] = useState<string | null>(null)
  const [createProvOpen, setCreateProvOpen] = useState(false)
  const [err, setErr] = useState('')
  const [saved, setSaved] = useState(false)

  const isWsAdmin = data?.role === 'admin' || user.org_role === 'admin'

  const save = useMutation({
    mutationFn: async () => {
      const ws = data!.workspace
      const payload: { name?: string; status?: string; settings?: WorkspaceSettings } = {}
      const nextName = name ?? ws.name
      const nextStatus = status ?? ws.status
      if (nextName !== ws.name) payload.name = nextName
      if (nextStatus !== ws.status) payload.status = nextStatus
      const nextDef = defId ?? ws.settings?.default_policy_definition_id ?? ''
      const curDef = ws.settings?.default_policy_definition_id ?? ''
      if (nextDef !== curDef) {
        payload.settings = { default_policy_definition_id: nextDef }
      }
      // Default AI provider: promote/demote via the provider endpoint.
      const wsProviders = provsData?.model_providers ?? []
      const curProv = wsProviders.find((p) => p.is_default)?.id ?? ''
      const nextProv = provId ?? curProv
      if (nextProv !== curProv) {
        if (nextProv === '') {
          if (curProv) await api.providers.patch(curProv, { is_default: false })
        } else {
          await api.providers.patch(nextProv, { is_default: true })
        }
      }
      return api.workspaces.patch(slug!, payload)
    },
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['workspace', slug] })
      qc.invalidateQueries({ queryKey: ['model-providers', slug] })
      qc.invalidateQueries({ queryKey: ['model-providers-effective', slug] })
      setErr('')
      setSaved(true)
      setTimeout(() => setSaved(false), 1500)
      setName(null)
      setStatus(null)
      setDefId(null)
      setProvId(null)
    },
    onError: (e) => {
      setErr(e instanceof Error ? e.message : 'Request failed')
      setSaved(false)
      // The provider-default switch may have applied before the workspace
      // patch failed — resync so the selector never shows stale state.
      qc.invalidateQueries({ queryKey: ['model-providers', slug] })
      qc.invalidateQueries({ queryKey: ['model-providers-effective', slug] })
      qc.invalidateQueries({ queryKey: ['workspace', slug] })
    },
  })

  if (isPending) return <Spinner />
  if (error) return <ErrorBanner message={error.message} />

  const ws = data!.workspace
  const defs = defsData?.policy_definitions ?? []
  const localProviders = provsData?.model_providers ?? []
  const effProviders = provsEff?.model_providers ?? []
  // A workspace default can only be elected from this workspace or the
  // instance fallback. Personal definitions remain visible in the management
  // list, but are not workspace defaults.
  const defaultProviders = effProviders.filter(
    (p) => p.origin_scope === 'workspace' || p.origin_scope === 'instance',
  )

  return (
    <div className="mx-auto max-w-4xl">
      <div className="mb-4 flex items-center justify-between">
        <div>
          <nav className="mb-1 flex items-center gap-1.5 text-[12px] text-zinc-500">
            <Link to="/" className="hover:text-teal-600">Workspaces</Link>
            <ChevronRight size={12} />
            <span>{ws.name}</span>
          </nav>
          <h1 className="flex items-center gap-2 font-heading text-xl font-bold tracking-tight">
            <Settings size={18} className="text-teal-600 dark:text-teal-400" /> Settings
          </h1>
        </div>
        <div className="text-[12.5px] text-zinc-500">
          Your role: <RoleChip role={data!.role} />
        </div>
      </div>
      <WsNav slug={slug!} />

      <ErrorBanner message={err} />

      <Card className="mb-6 space-y-4 px-5 py-4">
        <div>
          <p className="mb-1.5 text-[12px] font-semibold uppercase tracking-wider text-zinc-400">General</p>
          <div className="grid grid-cols-2 gap-4">
            <Field label="Name">
              <input
                className="pw-input"
                value={name ?? ws.name}
                onChange={(e) => setName(e.target.value)}
                disabled={!isWsAdmin}
              />
            </Field>
            <Field label="Status">
              <select
                className="pw-input"
                value={status ?? ws.status}
                onChange={(e) => setStatus(e.target.value)}
                disabled={!isWsAdmin}
              >
                <option value="active">active</option>
                <option value="suspended">suspended</option>
                <option value="archived">archived</option>
              </select>
            </Field>
          </div>
          <p className="mt-1 font-mono text-[11.5px] text-zinc-400">
            /{ws.slug} · created {new Date(ws.created_at).toLocaleDateString()}
          </p>
        </div>

        <div className="border-t border-zinc-100 pt-4 dark:border-zinc-800">
          <p className="mb-1.5 text-[12px] font-semibold uppercase tracking-wider text-zinc-400">Default policy</p>
          <Field label="Default policy definition">
            <select
              className="pw-input"
              value={defId ?? ws.settings?.default_policy_definition_id ?? ''}
              onChange={(e) => setDefId(e.target.value)}
              disabled={!isWsAdmin || defs.length === 0}
            >
              <option value="">No default</option>
              {defs.map((d) => (
                <option key={d.id} value={d.id}>
                  {d.name} ({d.workspace_id ? 'workspace' : 'instance'})
                </option>
              ))}
            </select>
          </Field>
          <p className="mt-1.5 text-[12px] text-zinc-400">
            New seeds that do not pick a definition explicitly use this one.
            {defs.length === 0 && ' Create a policy definition first.'}
          </p>
        </div>

        <div className="border-t border-zinc-100 pt-4 dark:border-zinc-800">
          <p className="mb-1.5 text-[12px] font-semibold uppercase tracking-wider text-zinc-400">AI provider</p>
          <Field label="Default model provider">
            <select
              className="pw-input"
              value={provId ?? localProviders.find((p) => p.is_default)?.id ?? ''}
              onChange={(e) => setProvId(e.target.value)}
              disabled={!isWsAdmin}
            >
              <option value="">Instance default</option>
              {defaultProviders.map((p) => (
                <option
                  key={p.id}
                  value={p.id}
                  disabled={p.inherited || !localProviders.some((local) => local.id === p.id)}
                >
                  {p.name}
                  {p.inherited ? ' (inherited)' : ''}
                </option>
              ))}
            </select>
          </Field>
          <p className="mt-1.5 text-[12px] text-zinc-400">
            Stage runs use this workspace provider; “Instance default” falls back to the
            instance-level provider (Instance admin → AI providers). Inherited providers cannot be
            elected here — only definitions this workspace owns can.
          </p>
        </div>

        {isWsAdmin && (
          <div className="flex items-center justify-end gap-2 border-t border-zinc-100 pt-4 dark:border-zinc-800">
            {saved && <span className="text-[12.5px] font-medium text-teal-600">Saved.</span>}
            <Button
              size="sm"
              isPending={save.isPending}
              onPress={() => save.mutate()}
            >
              <Save size={14} /> Save
            </Button>
          </div>
        )}
      </Card>

      <h2 className="mb-3 mt-8 flex items-center justify-between text-[15px] font-semibold">
        <span className="flex items-center gap-2">
          <Cpu size={15} /> AI providers <span className="text-zinc-400">({effProviders.length})</span>
        </span>
        {isWsAdmin && (
          <Button size="sm" variant="secondary" onPress={() => setCreateProvOpen(true)}>
            <Plus size={14} /> New provider
          </Button>
        )}
      </h2>
      <ProvidersSection
        providers={effProviders}
        manageableIds={localProviders.map((p) => p.id)}
        onCreate={(d) => api.providers.wsCreate(slug!, d)}
        createOpen={createProvOpen}
        setCreateOpen={setCreateProvOpen}
        overrideScope="workspace"
        overrideOptions={{ ref: slug }}
        canOverrideScope={isWsAdmin}
        personalOverride={{ workspace: slug }}
      />
      <p className="mt-2 text-[12px] text-zinc-400">
        Definitions owned by this workspace, plus everything it inherits from the instance.
        Inherited definitions are read-only here — edit them at the scope that owns them; key
        overrides are separate. Keys are stored encrypted and never returned or displayed.
      </p>

      {/* Git repositories are workspace-admin-only: the section (and its
          admin-gated list endpoint) stays hidden from other roles. */}
      {isWsAdmin && <GitRepoRegistry slug={slug!} />}
    </div>
  )
}
