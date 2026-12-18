import { useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { Modal } from './Modal'
import { Check, Copy, Cpu, Trash2 } from 'lucide-react'
import { api, type ModelProvider } from '../api'
import { ErrorBanner, Field } from './ui'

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

export function ProvidersSection({
  providers,
  onCreate,
  createOpen,
  setCreateOpen,
}: {
  providers: ModelProvider[]
  onCreate: (data: { name: string; slug: string; base_url: string; api_key: string; is_default?: boolean }) => Promise<{ model_provider?: ModelProvider; api_key?: string }>
  createOpen: boolean
  setCreateOpen: (open: boolean) => void
}) {
  const [name, setName] = useState('')
  const [slug, setSlug] = useState('')
  const [baseUrl, setBaseUrl] = useState('')
  const [apiKey, setApiKey] = useState('')
  const [isDefault, setIsDefault] = useState(false)
  const [err, setErr] = useState('')
  const [freshKey, setFreshKey] = useState<string | null>(null)
  const [editing, setEditing] = useState<ModelProvider | null>(null)
  const qc = useQueryClient()

  // Pages list providers under ['model-providers', scope]; the prefix
  // invalidation covers both the instance and the workspace list.
  const invalidate = () => {
    qc.invalidateQueries({ queryKey: ['model-providers'] })
  }

  const create = useMutation({
    mutationFn: () =>
      onCreate({
        name,
        slug: slug || name.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '') || 'provider',
        base_url: baseUrl,
        api_key: apiKey,
        is_default: isDefault || undefined,
      }),
    onSuccess: (res) => {
      setCreateOpen(false)
      setName('')
      setSlug('')
      setBaseUrl('')
      setApiKey('')
      setIsDefault(false)
      setErr('')
      setFreshKey(res.api_key ?? null)
      invalidate()
    },
    onError: (e) => setErr(e instanceof Error ? e.message : 'Request failed'),
  })

  const setDefault = useMutation({
    mutationFn: (id: string) => api.providers.patch(id, { is_default: true }),
    onSuccess: invalidate,
  })
  const del = useMutation({
    mutationFn: (id: string) => api.providers.delete(id),
    onSuccess: invalidate,
  })

  // Edit: name/base_url, optional key rotation (shown once, like create).
  const [eName, setEName] = useState('')
  const [eBaseUrl, setEBaseUrl] = useState('')
  const [eKey, setEKey] = useState('')
  const [eErr, setEErr] = useState('')
  const save = useMutation({
    mutationFn: () => {
      if (!editing) throw new Error('no provider selected')
      const payload: { name?: string; base_url?: string; api_key?: string } = {}
      if (eName !== editing.name) payload.name = eName
      if (eBaseUrl !== editing.base_url) payload.base_url = eBaseUrl
      if (eKey) payload.api_key = eKey
      return api.providers.patch(editing.id, payload)
    },
    onSuccess: (res) => {
      setEditing(null)
      setEKey('')
      setEErr('')
      if (res.api_key) setFreshKey(res.api_key)
      invalidate()
    },
    onError: (e) => setEErr(e instanceof Error ? e.message : 'Request failed'),
  })

  return (
    <>
      <Card className="divide-y divide-zinc-100 dark:divide-zinc-800">
        {providers.map((p) => (
          <div key={p.id} className="flex items-center gap-3 px-5 py-3.5">
            <div className="grid h-9 w-9 shrink-0 place-items-center rounded-lg bg-sky-500/10 text-sky-700 dark:text-sky-300">
              <Cpu size={16} />
            </div>
            <div className="min-w-0 flex-1">
              <p className="truncate text-[13.5px] font-medium">
                {p.name}
                <span className="ml-2 font-mono text-[11.5px] text-zinc-400">{p.slug}</span>
              </p>
              <p className="truncate font-mono text-[12px] text-zinc-500">{p.base_url}</p>
            </div>
            {p.is_default && (
              <span className="rounded-md bg-teal-500/10 px-1.5 py-0.5 text-[11px] font-semibold text-teal-700 dark:text-teal-300">
                default
              </span>
            )}
            {!p.is_default && (
              <button
                className="rounded-lg px-2 py-1.5 text-[12px] font-medium text-zinc-500 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                onClick={() => setDefault.mutate(p.id)}
              >
                Set default
              </button>
            )}
            <button
              className="rounded-lg px-2 py-1.5 text-[12px] font-medium text-zinc-500 hover:bg-zinc-100 dark:hover:bg-zinc-800"
              onClick={() => {
                setEditing(p)
                setEName(p.name)
                setEBaseUrl(p.base_url)
                setEKey('')
                setEErr('')
              }}
            >
              Edit
            </button>
            <button
              aria-label="Delete provider"
              className="rounded-lg p-1.5 text-zinc-400 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-950/40"
              onClick={() => {
                if (confirm(`Delete provider "${p.name}"?`)) del.mutate(p.id)
              }}
            >
              <Trash2 size={14} />
            </button>
          </div>
        ))}
        {providers.length === 0 && (
          <p className="px-5 py-10 text-center text-sm text-zinc-500">
            No model providers yet.
          </p>
        )}
      </Card>

      <Modal isOpen={createOpen} onClose={() => setCreateOpen(false)} title="New model provider">
        <ErrorBanner message={err} />
        <div className="mt-4 space-y-4">
          <Field label="Name">
            <input className="pw-input" value={name} onChange={(e) => setName(e.target.value)} placeholder="Main gateway" />
          </Field>
          <Field label="Slug">
            <input
              className="pw-input"
              value={slug}
              onChange={(e) => setSlug(e.target.value)}
              placeholder="auto-generated from name"
            />
          </Field>
          <Field label="Base URL">
            <input
              className="pw-input font-mono"
              value={baseUrl}
              onChange={(e) => setBaseUrl(e.target.value)}
              placeholder="https://gateway.example.com/v1"
            />
          </Field>
          <Field label="API key">
            <input
              className="pw-input font-mono"
              type="password"
              value={apiKey}
              onChange={(e) => setApiKey(e.target.value)}
              placeholder="stored encrypted, shown once"
            />
          </Field>
          <label className="flex cursor-pointer items-center gap-2.5 text-[13px]">
            <input type="checkbox" className="h-4 w-4 accent-teal-600" checked={isDefault} onChange={(e) => setIsDefault(e.target.checked)} />
            Make it the default for this scope
          </label>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setCreateOpen(false)}>Cancel</Button>
            <Button
              size="sm"
              isPending={create.isPending}
              isDisabled={!name.trim() || !baseUrl.trim() || !apiKey}
              onPress={() => create.mutate()}
            >
              Create
            </Button>
          </div>
        </div>
      </Modal>

      <Modal isOpen={!!freshKey} onClose={() => setFreshKey(null)} title="API key — copy it now">
        <p className="mt-3 text-[13px] text-zinc-500">
          This is the only time the key is shown. It is stored encrypted and never returned again —
          losing it means rotating the key via edit.
        </p>
        <div className="mt-3 flex items-center gap-2 rounded-xl border border-zinc-200 bg-zinc-50 px-3 py-2.5 dark:border-zinc-800 dark:bg-zinc-900/60">
          <code className="min-w-0 flex-1 truncate font-mono text-[12.5px]">{freshKey}</code>
          {freshKey && <CopyButton text={freshKey} />}
        </div>
        <div className="mt-4 flex justify-end">
          <Button size="sm" onPress={() => setFreshKey(null)}>Done</Button>
        </div>
      </Modal>

      <Modal isOpen={!!editing} onClose={() => setEditing(null)} title={editing ? `Edit ${editing.name}` : ''}>
        <ErrorBanner message={eErr} />
        <div className="mt-4 space-y-4">
          <Field label="Name">
            <input className="pw-input" value={eName} onChange={(e) => setEName(e.target.value)} />
          </Field>
          <Field label="Base URL">
            <input className="pw-input font-mono" value={eBaseUrl} onChange={(e) => setEBaseUrl(e.target.value)} />
          </Field>
          <Field label="New API key">
            <input
              className="pw-input font-mono"
              type="password"
              value={eKey}
              onChange={(e) => setEKey(e.target.value)}
              placeholder="leave empty to keep the current key"
            />
          </Field>
          <p className="text-[12px] text-zinc-400">
            Rotating the key shows the new value once — copy it before closing. The slug is
            immutable.
          </p>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setEditing(null)}>Cancel</Button>
            <Button
              size="sm"
              isPending={save.isPending}
              isDisabled={!eName.trim() || !eBaseUrl.trim()}
              onPress={() => save.mutate()}
            >
              Save
            </Button>
          </div>
        </div>
      </Modal>
    </>
  )
}