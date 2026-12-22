import { useEffect, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { Modal } from '../components/Modal'
import { Boxes, Cpu, Database, GitBranch, Globe, Plus, Shield, Trash2, Users } from 'lucide-react'
import { api } from '../api'
import { useMe } from '../lib/hooks'
import { ErrorBanner, Field, Spinner } from '../components/ui'
import { PoliciesSection } from '../components/PolicyDefs'
import { ProvidersSection } from '../components/Providers'

// Conservative Kubernetes quantity reader for client-side guard rails only
// (positive bound, min <= max). Suffixes outside this table and anything
// unparseable return null: the server's resource.Quantity validation stays
// authoritative and its errors surface in the storage card's banner.
const QUANTITY_SUFFIXES: Record<string, number> = {
  '': 1,
  k: 1e3, K: 1e3, M: 1e6, G: 1e9, T: 1e12, P: 1e15, E: 1e18,
  Ki: 1024, Mi: 1024 ** 2, Gi: 1024 ** 3, Ti: 1024 ** 4, Pi: 1024 ** 5, Ei: 1024 ** 6,
}

function readQuantity(value: string): number | null {
  const match = /^(\d+(?:\.\d+)?|\.\d+)([a-zA-Z]*)$/.exec(value)
  if (!match) return null
  if (!Object.prototype.hasOwnProperty.call(QUANTITY_SUFFIXES, match[2])) return null
  const result = Number.parseFloat(match[1]) * QUANTITY_SUFFIXES[match[2]]
  return Number.isFinite(result) ? result : null
}

export default function InstancePage() {
  const { user } = useMe()
  const qc = useQueryClient()

  const { data: usersData, isPending, error: usersErr } = useQuery({
    queryKey: ['instance-users'],
    queryFn: api.instance.users,
  })
  const { data: wssData } = useQuery({
    queryKey: ['instance-workspaces'],
    queryFn: api.workspaces.instanceList,
  })
  const { data: iDefs } = useQuery({
    queryKey: ['policy-defs', 'instance'],
    queryFn: () => api.instance.policyDefs.list(),
  })
  const { data: iProviders } = useQuery({
    // 'instance-scope' (not 'instance') so a workspace literally named
    // "instance" cannot collide with this page's query key.
    queryKey: ['model-providers', 'instance-scope'],
    queryFn: () => api.instance.providers.list(),
  })
  const storageSettings = useQuery({
    queryKey: ['instance-settings', 'session-storage'],
    queryFn: () => api.instance.sessionStorage.get(),
  })
  const cloneSettings = useQuery({
    queryKey: ['instance-settings', 'git-clone'],
    queryFn: () => api.instance.gitClone.get(),
  })

  const [createUserOpen, setCreateUserOpen] = useState(false)
  const [createWsOpen, setCreateWsOpen] = useState(false)
  const [createDefOpen, setCreateDefOpen] = useState(false)
  const [createProvOpen, setCreateProvOpen] = useState(false)
  const [cu, setCu] = useState({ email: '', password: '', display_name: '', org_role: 'member' })
  const [cw, setCw] = useState({ name: '', slug: '' })
  const [err, setErr] = useState('')
  // Settings editors mirror the persisted setting until the admin edits it;
  // hosts stays null until the first load lands so the card never renders an
  // unpersisted "empty allowlist" as if it were the current state. The
  // storage editor starts in the initial disabled/null shape (unchecked,
  // empty bounds) and syncs from the GET once it lands.
  const [storageEnabled, setStorageEnabled] = useState(false)
  const [minStorage, setMinStorage] = useState('')
  const [maxStorage, setMaxStorage] = useState('')
  const [storageErr, setStorageErr] = useState('')
  const [hosts, setHosts] = useState<string[] | null>(null)
  const [newHost, setNewHost] = useState('')
  const [cloneErr, setCloneErr] = useState('')

  useEffect(() => {
    if (storageSettings.data) {
      setStorageEnabled(storageSettings.data.enabled)
      setMinStorage(storageSettings.data.min_storage_size ?? '')
      setMaxStorage(storageSettings.data.max_storage_size ?? '')
    }
  }, [storageSettings.data])
  useEffect(() => {
    if (cloneSettings.data) setHosts(cloneSettings.data.allowed_hosts)
  }, [cloneSettings.data])

  const invalidate = () => {
    qc.invalidateQueries({ queryKey: ['instance-users'] })
    qc.invalidateQueries({ queryKey: ['instance-workspaces'] })
    qc.invalidateQueries({ queryKey: ['policy-defs', 'instance'] })
    qc.invalidateQueries({ queryKey: ['me'] })
  }

  const createUser = useMutation({
    mutationFn: () => api.instance.createUser(cu),
    onSuccess: () => { invalidate(); setCreateUserOpen(false); setCu({ email: '', password: '', display_name: '', org_role: 'member' }); setErr('') },
    onError: (e) => setErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const patchUser = useMutation({
    mutationFn: ({ id, data }: { id: string; data: { org_role?: string; status?: string } }) =>
      api.instance.patchUser(id, data),
    onSuccess: invalidate,
  })
  const createWs = useMutation({
    mutationFn: () => api.workspaces.create(cw),
    onSuccess: () => { invalidate(); setCreateWsOpen(false); setCw({ name: '', slug: '' }); setErr('') },
    onError: (e) => setErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const saveStorage = useMutation({
    mutationFn: () => {
      if (!storageEnabled) {
        // Disabling is the atomic replacement to the disabled shape: the
        // server requires both bounds null. It never resizes or removes
        // existing PVCs — it only refuses new persistent starts until
        // re-enabled with explicit bounds.
        return api.instance.sessionStorage.put({
          enabled: false,
          min_storage_size: null,
          max_storage_size: null,
        })
      }
      const min = minStorage.trim()
      const max = maxStorage.trim()
      if (!min || !max) {
        throw new Error('Minimum and maximum volume sizes are required while persistence is enabled')
      }
      const minValue = readQuantity(min)
      const maxValue = readQuantity(max)
      if (minValue !== null && minValue <= 0) {
        throw new Error('Minimum volume size must be a positive quantity')
      }
      if (maxValue !== null && maxValue <= 0) {
        throw new Error('Maximum volume size must be a positive quantity')
      }
      // Ordering is only checked when both bounds parse safely; anything
      // else is left to the server (min_storage_size <= max_storage_size).
      if (minValue !== null && maxValue !== null && minValue > maxValue) {
        throw new Error('Minimum volume size must be less than or equal to the maximum')
      }
      return api.instance.sessionStorage.put({ enabled: true, min_storage_size: min, max_storage_size: max })
    },
    onSuccess: (data) => {
      setStorageErr('')
      setStorageEnabled(data.enabled)
      setMinStorage(data.min_storage_size ?? '')
      setMaxStorage(data.max_storage_size ?? '')
      qc.invalidateQueries({ queryKey: ['instance-settings', 'session-storage'] })
    },
    onError: (e) => setStorageErr(e instanceof Error ? e.message : 'Request failed'),
  })
  // An empty hosts list is a valid atomic replacement: it flips the clone
  // path back to fail-closed until a host is approved again.
  const saveHosts = useMutation({
    mutationFn: () => api.instance.gitClone.put({ allowed_hosts: hosts ?? [] }),
    onSuccess: (data) => {
      setCloneErr('')
      setHosts(data.allowed_hosts)
      qc.invalidateQueries({ queryKey: ['instance-settings', 'git-clone'] })
    },
    onError: (e) => setCloneErr(e instanceof Error ? e.message : 'Request failed'),
  })

  const addHost = () => {
    const host = newHost.trim()
    if (!host) return
    setHosts((prev) => [...(prev ?? []), host])
    setNewHost('')
  }

  if (user.org_role !== 'admin') {
    return <ErrorBanner message="Instance admin role required." />
  }

  const users = usersData?.users ?? []
  const workspaces = wssData?.workspaces ?? []

  return (
    <div className="mx-auto max-w-4xl">
      <div className="mb-6 flex items-center justify-between">
        <div>
          <h1 className="font-heading text-xl font-bold tracking-tight">Instance admin</h1>
          <p className="text-[13.5px] text-zinc-500">
            Accounts and workspaces for this pacwai instance.
          </p>
        </div>
        <div className="flex gap-2">
          <Button variant="secondary" size="sm" onPress={() => setCreateWsOpen(true)}>
            <Boxes size={14} /> New workspace
          </Button>
          <Button size="sm" onPress={() => setCreateUserOpen(true)}>
            <Plus size={14} /> New user
          </Button>
        </div>
      </div>

      <h2 className="mb-3 flex items-center gap-2 text-[15px] font-semibold">
        <Users size={15} /> Users <span className="text-zinc-400">({users.length})</span>
      </h2>
      {isPending ? (
        <Spinner />
      ) : usersErr ? (
        <ErrorBanner message={usersErr.message} />
      ) : (
        <Card className="mb-8 divide-y divide-zinc-100 dark:divide-zinc-800">
          {users.map((u) => (
            <div key={u.id} className="flex items-center gap-3 px-5 py-3">
              <div className="grid h-8 w-8 shrink-0 place-items-center rounded-full bg-teal-500/10 text-[12.5px] font-semibold text-teal-700 dark:text-teal-300">
                {(u.display_name || u.email).slice(0, 1).toUpperCase()}
              </div>
              <div className="min-w-0 flex-1">
                <p className="truncate text-[13.5px] font-medium">{u.display_name || u.email}</p>
                <p className="truncate text-[12px] text-zinc-500">{u.email}</p>
              </div>
              {u.status === 'suspended' && (
                <span className="rounded-md bg-red-500/10 px-1.5 py-0.5 text-[11px] font-semibold text-red-600 dark:text-red-400">
                  suspended
                </span>
              )}
              <select
                className="rounded-lg border border-zinc-300 bg-white px-2 py-1 text-[12.5px] dark:border-zinc-700 dark:bg-zinc-900"
                value={u.org_role}
                disabled={u.id === user.id}
                onChange={(e) => patchUser.mutate({ id: u.id, data: { org_role: e.target.value } })}
              >
                <option value="member">member</option>
                <option value="admin">admin</option>
              </select>
              {u.id !== user.id && (
                <button
                  aria-label="Toggle suspend"
                  className="rounded-lg p-1.5 text-zinc-400 hover:bg-zinc-200/60 dark:hover:bg-zinc-800/60"
                  onClick={() =>
                    patchUser.mutate({
                      id: u.id,
                      data: { status: u.status === 'active' ? 'suspended' : 'active' },
                    })
                  }
                >
                  <Shield size={14} />
                </button>
              )}
            </div>
          ))}
        </Card>
      )}

      <h2 className="mb-3 flex items-center gap-2 text-[15px] font-semibold">
        <Boxes size={15} /> Workspaces <span className="text-zinc-400">({workspaces.length})</span>
      </h2>
      <Card className="divide-y divide-zinc-100 dark:divide-zinc-800">
        {workspaces.map((w) => (
          <div key={w.id} className="flex items-center gap-3 px-5 py-3">
            <div className="grid h-8 w-8 shrink-0 place-items-center rounded-lg bg-teal-500/10 text-teal-700 dark:text-teal-300">
              <Boxes size={14} />
            </div>
            <div className="min-w-0 flex-1">
              <p className="truncate text-[13.5px] font-medium">{w.name}</p>
              <p className="truncate font-mono text-[12px] text-zinc-500">{w.slug}</p>
            </div>
            <span className="rounded-md bg-zinc-200/70 px-1.5 py-0.5 text-[11px] font-semibold text-zinc-600 dark:bg-zinc-800 dark:text-zinc-400">
              {w.status}
            </span>
          </div>
        ))}
        {workspaces.length === 0 && (
          <p className="px-5 py-8 text-center text-sm text-zinc-500">No workspaces yet.</p>
        )}
      </Card>

      <h2 className="mb-3 mt-8 flex items-center gap-2 text-[15px] font-semibold">
        <Database size={15} /> Session persistent storage
      </h2>
      {storageSettings.error ? (
        <ErrorBanner message={storageSettings.error.message} />
      ) : storageSettings.isPending ? (
        <Spinner />
      ) : (
        <Card className="px-5 py-4">
          <div className="space-y-3">
            <ErrorBanner message={storageErr} />
            <label className="flex cursor-pointer items-start gap-2.5 text-[13px]">
              <input
                type="checkbox"
                className="mt-0.5 h-4 w-4 shrink-0 accent-teal-600"
                checked={storageEnabled}
                onChange={(e) => setStorageEnabled(e.target.checked)}
              />
              <span>
                <span className="font-medium">Enable persistent session storage</span>
                <span className="block text-[12px] text-zinc-500">
                  Allow sessions to keep their workspace on a dedicated volume. While
                  disabled, starting a persistent session is refused; existing volumes
                  are never resized or removed.
                </span>
              </span>
            </label>
            {storageEnabled ? (
              <>
                <Field label="Minimum volume size">
                  <input
                    aria-label="Minimum persistent volume size"
                    className="pw-input font-mono"
                    value={minStorage}
                    onChange={(e) => setMinStorage(e.target.value)}
                    placeholder="1Gi"
                  />
                </Field>
                <Field label="Maximum volume size">
                  <input
                    aria-label="Maximum persistent volume size"
                    className="pw-input font-mono"
                    value={maxStorage}
                    onChange={(e) => setMaxStorage(e.target.value)}
                    placeholder="50Gi"
                  />
                </Field>
                <p className="text-[12px] text-zinc-400">
                  Kubernetes quantities bounding new persistent session volumes. New
                  sessions without an explicit size use the minimum; explicit sizes must
                  stay within the range, and existing volumes can only grow.
                </p>
              </>
            ) : (
              <p className="rounded-xl border border-dashed border-zinc-300 px-3.5 py-3 text-[12.5px] text-zinc-500 dark:border-zinc-700">
                Persistence is off — enable it and set an explicit size range to let
                sessions request persistent volumes.
              </p>
            )}
            <div className="flex justify-end">
              <Button
                size="sm"
                isPending={saveStorage.isPending}
                isDisabled={storageEnabled && (!minStorage.trim() || !maxStorage.trim())}
                onPress={() => saveStorage.mutate()}
              >
                Save
              </Button>
            </div>
          </div>
        </Card>
      )}

      <h2 className="mb-3 mt-8 flex items-center gap-2 text-[15px] font-semibold">
        <Globe size={15} /> Git clone host allowlist
      </h2>
      {cloneSettings.error ? (
        <ErrorBanner message={cloneSettings.error.message} />
      ) : cloneSettings.isPending || hosts === null ? (
        <Spinner />
      ) : (
        <Card className="px-5 py-4">
          <div className="space-y-3">
            <ErrorBanner message={cloneErr} />
            {hosts.length === 0 ? (
              <p className="rounded-xl border border-dashed border-zinc-300 px-3.5 py-3 text-[12.5px] text-zinc-500 dark:border-zinc-700">
                No hosts allowed yet — clones using your personal Git token fail closed
                until an admin approves a host.
              </p>
            ) : (
              <ul className="divide-y divide-zinc-100 rounded-xl border border-zinc-200 dark:divide-zinc-800 dark:border-zinc-700">
                {hosts.map((host, i) => (
                  <li key={`${host}-${i}`} className="flex items-center gap-2.5 px-3 py-2">
                    <Globe size={13} className="shrink-0 text-zinc-400" />
                    <span className="min-w-0 flex-1 truncate font-mono text-[12.5px]">{host}</span>
                    <button
                      aria-label={`Remove ${host} from the allowlist`}
                      className="rounded-lg p-1.5 text-zinc-400 hover:bg-zinc-200/60 hover:text-red-600 dark:hover:bg-zinc-800/60"
                      onClick={() => setHosts(hosts.filter((_, j) => j !== i))}
                    >
                      <Trash2 size={13} />
                    </button>
                  </li>
                ))}
              </ul>
            )}
            <div className="flex gap-2">
              <input
                aria-label="New allowed host"
                className="pw-input font-mono"
                value={newHost}
                onChange={(e) => setNewHost(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter') {
                    e.preventDefault()
                    addHost()
                  }
                }}
                placeholder="git.example.com or git.example.com:8443"
              />
              <Button size="sm" variant="secondary" isDisabled={!newHost.trim()} onPress={addHost}>
                <Plus size={13} /> Add
              </Button>
            </div>
            <p className="text-[12px] text-zinc-400">
              Exact canonical HTTPS hosts only ("host" or "host:port") — no wildcards, no URLs.
              Saving replaces the whole allowlist atomically; an empty list blocks every
              token-bearing clone.
            </p>
            <div className="flex justify-end">
              <Button size="sm" isPending={saveHosts.isPending} onPress={() => saveHosts.mutate()}>
                Save allowlist
              </Button>
            </div>
          </div>
        </Card>
      )}

      <h2 className="mb-3 mt-8 flex items-center justify-between text-[15px] font-semibold">
        <span className="flex items-center gap-2">
          <GitBranch size={15} /> Instance policy definitions
        </span>
        <Button size="sm" variant="secondary" onPress={() => setCreateDefOpen(true)}>
          <Plus size={14} /> New definition
        </Button>
      </h2>
      <PoliciesSection
        defs={iDefs?.policy_definitions ?? []}
        agents={[]}
        onCreate={(d) => api.instance.policyDefs.create(d)}
        createOpen={createDefOpen}
        setCreateOpen={setCreateDefOpen}
      />
      <p className="mt-2 text-[12px] text-zinc-400">
        Instance definitions are visible from every workspace. Per-stage agent bindings
        use workspace agents — edit them from a workspace if needed.
      </p>

      <h2 className="mb-3 mt-8 flex items-center justify-between text-[15px] font-semibold">
        <span className="flex items-center gap-2">
          <Cpu size={15} /> AI providers
        </span>
        <Button size="sm" variant="secondary" onPress={() => setCreateProvOpen(true)}>
          <Plus size={14} /> New provider
        </Button>
      </h2>
      <ProvidersSection
        providers={iProviders?.model_providers ?? []}
        onCreate={(d) => api.instance.providers.create(d)}
        createOpen={createProvOpen}
        setCreateOpen={setCreateProvOpen}
        overrideScope="instance"
        canOverrideScope
        personalOverride={{}}
      />
      <p className="mt-2 text-[12px] text-zinc-400">
        Instance-level AI gateway endpoints. Stage runs use the workspace default before
        the instance default; interactive sessions resolve the nearest effective default
        across instance, workspace, project and user scopes. Scope and personal key
        overrides are available here; API keys are stored encrypted and never displayed.
      </p>

      <Modal isOpen={createUserOpen} onClose={() => setCreateUserOpen(false)} title="Create user">
        <ErrorBanner message={err} />
        <div className="mt-4 space-y-4">
          <Field label="Email">
            <input className="pw-input" type="email" value={cu.email} onChange={(e) => setCu({ ...cu, email: e.target.value })} />
          </Field>
          <Field label="Password">
            <input className="pw-input" type="password" value={cu.password} onChange={(e) => setCu({ ...cu, password: e.target.value })} minLength={8} />
          </Field>
          <Field label="Display name">
            <input className="pw-input" value={cu.display_name} onChange={(e) => setCu({ ...cu, display_name: e.target.value })} />
          </Field>
          <Field label="Instance role">
            <select className="pw-input" value={cu.org_role} onChange={(e) => setCu({ ...cu, org_role: e.target.value })}>
              <option value="member">member</option>
              <option value="admin">admin</option>
            </select>
          </Field>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setCreateUserOpen(false)}>Cancel</Button>
            <Button size="sm" isPending={createUser.isPending} onPress={() => createUser.mutate()}>
              Create
            </Button>
          </div>
        </div>
      </Modal>

      <Modal isOpen={createWsOpen} onClose={() => setCreateWsOpen(false)} title="New workspace">
        <ErrorBanner message={err} />
        <div className="mt-4 space-y-4">
          <Field label="Name">
            <input className="pw-input" value={cw.name} onChange={(e) => setCw({ ...cw, name: e.target.value })} />
          </Field>
          <Field label="Slug (url)">
            <input
              className="pw-input font-mono"
              value={cw.slug}
              onChange={(e) => setCw({ ...cw, slug: e.target.value.toLowerCase() })}
              pattern="^[a-z][a-z0-9-]{1,39}$"
            />
          </Field>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setCreateWsOpen(false)}>Cancel</Button>
            <Button size="sm" isPending={createWs.isPending} onPress={() => createWs.mutate()}>
              Create
            </Button>
          </div>
        </div>
      </Modal>
    </div>
  )
}
