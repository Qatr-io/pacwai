import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Button } from '@heroui/react'
import { ChevronRight, Plus } from 'lucide-react'
import { Link, useParams } from 'react-router-dom'
import { api } from '../api'
import { useMe } from '../lib/hooks'
import { ErrorBanner, Spinner } from '../components/ui'
import { WsNav } from '../components/WsNav'
import { PoliciesSection } from '../components/PolicyDefs'

export default function PoliciesPage() {
  const { slug } = useParams()
  const { user } = useMe()

  const { data: wsData } = useQuery({
    queryKey: ['workspace', slug],
    queryFn: () => api.workspaces.get(slug!),
  })
  const { data, isPending, error } = useQuery({
    queryKey: ['policy-defs', slug],
    queryFn: () => api.policyDefs.wsList(slug!),
    enabled: !!slug,
  })
  const { data: agentsData } = useQuery({
    queryKey: ['ws-agents', slug],
    queryFn: () => api.agents.wsList(slug!),
    enabled: !!slug,
  })

  const isWsAdmin = wsData?.role === 'admin' || user.org_role === 'admin'
  const [createOpen, setCreateOpen] = useState(false)

  if (isPending) return <Spinner />
  if (error) return <ErrorBanner message={error.message} />

  const defs = data?.policy_definitions ?? []

  return (
    <div className="mx-auto max-w-4xl">
      <div className="mb-4 flex items-center justify-between">
        <div>
          <nav className="mb-1 flex items-center gap-1.5 text-[12px] text-zinc-500">
            <Link to="/" className="hover:text-teal-600">Workspaces</Link>
            <ChevronRight size={12} />
            <span>{wsData?.workspace.name}</span>
          </nav>
          <h1 className="font-heading text-xl font-bold tracking-tight">Policies</h1>
        </div>
        {isWsAdmin && (
          <Button size="sm" onPress={() => setCreateOpen(true)}>
            <Plus size={14} /> New definition
          </Button>
        )}
      </div>
      <WsNav slug={slug!} />

      <p className="mb-4 text-[12.5px] text-zinc-500">
        A policy definition bundles the per-stage rules agents follow when executing a seed.
        The <span className="font-medium">default</span> definition is used for new seeds that do
        not pick one explicitly.
      </p>

      {isWsAdmin ? (
        <PoliciesSection
          defs={defs}
          agents={agentsData?.agents ?? []}
          onCreate={(d) => api.policyDefs.wsCreate(slug!, d)}
          createOpen={createOpen}
          setCreateOpen={setCreateOpen}
        />
      ) : (
        <div className="rounded-xl border border-zinc-200 bg-white px-5 py-4 dark:border-zinc-800 dark:bg-zinc-900">
          <p className="text-[13px] text-zinc-500">
            {defs.length > 0
              ? `${defs.length} definition${defs.length > 1 ? 's' : ''} (workspace admin required to manage).`
              : 'No policy definitions yet.'}
          </p>
        </div>
      )}
    </div>
  )
}
