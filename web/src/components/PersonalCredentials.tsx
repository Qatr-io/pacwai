import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Button, Card } from '@heroui/react'
import { KeyRound, Plus, Trash2 } from 'lucide-react'
import { api, type SecretKind } from '../api'
import { Modal } from './Modal'
import { ErrorBanner, Field, Spinner } from './ui'

const kinds: SecretKind[] = ['git', 'provider']
const labels: Record<SecretKind, string> = {
  git: 'Git credential',
  provider: 'AI provider credential',
}
const descriptions: Record<SecretKind, string> = {
  git: 'Used by interactive sessions for Git operations.',
  provider: 'Personal provider PAT injected into interactive sessions.',
}

/** Owner-only credentials used by interactive agent sessions. */
export function PersonalCredentials() {
  const qc = useQueryClient()
  const { data, isPending, error } = useQuery({
    queryKey: ['personal-secrets'],
    queryFn: api.secrets.list,
  })
  const [openKind, setOpenKind] = useState<SecretKind | null>(null)
  const [token, setToken] = useState('')
  const [err, setErr] = useState('')
  const [actionErr, setActionErr] = useState('')

  const invalidate = () => qc.invalidateQueries({ queryKey: ['personal-secrets'] })
  const open = (kind: SecretKind) => {
    setOpenKind(kind)
    setToken('')
    setErr('')
    setActionErr('')
  }
  const create = useMutation({
    mutationFn: () => {
      if (!openKind) throw new Error('No credential selected')
      return api.secrets.create({ kind: openKind, token })
    },
    onSuccess: () => {
      invalidate()
      setOpenKind(null)
      setToken('')
      setErr('')
    },
    onError: (e) => setErr(e instanceof Error ? e.message : 'Request failed'),
  })
  const remove = useMutation({
    mutationFn: (kind: SecretKind) => api.secrets.delete(kind),
    onSuccess: () => {
      invalidate()
      setActionErr('')
    },
    onError: (e) => setActionErr(e instanceof Error ? e.message : 'Request failed'),
  })

  const secrets = data?.secrets ?? []
  const modalKind = openKind ?? 'provider'

  return (
    <>
      <Card className="mb-6 overflow-hidden">
        <div className="px-5 py-4">
          <h2 className="flex items-center gap-2 text-[15px] font-semibold">
            <KeyRound size={15} /> Personal credentials
          </h2>
          <p className="mt-1 text-[12.5px] text-zinc-500">
            Your own credentials follow you across workspaces and are never returned after storage.
          </p>
        </div>
        <div className="border-t border-zinc-100 dark:border-zinc-800">
          {isPending ? (
            <div className="px-5 py-5"><Spinner /></div>
          ) : error ? (
            <div className="px-5 py-5"><ErrorBanner message={error.message} /></div>
          ) : (
            <div className="divide-y divide-zinc-100 dark:divide-zinc-800">
              {kinds.map((kind) => {
                const stored = secrets.find((secret) => secret.kind === kind)
                return (
                  <div key={kind} className="flex items-center gap-3 px-5 py-3.5">
                    <div className="min-w-0 flex-1">
                      <p className="text-[13.5px] font-medium">{labels[kind]}</p>
                      <p className="text-[12px] text-zinc-500">{descriptions[kind]}</p>
                    </div>
                    <span className={`shrink-0 text-[11.5px] font-medium ${stored ? 'text-teal-600' : 'text-zinc-400'}`}>
                      {stored ? 'Configured' : 'Not configured'}
                    </span>
                    {stored ? (
                      <Button
                        size="sm"
                        variant="secondary"
                        isDisabled={remove.isPending}
                        onPress={() => {
                          if (confirm(`Revoke your ${labels[kind].toLowerCase()}?`)) remove.mutate(kind)
                        }}
                      >
                        <Trash2 size={13} /> Revoke
                      </Button>
                    ) : (
                      <Button size="sm" variant="secondary" onPress={() => open(kind)}>
                        <Plus size={13} /> Add
                      </Button>
                    )}
                  </div>
                )
              })}
            </div>
          )}
        </div>
        <ErrorBanner message={actionErr} />
        <p className="border-t border-zinc-100 px-5 py-3 text-[12px] text-zinc-400 dark:border-zinc-800">
          Shared AI gateway endpoints and default providers are managed by instance/workspace administrators
          (Instance admin → AI providers, or Workspace → Settings). To rotate a personal credential,
          revoke it and add a new token.
        </p>
      </Card>

      <Modal isOpen={openKind !== null} onClose={() => setOpenKind(null)} title={`Add ${labels[modalKind].toLowerCase()}`}>
        <ErrorBanner message={err} />
        <Field label="Token">
          <input
            aria-label={`${labels[modalKind]} token`}
            className="pw-input font-mono"
            type="password"
            autoComplete="off"
            value={token}
            onChange={(e) => setToken(e.target.value)}
            placeholder="stored encrypted, never shown again"
          />
        </Field>
        <p className="text-[12px] text-zinc-400">
          The token is encrypted at rest and injected only when you start an interactive session.
        </p>
        <div className="flex justify-end gap-2 pt-1">
          <Button variant="secondary" size="sm" onPress={() => setOpenKind(null)}>Cancel</Button>
          <Button
            size="sm"
            isPending={create.isPending}
            isDisabled={!token.trim()}
            onPress={() => create.mutate()}
          >
            Save credential
          </Button>
        </div>
      </Modal>
    </>
  )
}
