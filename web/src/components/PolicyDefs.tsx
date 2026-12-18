import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { Modal } from './Modal'
import { ChevronDown, ChevronRight, GitBranch, Trash2 } from 'lucide-react'
import { api, type Agent, type BundleStage, type Policy, type PolicyDefinition } from '../api'
import { ErrorBanner, Field } from './ui'

const STAGES = ['ideate', 'plan', 'execute', 'review', 'merge']

function boolOpts(current?: boolean | null) {
  const v = current ?? null
  return [
    { value: '', label: 'default' },
    { value: 'true', label: 'enabled' },
    { value: 'false', label: 'disabled' },
  ].map((o) => ({ ...o, selected: o.value === String(v) || (o.value === '' && v === null) }))
}

function StageRuleForm({
  defId,
  stage,
  rule,
  agents,
  onSaved,
  onDeleted,
  canManage,
}: {
  defId: string
  stage: string
  rule: Policy | null
  agents: Agent[]
  onSaved: () => void
  onDeleted: () => void
  canManage: boolean
}) {
  const [agent, setAgent] = useState(rule?.agent_id ?? '')
  const [enabled, setEnabled] = useState<string>(String(rule?.enabled ?? ''))
  const [reqApproval, setReqApproval] = useState(rule?.requires_approval ?? false)
  const [minApprovers, setMinApprovers] = useState(rule?.min_approvers != null ? String(rule.min_approvers) : '')
  const [minRole, setMinRole] = useState(rule?.min_approver_role ?? '')
  const [autoApprove, setAutoApprove] = useState(rule?.allow_auto_approve ?? false)
  const [selfApproval, setSelfApproval] = useState(rule?.allow_self_approval ?? false)
  const [maxAttempts, setMaxAttempts] = useState(rule?.max_attempts != null ? String(rule.max_attempts) : '')
  const [timeout, setTimeoutMin] = useState(rule?.timeout_minutes != null ? String(rule.timeout_minutes) : '')
  const [err, setErr] = useState('')

  const save = useMutation({
    mutationFn: () => {
      const payload: Record<string, unknown> = {
        requires_approval: reqApproval,
        allow_auto_approve: autoApprove,
        allow_self_approval: selfApproval,
      }
      if (agent) payload.agent_id = agent
      if (enabled !== '') payload.enabled = enabled === 'true'
      if (minApprovers !== '') payload.min_approvers = Number(minApprovers)
      if (minRole !== '') payload.min_approver_role = minRole
      if (maxAttempts !== '') payload.max_attempts = Number(maxAttempts)
      if (timeout !== '') payload.timeout_minutes = Number(timeout)
      return api.policyDefs.stages.bundlePut(defId, stage, payload)
    },
    onSuccess: () => {
      onSaved()
      setErr('')
    },
    onError: (e) => setErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const delRule = useMutation({
    mutationFn: () => api.policyDefs.stages.bundleDelete(defId, stage),
    onSuccess: onDeleted,
  })

  return (
    <div>
      <ErrorBanner message={err} />
      <div className="mt-4 space-y-4">
        <Field label="Agent">
          <select className="pw-input" value={agent} onChange={(e) => setAgent(e.target.value)}>
            <option value="">{rule?.agent_id ? 'unchanged' : 'none'}</option>
            {agents.map((a) => (
              <option key={a.id} value={a.id}>{a.name}</option>
            ))}
          </select>
        </Field>
        <Field label="Enabled">
          <select className="pw-input" value={enabled} onChange={(e) => setEnabled(e.target.value)} disabled={stage === 'execute' && enabled === 'false'}>
            {boolOpts(rule?.enabled).map((o) => (
              <option key={o.value} value={o.value} disabled={stage === 'execute' && o.value === 'false'}>
                {o.label}
              </option>
            ))}
          </select>
          {stage === 'execute' && (
            <p className="mt-1 text-[11.5px] text-zinc-400">The execute stage cannot be disabled.</p>
          )}
        </Field>
        <div className="grid grid-cols-2 gap-4">
          <Field label="Min approvers">
            <input className="pw-input" type="number" min={0} value={minApprovers} onChange={(e) => setMinApprovers(e.target.value)} placeholder="default" />
          </Field>
          <Field label="Min approver role">
            <select className="pw-input" value={minRole} onChange={(e) => setMinRole(e.target.value)}>
              <option value="">{rule?.min_approver_role ? 'unchanged' : 'any'}</option>
              <option value="maintainer">maintainer</option>
              <option value="developer">developer</option>
            </select>
          </Field>
          <Field label="Max attempts">
            <input className="pw-input" type="number" min={1} value={maxAttempts} onChange={(e) => setMaxAttempts(e.target.value)} placeholder="default" />
          </Field>
          <Field label="Timeout (min)">
            <input className="pw-input" type="number" min={1} value={timeout} onChange={(e) => setTimeoutMin(e.target.value)} placeholder="default" />
          </Field>
        </div>
        <div className="space-y-2">
          {([
            ['requires approval', reqApproval, setReqApproval],
            ['allow auto approve', autoApprove, setAutoApprove],
            ['allow self approval', selfApproval, setSelfApproval],
          ] as [string, boolean, (v: boolean) => void][]).map(([label, val, set]) => (
            <label key={label} className="flex cursor-pointer items-center gap-2.5 text-[13px]">
              <input type="checkbox" className="h-4 w-4 accent-teal-600" checked={val} onChange={(e) => set(e.target.checked)} />
              {label}
            </label>
          ))}
        </div>
        <div className="flex items-center justify-between pt-1">
          {canManage && rule ? (
            <button
              className="rounded-lg px-2 py-1.5 text-[12px] font-medium text-red-500 hover:bg-red-50 dark:hover:bg-red-950/40"
              onClick={() => {
                if (confirm('Remove this stage rule?')) delRule.mutate()
              }}
            >
              <Trash2 size={12} className="mr-1 inline" /> Remove rule
            </button>
          ) : (
            <span />
          )}
          <div className="flex gap-2">
            <Button variant="secondary" size="sm" onPress={onDeleted}>Cancel</Button>
            <Button size="sm" isPending={save.isPending} onPress={() => save.mutate()}>
              Save
            </Button>
          </div>
        </div>
      </div>
    </div>
  )
}

export function PoliciesSection({
  defs,
  agents,
  onCreate,
  createOpen,
  setCreateOpen,
}: {
  defs: PolicyDefinition[]
  agents: Agent[]
  onCreate: (data: { name: string; slug: string; is_default?: boolean }) => Promise<{ policy_definition?: PolicyDefinition }>
  createOpen: boolean
  setCreateOpen: (open: boolean) => void
}) {
  const qc = useQueryClient()
  const [openDefs, setOpenDefs] = useState<Set<string>>(new Set())
  const [editing, setEditing] = useState<{ defId: string; stage: string } | null>(null)
  const [editRule, setEditRule] = useState<Policy | null>(null)

  const invalidate = () => {
    qc.invalidateQueries({ queryKey: ['policy-defs'] })
    qc.invalidateQueries({ queryKey: ['def-stages'] })
    qc.invalidateQueries({ queryKey: ['ws-settings'] })
  }

  const [name, setName] = useState('')
  const [projSlug, setProjSlug] = useState('')
  const [isDefault, setIsDefault] = useState(false)
  const [err, setErr] = useState('')

  const create = useMutation({
    mutationFn: () => onCreate({ name, slug: projSlug || name.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '') || 'policy', is_default: isDefault || undefined }),
    onSuccess: () => {
      setCreateOpen(false)
      setName('')
      setProjSlug('')
      setIsDefault(false)
      setErr('')
      invalidate()
    },
    onError: (e) => setErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const setDefault = useMutation({
    mutationFn: (id: string) => api.policyDefs.patch(id, { is_default: true }),
    onSuccess: invalidate,
  })
  const delDef = useMutation({
    mutationFn: (id: string) => api.policyDefs.delete(id),
    onSuccess: invalidate,
  })

  const toggle = (id: string) => {
    setOpenDefs((prev) => {
      const next = new Set(prev)
      if (next.has(id)) next.delete(id)
      else next.add(id)
      return next
    })
  }

  return (
    <>
      <Card className="divide-y divide-zinc-100 dark:divide-zinc-800">
        {defs.map((d) => (
          <div key={d.id} className="px-5 py-3.5">
            <div className="flex items-center gap-3">
              <button
                aria-label="Toggle stage rules"
                className="rounded-lg p-1 text-zinc-400 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                onClick={() => toggle(d.id)}
              >
                {openDefs.has(d.id) ? <ChevronDown size={14} /> : <ChevronRight size={14} />}
              </button>
              <div className="grid h-9 w-9 shrink-0 place-items-center rounded-lg bg-amber-500/10 text-amber-700 dark:text-amber-300">
                <GitBranch size={16} />
              </div>
              <div className="min-w-0 flex-1">
                <p className="truncate text-[13.5px] font-medium">
                  {d.name}
                  <span className="ml-2 font-mono text-[11.5px] text-zinc-400">{d.slug}</span>
                </p>
              </div>
              {d.is_default && (
                <span className="rounded-md bg-teal-500/10 px-1.5 py-0.5 text-[11px] font-semibold text-teal-700 dark:text-teal-300">
                  default
                </span>
              )}
              {!d.is_default && (
                <button
                  className="rounded-lg px-2 py-1.5 text-[12px] font-medium text-zinc-500 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                  onClick={() => setDefault.mutate(d.id)}
                >
                  Set default
                </button>
              )}
              <button
                aria-label="Delete definition"
                className="rounded-lg p-1.5 text-zinc-400 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-950/40"
                onClick={() => {
                  if (confirm(`Delete definition "${d.name}" and its rules?`)) delDef.mutate(d.id)
                }}
              >
                <Trash2 size={14} />
              </button>
            </div>
            {openDefs.has(d.id) && <DefStages defId={d.id} agents={agents} onEdit={(stage, rule) => { setEditing({ defId: d.id, stage }); setEditRule(rule) }} />}
          </div>
        ))}
        {defs.length === 0 && (
          <p className="px-5 py-10 text-center text-sm text-zinc-500">
            No policy definitions yet.
          </p>
        )}
      </Card>

      <Modal isOpen={createOpen} onClose={() => setCreateOpen(false)} title="New policy definition">
        <ErrorBanner message={err} />
        <div className="mt-4 space-y-4">
          <Field label="Name">
            <input className="pw-input" value={name} onChange={(e) => setName(e.target.value)} placeholder="Standard" />
          </Field>
          <Field label="Slug">
            <input className="pw-input" value={projSlug} onChange={(e) => setProjSlug(e.target.value)} placeholder="auto-generated from name" />
          </Field>
          <label className="flex cursor-pointer items-center gap-2.5 text-[13px]">
            <input type="checkbox" className="h-4 w-4 accent-teal-600" checked={isDefault} onChange={(e) => setIsDefault(e.target.checked)} />
            Make it the default for new seeds
          </label>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setCreateOpen(false)}>Cancel</Button>
            <Button size="sm" isPending={create.isPending} isDisabled={!name.trim()} onPress={() => create.mutate()}>
              Create
            </Button>
          </div>
        </div>
      </Modal>

      <Modal isOpen={!!editing} onClose={() => setEditing(null)} title={editing ? `Stage rule · ${editing.stage}` : ''}>
        {editing && (
          <StageRuleForm
            key={`${editing.defId}:${editing.stage}`}
            defId={editing.defId}
            stage={editing.stage}
            rule={editRule}
            agents={agents}
            canManage
            onSaved={() => {
              setEditing(null)
              invalidate()
            }}
            onDeleted={() => {
              setEditing(null)
              invalidate()
            }}
          />
        )}
      </Modal>
    </>
  )
}

function DefStages({ defId, agents, onEdit }: {
  defId: string
  agents: Agent[]
  onEdit: (stage: string, rule: Policy | null) => void
}) {
  const { data, isPending } = useQuery({
    queryKey: ['def-stages', defId],
    queryFn: () => api.policyDefs.stages.list(defId),
  })
  const stages: BundleStage[] = data?.stages ?? []

  if (isPending) return <p className="mt-3 pl-12 text-[12px] text-zinc-400">Loading stage rules…</p>
  return (
    <div className="mt-3 ml-12 overflow-hidden rounded-lg border border-zinc-200 dark:border-zinc-800">
      {STAGES.map((stage, i) => {
        const bs = stages.find((s) => s.stage === stage)
        const rule = bs?.rule ?? null
        return (
          <div
            key={stage}
            className={`flex items-center gap-3 px-3.5 py-2 ${i > 0 ? 'border-t border-zinc-100 dark:border-zinc-800' : ''} bg-zinc-50/50 dark:bg-zinc-900/40`}
          >
            <span className="w-20 text-[12.5px] font-semibold text-zinc-600 dark:text-zinc-300">{stage}</span>
            <span className="min-w-0 flex-1 truncate text-[12px] text-zinc-500">
              {rule
                ? [
                    rule.agent_id && `agent ${rule.agent_id}`,
                    rule.enabled === false && 'disabled',
                    rule.requires_approval === true && `approval${rule.min_approvers ? ` ×${rule.min_approvers}` : ''}${rule.min_approver_role ? ` (${rule.min_approver_role}+)` : ''}`,
                    rule.max_attempts != null && `max ${rule.max_attempts} attempts`,
                    rule.timeout_minutes != null && `${rule.timeout_minutes} min`,
                  ]
                    .filter(Boolean)
                    .join(' · ') || 'rule set'
                : 'no rule (stage defaults)'}
            </span>
            <button
              className="rounded-lg px-2 py-1 text-[12px] font-medium text-zinc-500 hover:bg-zinc-200/60 dark:hover:bg-zinc-800"
              onClick={() => onEdit(stage, rule)}
            >
              {rule ? 'Edit' : 'Add rule'}
            </button>
          </div>
        )
      })}
    </div>
  )
}
