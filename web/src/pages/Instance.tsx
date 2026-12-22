import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { Modal } from '../components/Modal'
import { Boxes, Cpu, GitBranch, Plus, Shield, Users } from 'lucide-react'
import { api } from '../api'
import { useMe } from '../lib/hooks'
import { ErrorBanner, Field, Spinner } from '../components/ui'
import { PoliciesSection } from '../components/PolicyDefs'
import { ProvidersSection } from '../components/Providers'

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

  const [createUserOpen, setCreateUserOpen] = useState(false)
  const [createWsOpen, setCreateWsOpen] = useState(false)
  const [createDefOpen, setCreateDefOpen] = useState(false)
  const [createProvOpen, setCreateProvOpen] = useState(false)
  const [cu, setCu] = useState({ email: '', password: '', display_name: '', org_role: 'member' })
  const [cw, setCw] = useState({ name: '', slug: '' })
  const [err, setErr] = useState('')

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
