import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { Modal } from '../components/Modal'
import { Check, Copy, KeyRound, Plus, Trash2 } from 'lucide-react'
import { api, type Pat } from '../api'
import { useMe } from '../lib/hooks'
import { ErrorBanner, Field, Spinner } from '../components/ui'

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
