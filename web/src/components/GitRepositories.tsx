import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { GitBranch, KeyRound, Plus, Trash2 } from 'lucide-react'
import { Modal } from './Modal'
import {
  api,
  type ProjectRepo,
  type Repo,
  type RepoAccess,
  type RepoPatch,
  type StagePermissions,
} from '../api'
import { ErrorBanner, Field, Spinner } from './ui'

/**
 * Git repository registry UI (M3 Git credentials slice).
 *
 * Two surfaces share the wire contract in api.repos:
 *  - GitRepoRegistry: the workspace-admin section (Workspace → Settings) that
 *    registers repos, rotates credentials, and edits the sparse five-stage
 *    matrix (an absent stage is denied; ideate/plan/review are read-only).
 *  - ProjectRepoLinks: the multi-link manager inside the project Repository
 *    modal — link/unlink workspace repos, set/rotate/clear the encrypted
 *    project token override. Stage policy is read-only here.
 *
 * Credential hygiene: list/GET rows are sanitized (presence flags only).
 * Show-once tokens are held in component state for a transient response panel
 * only — never in a URL, never persisted (no localStorage), never logged.
 */

// The five pipeline stages, in order, with their fixed capability caps:
// ideate/plan/review are read-only by design; execute/merge may be read_write.
const STAGES = ['ideate', 'plan', 'review', 'execute', 'merge'] as const
type StageName = (typeof STAGES)[number]

const STAGE_CAP: Record<StageName, RepoAccess> = {
  ideate: 'read',
  plan: 'read',
  review: 'read',
  execute: 'read_write',
  merge: 'read_write',
}

/** Provider vocabulary accepted by the server (gitea | github | gitlab). */
const REPO_PROVIDERS = ['gitea', 'github', 'gitlab'] as const

/** One matrix cell as edited: a granted access, or "denied" (stage absent). */
type StageChoice = RepoAccess | 'denied'

const errMsg = (e: unknown) => (e instanceof Error ? e.message : 'Request failed')

/**
 * Server value → editor choice. A read_write stored on a read-only stage is
 * corrupted data outside the API contract; the resolver clamps it to the cap,
 * so the editor does the same (saving rewrites the matrix to a valid value).
 */
function toChoice(stage: StageName, value: RepoAccess | undefined): StageChoice {
  if (value === undefined) return 'denied'
  if (value === 'read') return 'read'
  return STAGE_CAP[stage] === 'read' ? 'read' : 'read_write'
}

function matrixChoices(matrix: StagePermissions): Record<StageName, StageChoice> {
  const out = {} as Record<StageName, StageChoice>
  for (const stage of STAGES) out[stage] = toChoice(stage, matrix[stage])
  return out
}

/**
 * Editor choices → the sparse matrix sent on PATCH. Denied stages stay absent
 * (the server replaces the whole matrix atomically; absent = denied).
 */
function sparseMatrix(choices: Record<StageName, StageChoice>): StagePermissions {
  const out: StagePermissions = {}
  for (const stage of STAGES) {
    const choice = choices[stage]
    if (choice !== 'denied') out[stage] = choice
  }
  return out
}

/** Order-insensitive comparison so an untouched matrix is not re-sent. */
function sameMatrix(a: StagePermissions, b: StagePermissions): boolean {
  const canonical = (m: StagePermissions) =>
    JSON.stringify(Object.entries(m).sort(([x], [y]) => (x < y ? -1 : x > y ? 1 : 0)))
  return canonical(a) === canonical(b)
}

function Chip({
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

/** Read-only per-stage access chips: granted stages colored, absent = denied. */
function StageChips({ matrix }: { matrix: StagePermissions }) {
  return (
    <span className="flex flex-wrap items-center gap-1">
      {STAGES.map((stage) => {
        const stored = matrix[stage]
        // Mirror the resolver: a read-only stage never grants read_write.
        const access = stored === 'read_write' && STAGE_CAP[stage] === 'read' ? 'read' : stored
        const denied = access === undefined
        return (
          <Chip
            key={stage}
            tone={denied ? 'zinc' : access === 'read_write' ? 'sky' : 'teal'}
          >
            {stage}: {denied ? 'denied' : access}
          </Chip>
        )
      })}
    </span>
  )
}

/**
 * Transient show-once token panel. The value lives only in this component's
 * state until dismissed: no URL, no storage, no logging. Dismissing (or
 * unmounting) removes it from the DOM.
 */
function TokenReveal({
  label,
  token,
  onDismiss,
}: {
  label: string
  token: string
  onDismiss: () => void
}) {
  return (
    <div className="rounded-xl border border-amber-300/70 bg-amber-50 px-3.5 py-3 dark:border-amber-900/50 dark:bg-amber-950/30">
      <p className="text-[12.5px] font-semibold text-amber-700 dark:text-amber-300">
        {label} — shown once only
      </p>
      <p className="mt-1 text-[12px] text-amber-700/90 dark:text-amber-300/90">
        Copy it now. The token is stored encrypted server-side and never returned again; this
        console never places it in a URL, browser storage, or a log.
      </p>
      <code className="mt-2 block break-all rounded-lg bg-white/70 px-2.5 py-2 font-mono text-[12.5px] text-zinc-800 dark:bg-zinc-900/60 dark:text-zinc-200">
        {token}
      </code>
      <div className="mt-2 flex justify-end">
        <Button size="sm" variant="secondary" onPress={onDismiss}>
          Done — I stored it
        </Button>
      </div>
    </div>
  )
}

// ------------------------------------------------- workspace registry -------

/**
 * Workspace-admin Git repositories section: register repos with a credential,
 * rotate it, declare token_access, edit the sparse stage matrix, and delete
 * (rejected with the server's conflict message while the repo is linked).
 * Rendered by WsSettings only for workspace admins; the list endpoint enforces
 * the same rule server-side.
 */
export function GitRepoRegistry({ slug }: { slug: string }) {
  const qc = useQueryClient()
  const { data, isPending, error } = useQuery({
    queryKey: ['git-repos', slug],
    queryFn: () => api.repos.wsList(slug),
    enabled: !!slug,
  })
  const repos = data?.repos ?? []

  const [revealed, setRevealed] = useState<{ label: string; token: string } | null>(null)
  const [actionErr, setActionErr] = useState('')

  // Create form. Stage permissions are not settable at creation — a new repo
  // denies every stage until the matrix is edited (PATCH /repos/{id}).
  const [createOpen, setCreateOpen] = useState(false)
  const [cProvider, setCProvider] = useState<string>('gitea')
  const [cBaseUrl, setCBaseUrl] = useState('')
  const [cOwner, setCOwner] = useState('')
  const [cName, setCName] = useState('')
  const [cToken, setCToken] = useState('')
  const [cAccess, setCAccess] = useState<RepoAccess>('read')
  const [createErr, setCreateErr] = useState('')

  const invalidate = () => {
    qc.invalidateQueries({ queryKey: ['git-repos', slug] })
  }

  const create = useMutation({
    mutationFn: () =>
      api.repos.wsCreate(slug, {
        provider: cProvider,
        base_url: cBaseUrl.trim(),
        owner: cOwner.trim(),
        name: cName.trim(),
        token: cToken,
        // Optional on the wire (server default "read"); the form makes the
        // declaration explicit and always sends it.
        token_access: cAccess,
      }),
    onSuccess: (res) => {
      setRevealed({ label: `Credential for ${cOwner.trim()}/${cName.trim()}`, token: res.token })
      setCreateOpen(false)
      setCProvider('gitea')
      setCBaseUrl('')
      setCOwner('')
      setCName('')
      setCToken('')
      setCAccess('read')
      setCreateErr('')
      invalidate()
    },
    onError: (e) => setCreateErr(errMsg(e)),
  })

  // Edit form: base_url, token_access, the stage matrix, optional rotation.
  const [editing, setEditing] = useState<Repo | null>(null)
  const [eBaseUrl, setEBaseUrl] = useState('')
  const [eAccess, setEAccess] = useState<RepoAccess>('read')
  const [eMatrix, setEMatrix] = useState<Record<StageName, StageChoice>>(matrixChoices({}))
  const [eToken, setEToken] = useState('')
  const [editErr, setEditErr] = useState('')

  const openEdit = (repo: Repo) => {
    setEditing(repo)
    setEBaseUrl(repo.base_url)
    setEAccess(repo.token_access)
    setEMatrix(matrixChoices(repo.stage_permissions ?? {}))
    setEToken('')
    setEditErr('')
  }

  const patch = useMutation({
    mutationFn: () => {
      if (!editing) throw new Error('no repository selected')
      const payload: RepoPatch = {}
      const baseUrl = eBaseUrl.trim()
      if (baseUrl !== editing.base_url) payload.base_url = baseUrl
      if (eAccess !== editing.token_access) payload.token_access = eAccess
      // The matrix replaces atomically: send it only when the edit changed it,
      // so a token-only rotation never rewrites stage policy.
      const matrix = sparseMatrix(eMatrix)
      if (!sameMatrix(matrix, editing.stage_permissions ?? {})) {
        payload.stage_permissions = matrix
      }
      if (eToken) payload.token = eToken
      return api.repos.patch(editing.id, payload)
    },
    onSuccess: (res) => {
      if (res.token && editing) {
        setRevealed({
          label: `Rotated credential for ${editing.owner}/${editing.name}`,
          token: res.token,
        })
      }
      setEditing(null)
      setEToken('')
      setEditErr('')
      invalidate()
    },
    onError: (e) => setEditErr(errMsg(e)),
  })

  // A repo still linked to a project is rejected (409) — the server's
  // actionable message ("unlink it first") is surfaced in the banner below.
  const del = useMutation({
    mutationFn: (repo: Repo) => api.repos.remove(repo.id),
    onSuccess: () => {
      setActionErr('')
      invalidate()
    },
    onError: (e) => setActionErr(errMsg(e)),
  })

  const canCreate =
    cBaseUrl.trim() !== '' && cOwner.trim() !== '' && cName.trim() !== '' && cToken !== ''

  return (
    <section>
      <h2 className="mb-3 mt-8 flex items-center justify-between text-[15px] font-semibold">
        <span className="flex items-center gap-2">
          <GitBranch size={15} /> Git repositories{' '}
          <span className="text-zinc-400">({repos.length})</span>
        </span>
        <Button
          size="sm"
          variant="secondary"
          onPress={() => {
            setCreateErr('')
            setCreateOpen(true)
          }}
        >
          <Plus size={14} /> New repository
        </Button>
      </h2>

      {revealed && (
        <div className="mb-3">
          <TokenReveal
            label={revealed.label}
            token={revealed.token}
            onDismiss={() => setRevealed(null)}
          />
        </div>
      )}
      <ErrorBanner message={actionErr} />

      <Card className="divide-y divide-zinc-100 dark:divide-zinc-800">
        {isPending ? (
          <div className="px-5 py-5">
            <Spinner />
          </div>
        ) : error ? (
          <div className="px-5 py-5">
            <ErrorBanner message={error.message} />
          </div>
        ) : repos.length === 0 ? (
          <p className="px-5 py-10 text-center text-sm text-zinc-500">
            No repositories registered yet. Projects link to the repositories registered here.
          </p>
        ) : (
          repos.map((repo) => (
            <div key={repo.id} className="flex items-center gap-3 px-5 py-3.5">
              <div className="grid h-9 w-9 shrink-0 place-items-center rounded-lg bg-teal-500/10 text-teal-700 dark:text-teal-300">
                <GitBranch size={16} />
              </div>
              <div className="min-w-0 flex-1">
                <p className="truncate text-[13.5px] font-medium">
                  {repo.owner}/{repo.name}
                  <span className="ml-2 font-mono text-[11.5px] text-zinc-400">
                    {repo.provider}
                  </span>
                </p>
                <p className="truncate font-mono text-[12px] text-zinc-500">{repo.base_url}</p>
                <div className="mt-1.5 flex flex-wrap items-center gap-1.5">
                  <Chip tone={repo.token_set ? 'teal' : 'zinc'}>
                    {repo.token_set ? 'token set' : 'no token'}
                  </Chip>
                  <Chip>token_access: {repo.token_access}</Chip>
                  <StageChips matrix={repo.stage_permissions ?? {}} />
                </div>
              </div>
              <button
                className="rounded-lg px-2 py-1.5 text-[12px] font-medium text-zinc-500 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                onClick={() => openEdit(repo)}
              >
                Edit
              </button>
              <button
                aria-label={`Delete repository ${repo.owner}/${repo.name}`}
                className="rounded-lg p-1.5 text-zinc-400 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-950/40"
                onClick={() => {
                  if (
                    confirm(
                      `Delete repository "${repo.owner}/${repo.name}"? It must not be linked to any project.`,
                    )
                  ) {
                    del.mutate(repo)
                  }
                }}
              >
                <Trash2 size={14} />
              </button>
            </div>
          ))
        )}
      </Card>
      <p className="mt-2 text-[12px] text-zinc-400">
        Credentials are stored encrypted and returned exactly once (create or rotation) — later
        reads show presence only. A stage absent from the matrix is denied (fail-closed);
        ideate/plan/review are read-only by design. Deleting a repository that is still linked to
        a project is rejected — unlink it from the project first.
      </p>

      <Modal isOpen={createOpen} onClose={() => setCreateOpen(false)} title="New repository">
        <ErrorBanner message={createErr} />
        <div className="mt-4 space-y-4">
          <div className="grid grid-cols-2 gap-4">
            <Field label="Provider">
              <select
                className="pw-input"
                value={cProvider}
                onChange={(e) => setCProvider(e.target.value)}
              >
                {REPO_PROVIDERS.map((p) => (
                  <option key={p} value={p}>
                    {p}
                  </option>
                ))}
              </select>
            </Field>
            <Field label="Token access">
              <select
                className="pw-input"
                value={cAccess}
                onChange={(e) => setCAccess(e.target.value as RepoAccess)}
              >
                <option value="read">read</option>
                <option value="read_write">read_write</option>
              </select>
            </Field>
          </div>
          <Field label="Repository URL">
            <input
              className="pw-input font-mono"
              value={cBaseUrl}
              onChange={(e) => setCBaseUrl(e.target.value)}
              placeholder="https://gitea.corp/acme/web-app.git"
              autoComplete="off"
            />
          </Field>
          <div className="grid grid-cols-2 gap-4">
            <Field label="Owner">
              <input
                className="pw-input"
                value={cOwner}
                onChange={(e) => setCOwner(e.target.value)}
                placeholder={cProvider === 'gitlab' ? 'group/subgroup' : 'acme'}
                autoComplete="off"
              />
            </Field>
            <Field label="Name">
              <input
                className="pw-input"
                value={cName}
                onChange={(e) => setCName(e.target.value)}
                placeholder="web-app"
                autoComplete="off"
              />
            </Field>
          </div>
          <Field label="Access token">
            <input
              className="pw-input font-mono"
              type="password"
              value={cToken}
              onChange={(e) => setCToken(e.target.value)}
              placeholder="stored encrypted, shown once"
              autoComplete="off"
            />
          </Field>
          <p className="text-[12px] text-zinc-400">
            The token travels in the JSON body only and is echoed once in the response — copy it
            from the confirmation panel. Stage permissions are granted after creation via Edit: a
            new repository denies every stage until then. GitLab owners may be subgroups
            (group/subgroup); the owner path is stored as written.
          </p>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setCreateOpen(false)}>
              Cancel
            </Button>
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

      <Modal
        isOpen={!!editing}
        onClose={() => setEditing(null)}
        title={editing ? `Edit ${editing.owner}/${editing.name}` : ''}
      >
        <ErrorBanner message={editErr} />
        <div className="mt-4 space-y-4">
          <Field label="Repository URL">
            <input
              className="pw-input font-mono"
              value={eBaseUrl}
              onChange={(e) => setEBaseUrl(e.target.value)}
            />
          </Field>
          <Field label="Token access">
            <select
              className="pw-input"
              value={eAccess}
              onChange={(e) => setEAccess(e.target.value as RepoAccess)}
            >
              <option value="read">read</option>
              <option value="read_write">read_write</option>
            </select>
          </Field>
          <p className="text-[12px] text-zinc-400">
            token_access declares the capability of the inherited workspace credential; it does
            not verify the token's real scope on the git host.
          </p>

          <div>
            <p className="mb-1.5 text-[12px] font-semibold uppercase tracking-wider text-zinc-400">
              Stage access
            </p>
            <div className="space-y-2">
              {STAGES.map((stage) => (
                <div key={stage} className="grid grid-cols-[8rem_1fr] items-center gap-3">
                  <span className="text-[13px] font-medium">
                    {stage}
                    {STAGE_CAP[stage] === 'read' && (
                      <span className="text-[11px] text-zinc-400"> (read-only)</span>
                    )}
                  </span>
                  <select
                    className="pw-input"
                    value={eMatrix[stage]}
                    onChange={(e) =>
                      setEMatrix((prev) => ({
                        ...prev,
                        [stage]: e.target.value as StageChoice,
                      }))
                    }
                  >
                    <option value="denied">denied</option>
                    <option value="read">read</option>
                    {STAGE_CAP[stage] === 'read_write' && (
                      <option value="read_write">read_write</option>
                    )}
                  </select>
                </div>
              ))}
            </div>
            <p className="mt-1.5 text-[12px] text-zinc-400">
              The matrix replaces atomically on save: a stage left <em>denied</em> (absent from
              the matrix) refuses every operation in that stage. ideate/plan/review are read-only
              by design; execute/merge may be read_write.
            </p>
          </div>

          <Field label="New access token">
            <input
              className="pw-input font-mono"
              type="password"
              value={eToken}
              onChange={(e) => setEToken(e.target.value)}
              placeholder="leave empty to keep the current token"
              autoComplete="off"
            />
          </Field>
          <p className="text-[12px] text-zinc-400">
            Rotating stores the new token encrypted and echoes it once in the response — copy it
            from the confirmation panel.
          </p>
          <div className="flex justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setEditing(null)}>
              Cancel
            </Button>
            <Button
              size="sm"
              isPending={patch.isPending}
              isDisabled={eBaseUrl.trim() === ''}
              onPress={() => patch.mutate()}
            >
              Save
            </Button>
          </div>
        </div>
      </Modal>
    </section>
  )
}

// ------------------------------------------------------ project links -------

/**
 * Multi-link manager for the project Repository modal: lists the project's
 * repo links with credential source and override state, links workspace repos
 * chosen from the options endpoint, unlinks, and sets/rotates/clears the
 * encrypted project token override. Stage policy is read-only here — it is
 * administered by workspace admins on the workspace repository.
 */
export function ProjectRepoLinks({
  projectId,
  canManage,
}: {
  projectId: string
  canManage: boolean
}) {
  const qc = useQueryClient()
  const { data, isPending, error } = useQuery({
    queryKey: ['project-repos', projectId],
    queryFn: () => api.repos.projectList(projectId),
    enabled: !!projectId,
  })
  // The picker is maintainer-gated server-side; only fetch it when needed.
  const { data: optionsData } = useQuery({
    queryKey: ['project-repo-options', projectId],
    queryFn: () => api.repos.projectOptions(projectId),
    enabled: !!projectId && canManage,
  })

  const links = data?.repos ?? []
  const options = optionsData?.repos ?? []
  const linkedIds = new Set(links.map((l) => l.id))
  const available = options.filter((r) => !linkedIds.has(r.id))

  const [revealed, setRevealed] = useState<{ label: string; token: string } | null>(null)
  const [actionErr, setActionErr] = useState('')
  const [pick, setPick] = useState('')

  // Both keys change when a link changes: options reflects what is left to
  // link, the list reflects the new link state.
  const invalidate = () => {
    qc.invalidateQueries({ queryKey: ['project-repos', projectId] })
    qc.invalidateQueries({ queryKey: ['project-repo-options', projectId] })
  }

  const link = useMutation({
    mutationFn: () => api.repos.projectLink(projectId, pick),
    onSuccess: () => {
      setPick('')
      setActionErr('')
      invalidate()
    },
    onError: (e) => setActionErr(errMsg(e)),
  })
  const unlink = useMutation({
    mutationFn: (repoId: string) => api.repos.projectUnlink(projectId, repoId),
    onSuccess: () => {
      setActionErr('')
      invalidate()
    },
    onError: (e) => setActionErr(errMsg(e)),
  })

  // Token override: PUT creates or replaces (the value is echoed once),
  // DELETE clears back to the inherited workspace credential.
  const [overrideTarget, setOverrideTarget] = useState<ProjectRepo | null>(null)
  const [oToken, setOToken] = useState('')
  const [oAccess, setOAccess] = useState<RepoAccess>('read')
  const [overrideErr, setOverrideErr] = useState('')

  const openOverride = (row: ProjectRepo) => {
    setOverrideTarget(row)
    setOToken('')
    setOAccess(row.override_token_access ?? 'read')
    setOverrideErr('')
  }

  const putToken = useMutation({
    mutationFn: () => {
      if (!overrideTarget) throw new Error('no repository selected')
      return api.repos.putProjectToken(projectId, overrideTarget.id, {
        token: oToken,
        token_access: oAccess,
      })
    },
    onSuccess: (res) => {
      if (overrideTarget) {
        setRevealed({
          label: `Project token override for ${overrideTarget.owner}/${overrideTarget.name}`,
          token: res.token,
        })
      }
      setOverrideTarget(null)
      setOToken('')
      setOverrideErr('')
      invalidate()
    },
    onError: (e) => setOverrideErr(errMsg(e)),
  })
  const clearToken = useMutation({
    mutationFn: () => {
      if (!overrideTarget) throw new Error('no repository selected')
      return api.repos.clearProjectToken(projectId, overrideTarget.id)
    },
    onSuccess: () => {
      setOverrideTarget(null)
      setOverrideErr('')
      invalidate()
    },
    onError: (e) => setOverrideErr(errMsg(e)),
  })

  return (
    <div className="space-y-4">
      {revealed && (
        <TokenReveal
          label={revealed.label}
          token={revealed.token}
          onDismiss={() => setRevealed(null)}
        />
      )}
      <ErrorBanner message={actionErr} />

      {canManage && (
        <div>
          <Field label="Link a workspace repository">
            <div className="flex items-center gap-2">
              <select
                className="pw-input flex-1"
                value={pick}
                onChange={(e) => setPick(e.target.value)}
                disabled={link.isPending}
              >
                <option value="">— choose a repository —</option>
                {available.map((r) => (
                  <option key={r.id} value={r.id}>
                    {r.provider}: {r.owner}/{r.name}
                  </option>
                ))}
              </select>
              <Button
                size="sm"
                variant="secondary"
                isDisabled={!pick}
                isPending={link.isPending}
                onPress={() => link.mutate()}
              >
                <Plus size={14} /> Link
              </Button>
            </div>
          </Field>
          {options.length === 0 ? (
            <p className="mt-1 text-[12px] text-zinc-400">
              No workspace repositories available — a workspace admin registers them in Workspace
              → Settings → Git repositories.
            </p>
          ) : available.length === 0 ? (
            <p className="mt-1 text-[12px] text-zinc-400">
              Every workspace repository is already linked to this project.
            </p>
          ) : null}
        </div>
      )}

      <div className="divide-y divide-zinc-100 rounded-xl border border-zinc-200 dark:divide-zinc-800 dark:border-zinc-800">
        {isPending ? (
          <div className="px-4 py-5">
            <Spinner />
          </div>
        ) : error ? (
          <div className="px-4 py-5">
            <ErrorBanner message={error.message} />
          </div>
        ) : links.length === 0 ? (
          <p className="px-4 py-8 text-center text-sm text-zinc-500">
            No repositories linked to this project yet.
          </p>
        ) : (
          links.map((row) => (
            <div key={row.id} className="px-4 py-3">
              <div className="flex items-center gap-3">
                <div className="grid h-8 w-8 shrink-0 place-items-center rounded-lg bg-teal-500/10 text-teal-700 dark:text-teal-300">
                  <GitBranch size={14} />
                </div>
                <div className="min-w-0 flex-1">
                  <p className="truncate text-[13px] font-medium">
                    {row.owner}/{row.name}
                    <span className="ml-2 font-mono text-[11px] text-zinc-400">
                      {row.provider}
                    </span>
                  </p>
                  <p className="truncate font-mono text-[11.5px] text-zinc-500">{row.base_url}</p>
                </div>
                {canManage && (
                  <>
                    <button
                      className="rounded-lg px-2 py-1.5 text-[12px] font-medium text-zinc-500 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                      onClick={() => openOverride(row)}
                    >
                      <KeyRound size={12} className="mr-1 inline" />
                      Token
                    </button>
                    <button
                      aria-label={`Unlink ${row.owner}/${row.name} from this project`}
                      className="rounded-lg p-1.5 text-zinc-400 hover:bg-red-50 hover:text-red-600 dark:hover:bg-red-950/40"
                      onClick={() => {
                        if (
                          confirm(`Unlink ${row.owner}/${row.name} from this project?`)
                        ) {
                          unlink.mutate(row.id)
                        }
                      }}
                    >
                      <Trash2 size={13} />
                    </button>
                  </>
                )}
              </div>
              <div className="mt-1.5 flex flex-wrap items-center gap-1.5">
                <Chip tone={row.source === 'project' ? 'sky' : 'zinc'}>
                  credential: {row.source === 'project' ? 'project override' : 'workspace'}
                </Chip>
                <Chip>
                  {row.token_set ? 'workspace token set' : 'no workspace token'}
                </Chip>
                {row.override_token_set ? (
                  <Chip tone="teal">
                    override token set ({row.override_token_access ?? 'read'})
                  </Chip>
                ) : (
                  <Chip>inherits workspace token</Chip>
                )}
                <StageChips matrix={row.stage_permissions ?? {}} />
              </div>
            </div>
          ))
        )}
      </div>

      <p className="text-[12px] text-zinc-400">
        Stage permissions are administered by workspace admins on the workspace repository
        (Workspace → Settings → Git repositories) and are read-only here — a link chooses the
        credential, it never widens the stage policy. Clearing a token override resumes the
        inherited workspace credential.
      </p>

      <Modal
        isOpen={!!overrideTarget}
        onClose={() => setOverrideTarget(null)}
        title={
          overrideTarget
            ? `Token override — ${overrideTarget.owner}/${overrideTarget.name}`
            : ''
        }
      >
        <ErrorBanner message={overrideErr} />
        <div className="mt-4 space-y-4">
          <p className="text-[12.5px] text-zinc-500">
            A project token override replaces the inherited workspace credential for this project
            only. It is stored encrypted and echoed exactly once when saved.
          </p>
          <Field label="Token">
            <input
              className="pw-input font-mono"
              type="password"
              value={oToken}
              onChange={(e) => setOToken(e.target.value)}
              placeholder={
                overrideTarget?.override_token_set
                  ? 'new token replaces the override'
                  : 'stored encrypted, shown once'
              }
              autoComplete="off"
            />
          </Field>
          <Field label="Token access">
            <select
              className="pw-input"
              value={oAccess}
              onChange={(e) => setOAccess(e.target.value as RepoAccess)}
            >
              <option value="read">read</option>
              <option value="read_write">read_write</option>
            </select>
          </Field>
          <p className="text-[12px] text-zinc-400">
            The declaration caps what pacwai may do with this credential; it does not verify the
            token's real scope on the git host. The workspace stage policy still applies on top.
          </p>
          <div className="flex flex-wrap justify-end gap-2 pt-1">
            <Button variant="secondary" size="sm" onPress={() => setOverrideTarget(null)}>
              Cancel
            </Button>
            {overrideTarget?.override_token_set && (
              <Button
                variant="secondary"
                size="sm"
                isPending={clearToken.isPending}
                onPress={() => clearToken.mutate()}
              >
                Clear override
              </Button>
            )}
            <Button
              size="sm"
              isPending={putToken.isPending}
              isDisabled={!oToken}
              onPress={() => putToken.mutate()}
            >
              <KeyRound size={14} />
              {overrideTarget?.override_token_set ? 'Rotate override' : 'Set override'}
            </Button>
          </div>
        </div>
      </Modal>
    </div>
  )
}