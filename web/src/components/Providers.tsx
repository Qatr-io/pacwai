import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { Modal } from './Modal'
import { Check, Copy, Cpu, KeyRound, Trash2 } from 'lucide-react'
import {
  api,
  type EffectiveModelProvider,
  type ModelProvider,
  type ProviderInput,
  type ProviderKeyOverrideInput,
  type ProviderOverrideOptions,
  type ProviderScope,
  type ProviderType,
} from '../api'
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

/**
 * One rendered row: either a scope-local definition (the instance page, where
 * every row is administrable) or the sanitized effective view (pages that also
 * surface inherited providers). Neither shape ever carries key material — only
 * the `api_key_set` flag — so a list can be rendered freely.
 */
export type ProviderRow = ModelProvider | EffectiveModelProvider

/** Preset id meaning "the caller supplies name/slug/base_url/provider_type". */
const CUSTOM_PRESET_ID = 'custom'

const PROVIDER_TYPES: ProviderType[] = ['anthropic', 'openai', 'openai_compatible', 'other']

const slugify = (value: string) =>
  value.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '')

/** Effective rows carry the sanitized origin metadata; local rows do not. */
function effectiveMeta(row: ProviderRow): EffectiveModelProvider | null {
  return 'origin_scope' in row ? row : null
}

const PROVIDER_SCOPE_RANK: Record<ProviderScope, number> = {
  instance: 0,
  workspace: 1,
  project: 2,
  user: 3,
}

/** A scoped override cannot be less specific than its provider definition. */
function canUseScopeOverride(scope: ProviderScope, row: ProviderRow): boolean {
  const meta = effectiveMeta(row)
  if (!meta) return true
  // User definitions are owned by their owner; workspace/project admins must
  // not redirect their credentials through a shared scope override.
  return meta.origin_scope !== 'user' && PROVIDER_SCOPE_RANK[meta.origin_scope] <= PROVIDER_SCOPE_RANK[scope]
}

function MetaChip({
  children,
  tone = 'zinc',
}: {
  children: React.ReactNode
  tone?: 'zinc' | 'sky' | 'teal'
}) {
  const toneClass =
    tone === 'sky'
      ? 'bg-sky-500/10 text-sky-700 dark:text-sky-300'
      : tone === 'teal'
        ? 'bg-teal-500/10 text-teal-700 dark:text-teal-300'
        : 'bg-zinc-200/70 text-zinc-600 dark:bg-zinc-800 dark:text-zinc-400'
  return (
    <span className={`rounded-md px-1.5 py-0.5 text-[11px] font-semibold ${toneClass}`}>
      {children}
    </span>
  )
}

export function ProvidersSection({
  providers,
  manageableIds,
  onCreate,
  createOpen,
  setCreateOpen,
  overrideScope,
  overrideOptions,
  canOverrideScope = false,
  personalOverride,
}: {
  providers: ProviderRow[]
  /**
   * IDs the actor may edit/delete in this scope. Rows outside the list render
   * read-only, which is how the workspace/project/profile pages show an
   * effective list without offering actions on inherited definitions. Omit it
   * to allow every row (the instance page, where all rows are local).
   */
  manageableIds?: string[]
  onCreate: (data: ProviderInput) => Promise<{ model_provider?: ModelProvider; api_key?: string }>
  createOpen: boolean
  setCreateOpen: (open: boolean) => void
  /** Optional local-scope key override (instance/workspace/project). */
  overrideScope?: ProviderScope
  overrideOptions?: ProviderOverrideOptions
  /** Whether the actor may administer overrideScope, independently of row edits. */
  canOverrideScope?: boolean
  /** Enables a personal (/me) override, optionally anchored to a context. */
  personalOverride?: ProviderOverrideOptions
}) {
  const qc = useQueryClient()

  // Public catalog: the canonical name/slug/base_url/provider_type for the
  // known presets, plus the "custom" mode entry. Keyless by construction.
  const { data: presetData, isError: presetsError } = useQuery({
    queryKey: ['model-provider-presets'],
    queryFn: api.providers.presets.list,
  })
  const presets = presetData?.presets ?? []

  const [preset, setPreset] = useState('')
  const [name, setName] = useState('')
  const [slug, setSlug] = useState('')
  const [baseUrl, setBaseUrl] = useState('')
  const [providerType, setProviderType] = useState<ProviderType>('openai_compatible')
  const [apiKey, setApiKey] = useState('')
  const [isDefault, setIsDefault] = useState(false)
  const [err, setErr] = useState('')
  const [freshKey, setFreshKey] = useState<string | null>(null)
  const [editing, setEditing] = useState<ModelProvider | null>(null)

  // A known preset is canonical — the server re-derives these fields from the
  // catalog on create — so the catalog, not the form, is the source of truth
  // for them. `custom` (and a catalog that failed to load) is the only mode
  // where the caller types the endpoint.
  const activePreset = preset || presets[0]?.id || ''
  const presetMeta = presets.find((p) => p.id === activePreset) ?? null
  const customMode = !presetMeta || activePreset === CUSTOM_PRESET_ID
  const effName = customMode ? name : presetMeta?.name ?? ''
  const effSlug = customMode ? slug : presetMeta?.slug ?? ''
  const effBaseUrl = customMode ? baseUrl : presetMeta?.base_url ?? ''
  const effProviderType: ProviderType = customMode
    ? providerType
    : presetMeta?.provider_type ?? 'other'
  // The key is optional at creation: a keyless provider is a valid definition.
  const canCreate = effName.trim() !== '' && effBaseUrl.trim() !== ''

  const onPresetChange = (id: string) => {
    setPreset(id)
    if (id !== CUSTOM_PRESET_ID) {
      const meta = presets.find((p) => p.id === id)
      if (meta) {
        setName(meta.name)
        setSlug(meta.slug)
        setBaseUrl(meta.base_url)
        setProviderType(meta.provider_type)
      }
    }
  }

  // Pages list providers under ['model-providers', …] (local rows) and
  // ['model-providers-effective', …] (inherited views); query-key prefixes are
  // matched per element, so both prefixes need invalidating after a write.
  const invalidate = () => {
    qc.invalidateQueries({ queryKey: ['model-providers'] })
    qc.invalidateQueries({ queryKey: ['model-providers-effective'] })
  }

  const create = useMutation({
    mutationFn: () => {
      const payload: ProviderInput = {}
      if (customMode) {
        // `custom` is a form mode, not an endpoint: send the caller's fields.
        if (activePreset === CUSTOM_PRESET_ID) payload.preset = activePreset
        payload.name = effName.trim()
        payload.slug = effSlug.trim() || slugify(effName) || 'provider'
        payload.base_url = effBaseUrl.trim()
        payload.provider_type = effProviderType
      } else {
        // Preset-only create: the server fills name/slug/base_url/type.
        payload.preset = activePreset
      }
      if (apiKey) payload.api_key = apiKey
      if (isDefault) payload.is_default = true
      return onCreate(payload)
    },
    onSuccess: (res) => {
      setCreateOpen(false)
      setPreset('')
      setName('')
      setSlug('')
      setBaseUrl('')
      setProviderType('openai_compatible')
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

  // Edit: name/base_url, optional key rotation or an explicit clear. The wire
  // contract distinguishes the two: api_key omitted = keep, api_key:"" = clear.
  const [eName, setEName] = useState('')
  const [eBaseUrl, setEBaseUrl] = useState('')
  const [eKey, setEKey] = useState('')
  const [eClearKey, setEClearKey] = useState(false)
  const [eErr, setEErr] = useState('')

  type OverrideTarget = {
    provider: ProviderRow
    scope: ProviderScope
    options?: ProviderOverrideOptions
  }
  const [overrideTarget, setOverrideTarget] = useState<OverrideTarget | null>(null)
  const [overrideKey, setOverrideKey] = useState('')
  const [overrideCleared, setOverrideCleared] = useState(false)
  const [overrideErr, setOverrideErr] = useState('')

  const openOverride = (provider: ProviderRow, scope: ProviderScope, options?: ProviderOverrideOptions) => {
    setOverrideTarget({ provider, scope, options })
    setOverrideKey('')
    setOverrideCleared(false)
    setOverrideErr('')
  }
  const saveOverride = useMutation({
    mutationFn: () => {
      if (!overrideTarget) throw new Error('no provider selected')
      const payload: ProviderKeyOverrideInput = overrideCleared
        ? { cleared: true }
        : { api_key: overrideKey }
      return api.providers.override.put(overrideTarget.scope, overrideTarget.provider.id, payload, overrideTarget.options)
    },
    onSuccess: (res) => {
      setOverrideTarget(null)
      setOverrideKey('')
      setOverrideCleared(false)
      setOverrideErr('')
      if (res.api_key) setFreshKey(res.api_key)
      invalidate()
    },
    onError: (e) => setOverrideErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const removeOverride = useMutation({
    mutationFn: () => {
      if (!overrideTarget) throw new Error('no provider selected')
      return api.providers.override.delete(overrideTarget.scope, overrideTarget.provider.id, overrideTarget.options)
    },
    onSuccess: () => {
      setOverrideTarget(null)
      setOverrideErr('')
      invalidate()
    },
    onError: (e) => setOverrideErr(e instanceof Error ? e.message : 'Request failed'),
  })

  const save = useMutation({
    mutationFn: () => {
      if (!editing) throw new Error('no provider selected')
      const payload: { name?: string; base_url?: string; api_key?: string } = {}
      if (eName !== editing.name) payload.name = eName
      if (eBaseUrl !== editing.base_url) payload.base_url = eBaseUrl
      if (eKey) payload.api_key = eKey
      else if (eClearKey && editing.api_key_set) payload.api_key = ''
      return api.providers.patch(editing.id, payload)
    },
    onSuccess: (res) => {
      setEditing(null)
      setEKey('')
      setEClearKey(false)
      setEErr('')
      if (res.api_key) setFreshKey(res.api_key)
      invalidate()
    },
    onError: (e) => setEErr(e instanceof Error ? e.message : 'Request failed'),
  })

  return (
    <>
      <Card className="divide-y divide-zinc-100 dark:divide-zinc-800">
        {providers.map((p) => {
          const meta = effectiveMeta(p)
          // Inherited rows are owned by an outer scope: no edit, no delete,
          // no default election here.
          const editable =
            !meta?.inherited && (manageableIds === undefined || manageableIds.includes(p.id))
          const isDefault = meta ? meta.is_effective_default : p.is_default
          return (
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
                <div className="mt-1.5 flex flex-wrap items-center gap-1.5">
                  <MetaChip>{p.provider_type}</MetaChip>
                  {meta && (
                    <>
                      <MetaChip>origin: {meta.origin_scope}</MetaChip>
                      {meta.inherited && <MetaChip tone="sky">inherited</MetaChip>}
                      {meta.is_effective_default && (
                        <MetaChip tone="teal">effective default</MetaChip>
                      )}
                      <MetaChip>{meta.api_key_set ? 'key set' : 'no key'}</MetaChip>
                      <MetaChip>key source: {meta.key_source}</MetaChip>
                    </>
                  )}
                </div>
              </div>
              {isDefault && (
                <span className="rounded-md bg-teal-500/10 px-1.5 py-0.5 text-[11px] font-semibold text-teal-700 dark:text-teal-300">
                  {meta ? 'effective default' : 'default'}
                </span>
              )}
              {editable && !isDefault && (
                <button
                  className="rounded-lg px-2 py-1.5 text-[12px] font-medium text-zinc-500 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                  onClick={() => setDefault.mutate(p.id)}
                >
                  Set default
                </button>
              )}
              {editable && (
                <button
                  className="rounded-lg px-2 py-1.5 text-[12px] font-medium text-zinc-500 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                  onClick={() => {
                    setEditing(p)
                    setEName(p.name)
                    setEBaseUrl(p.base_url)
                    setEKey('')
                    setEClearKey(false)
                    setEErr('')
                  }}
                >
                  Edit
                </button>
              )}
              {editable && (
                <button
                  aria-label="Delete provider"
                  className="rounded-lg p-1.5 text-zinc-400 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-950/40"
                  onClick={() => {
                    if (confirm(`Delete provider "${p.name}"?`)) del.mutate(p.id)
                  }}
                >
                  <Trash2 size={14} />
                </button>
              )}
              {overrideScope && canOverrideScope && canUseScopeOverride(overrideScope, p) && (
                <button
                  className="rounded-lg px-2 py-1.5 text-[12px] font-medium text-zinc-500 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                  onClick={() => openOverride(p, overrideScope, overrideOptions)}
                >
                  Key override
                </button>
              )}
              {personalOverride && (
                <button
                  className="rounded-lg px-2 py-1.5 text-[12px] font-medium text-zinc-500 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                  onClick={() => openOverride(p, 'user', personalOverride)}
                >
                  My key
                </button>
              )}
            </div>
          )
        })}
        {providers.length === 0 && (
          <p className="px-5 py-10 text-center text-sm text-zinc-500">
            No model providers yet.
          </p>
        )}
      </Card>

      <Modal isOpen={createOpen} onClose={() => setCreateOpen(false)} title="New model provider">
        <ErrorBanner message={err} />
        {presetsError && (
          <p className="mt-3 text-[12px] text-amber-600 dark:text-amber-400">
            The public preset catalog could not be loaded — fill in the endpoint fields for a
            custom provider.
          </p>
        )}
        <div className="mt-4 space-y-4">
          <Field label="Preset">
            <select
              className="pw-input"
              value={activePreset}
              onChange={(e) => onPresetChange(e.target.value)}
            >
              {presets.length === 0 && <option value="">Loading presets…</option>}
              {presets.map((preset) => (
                <option key={preset.id} value={preset.id}>
                  {preset.name}
                </option>
              ))}
            </select>
          </Field>
          <p className="text-[12px] text-zinc-400">
            {customMode
              ? 'Custom endpoint — set the type, URL and, optionally, the key for your gateway.'
              : 'Canonical endpoint from the public catalog; the server stores these values as-is.'}
          </p>
          <div className="grid grid-cols-2 gap-4">
            <Field label="Name">
              <input
                className="pw-input"
                value={effName}
                disabled={!customMode}
                onChange={(e) => setName(e.target.value)}
                placeholder="Main gateway"
              />
            </Field>
            <Field label="Slug">
              <input
                className="pw-input"
                value={effSlug}
                disabled={!customMode}
                onChange={(e) => setSlug(e.target.value)}
                placeholder="auto-generated from name"
              />
            </Field>
          </div>
          <Field label="Base URL">
            <input
              className="pw-input font-mono"
              value={effBaseUrl}
              disabled={!customMode}
              onChange={(e) => setBaseUrl(e.target.value)}
              placeholder="https://gateway.example.com/v1"
            />
          </Field>
          {customMode && (
            <Field label="Provider type">
              <select
                className="pw-input"
                value={effProviderType}
                onChange={(e) => setProviderType(e.target.value as ProviderType)}
              >
                {PROVIDER_TYPES.map((t) => (
                  <option key={t} value={t}>
                    {t}
                  </option>
                ))}
              </select>
            </Field>
          )}
          <Field label="API key (optional)">
            <input
              className="pw-input font-mono"
              type="password"
              value={apiKey}
              onChange={(e) => setApiKey(e.target.value)}
              placeholder="optional — stored encrypted, shown once"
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
              isDisabled={!canCreate}
              onPress={() => create.mutate()}
            >
              Create
            </Button>
          </div>
        </div>
      </Modal>

      <Modal isOpen={!!overrideTarget} onClose={() => setOverrideTarget(null)} title={overrideTarget ? `Key override — ${overrideTarget.provider.name}` : ''}>
        <ErrorBanner message={overrideErr} />
        <div className="mt-4 space-y-4">
          <p className="text-[12.5px] text-zinc-500">
            {overrideTarget?.scope === 'user'
              ? 'Your key overrides the inherited or local definition only in this context. The endpoint stays unchanged.'
              : `Set a ${overrideTarget?.scope} key override for this provider. Other scopes keep their own configuration.`}
          </p>
          <Field label="New API key">
            <input
              className="pw-input font-mono"
              type="password"
              value={overrideKey}
              onChange={(e) => {
                setOverrideKey(e.target.value)
                setOverrideCleared(false)
              }}
              placeholder="stored encrypted, shown once"
              autoComplete="off"
            />
          </Field>
          <label className="flex cursor-pointer items-center gap-2.5 text-[13px]">
            <input
              type="checkbox"
              className="h-4 w-4 accent-teal-600"
              checked={overrideCleared}
              onChange={(e) => {
                setOverrideCleared(e.target.checked)
                if (e.target.checked) setOverrideKey('')
              }}
            />
            Clear the inherited key (use no key)
          </label>
          <p className="text-[12px] text-zinc-400">
            Saving a key replaces the nearest applicable override. “Remove override” deletes it and resumes inheritance;
            “Clear” instead keeps an explicit no-key override.
          </p>
          <div className="flex flex-wrap justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setOverrideTarget(null)}>Cancel</Button>
            <Button
              variant="secondary"
              size="sm"
              isPending={removeOverride.isPending}
              onPress={() => removeOverride.mutate()}
            >
              Remove override
            </Button>
            <Button
              size="sm"
              isPending={saveOverride.isPending}
              isDisabled={!overrideCleared && !overrideKey}
              onPress={() => saveOverride.mutate()}
            >
              <KeyRound size={14} /> Save override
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
          {editing?.api_key_set && (
            <label className="flex cursor-pointer items-center gap-2.5 text-[13px]">
              <input
                type="checkbox"
                className="h-4 w-4 accent-teal-600"
                checked={eClearKey}
                onChange={(e) => setEClearKey(e.target.checked)}
              />
              Clear the stored key
            </label>
          )}
          <p className="text-[12px] text-zinc-400">
            {editing?.api_key_set
              ? 'A key is stored for this provider. '
              : 'No key is stored for this provider. '}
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