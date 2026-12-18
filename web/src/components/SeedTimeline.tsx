import { useEffect, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Card } from '@heroui/react'
import { ChevronRight } from 'lucide-react'
import { api, type Run, type RunEvent } from '../api'
import { StatusChip } from '../pages/Project'

// SeedTimeline renders a seed's execution timeline (M2 S8): one row per
// run (stage + attempt), expandable into the run's event stream and
// approval history. Read-only — the transitions live in the page header.
//
// Polling: while any run is live (pending/preparing/running) the runs
// query refetches every 3s; terminal seeds go static. Events/approvals
// are fetched lazily per expanded run (cached by react-query).

const LIVE = ['pending', 'preparing', 'running']
const STAGE_ORDER = ['ideate', 'plan', 'execute', 'review', 'merge']

function fmt(ts?: string | null) {
  if (!ts) return '—'
  return new Date(ts).toLocaleString()
}

function duration(r: Run) {
  if (!r.started_at || !r.finished_at) return null
  const s = Math.round((new Date(r.finished_at).getTime() - new Date(r.started_at).getTime()) / 1000)
  if (s < 60) return `${s}s`
  return `${Math.floor(s / 60)}m${String(s % 60).padStart(2, '0')}s`
}

// eventBody renders one timeline entry per kind. The payload is
// free-form (the pod/GSA contract is schema-free), so unknown kinds and
// shapes fall back to compact JSON rather than dropping content.
function eventBody(e: RunEvent) {
  const p = e.payload ?? {}
  switch (e.kind) {
    case 'error': {
      const msg = typeof p.error === 'string' ? p.error : JSON.stringify(p)
      return <p className="font-mono text-[12px] text-red-600 dark:text-red-400">{msg}</p>
    }
    case 'artifact': {
      const entries = Object.entries(p)
      return (
        <div className="space-y-2">
          {entries.map(([k, v]) => (
            <div key={k}>
              <p className="mb-1 text-[11px] font-semibold uppercase tracking-wider text-zinc-400">{k}</p>
              <pre className="overflow-x-auto whitespace-pre-wrap rounded-lg bg-zinc-50 px-3 py-2 font-mono text-[12px] leading-relaxed text-zinc-600 dark:bg-zinc-800/60 dark:text-zinc-300">
                {typeof v === 'string' ? v : JSON.stringify(v, null, 2)}
              </pre>
            </div>
          ))}
        </div>
      )
    }
    case 'log':
    case 'stage_output': {
      const msg = typeof p.message === 'string' ? p.message : JSON.stringify(p)
      return <p className="font-mono text-[12px] text-zinc-500 dark:text-zinc-400">{msg}</p>
    }
    case 'approval_decision': {
      const decision = typeof p.decision === 'string' ? p.decision : '?'
      const note = typeof p.note === 'string' && p.note ? ` — ${p.note}` : ''
      return (
        <p className="text-[12px] text-zinc-600 dark:text-zinc-300">
          approval {decision} by {typeof p.user_id === 'string' ? p.user_id : '?'}
          {note}
        </p>
      )
    }
    case 'approval_request':
      return <p className="text-[12px] text-violet-600 dark:text-violet-300">approval requested</p>
    default:
      return <p className="font-mono text-[12px] text-zinc-500">{JSON.stringify(p)}</p>
  }
}

function RunDetail({ projectId, seedId, run }: { projectId: string; seedId: string; run: Run }) {
  const events = useQuery({
    queryKey: ['run-events', run.id],
    queryFn: () => api.seeds.runEvents(projectId, seedId, run.id),
  })
  const approvals = useQuery({
    queryKey: ['run-approvals', run.id],
    queryFn: () => api.seeds.runApprovals(projectId, seedId, run.id),
  })
  const list = events.data?.events ?? []
  const aps = approvals.data?.approvals ?? []
  return (
    <div className="border-t border-zinc-100 bg-zinc-50/60 px-4 py-3 dark:border-zinc-800 dark:bg-zinc-900/40">
      {aps.length > 0 && (
        <div className="mb-3 space-y-1.5">
          {aps.map((a) => (
            <div key={a.id} className="flex flex-wrap items-center gap-2 text-[12px]">
              <StatusChip status={a.status} />
              <span className="text-zinc-500">
                {a.decided_by ? `decided by ${a.decided_by}` : `deadline ${fmt(a.timeout_at)}`}
              </span>
              {a.decision_note && <span className="italic text-zinc-500">« {a.decision_note} »</span>}
              {a.justification && <span className="text-zinc-400">— {a.justification}</span>}
            </div>
          ))}
        </div>
      )}
      {events.isPending && <p className="text-[12px] text-zinc-400">Loading events…</p>}
      {!events.isPending && list.length === 0 && (
        <p className="text-[12px] text-zinc-400">No events recorded.</p>
      )}
      <div className="space-y-2.5">
        {list.map((e) => (
          <div key={e.id} className="flex gap-3">
            <span className="w-[130px] shrink-0 pt-px text-right font-mono text-[10.5px] leading-relaxed text-zinc-400">
              {new Date(e.created_at).toLocaleTimeString()}
            </span>
            <div className="min-w-0 flex-1">
              <span className="mb-0.5 block text-[10.5px] font-semibold uppercase tracking-wider text-zinc-400">
                {e.kind}
              </span>
              {eventBody(e)}
            </div>
          </div>
        ))}
      </div>
    </div>
  )
}

export default function SeedTimeline({ projectId, seedId }: { projectId: string; seedId: string }) {
  const [openRun, setOpenRun] = useState<string | null>(null)
  const { data, isPending } = useQuery({
    queryKey: ['seed-runs', projectId, seedId],
    queryFn: () => api.seeds.runs(projectId, seedId),
    refetchInterval: (q) => {
      const runs = q.state.data?.runs
      return runs?.some((r) => LIVE.includes(r.status)) ? 3000 : false
    },
  })

  const runs = data?.runs ?? []
  // Auto-open the newest live run once (the console's job is to show what
  // is happening right now); a manual choice always wins afterwards.
  const [autoOpened, setAutoOpened] = useState(false)
  useEffect(() => {
    if (autoOpened || runs.length === 0) return
    setAutoOpened(true)
    const live = runs.filter((r) => LIVE.includes(r.status) || r.status === 'awaiting_approval')
    if (live.length > 0) setOpenRun(live[live.length - 1].id)
  }, [runs, autoOpened])

  if (isPending) return null
  if (runs.length === 0) return null

  const byStage = STAGE_ORDER
    .map((stage) => ({ stage, runs: runs.filter((r) => r.stage === stage) }))
    .filter((g) => g.runs.length > 0)

  return (
    <section className="mb-8">
      <h2 className="mb-3 text-[15px] font-semibold">
        Timeline <span className="text-zinc-400">({runs.length} runs)</span>
      </h2>
      <Card className="divide-y divide-zinc-100 dark:divide-zinc-800">
        {byStage.map((g) => (
          <div key={g.stage}>
            {g.runs.map((r) => (
              <div key={r.id}>
                <button
                  className="flex w-full items-center gap-2.5 px-4 py-2.5 text-left transition-colors hover:bg-zinc-50 dark:hover:bg-zinc-800/40"
                  onClick={() => setOpenRun(openRun === r.id ? null : r.id)}
                >
                  <ChevronRight
                    size={13}
                    className={`shrink-0 text-zinc-400 transition-transform ${openRun === r.id ? 'rotate-90' : ''}`}
                  />
                  <span className="w-14 shrink-0 text-[12px] font-semibold">{r.stage}</span>
                  <span className="shrink-0 font-mono text-[11px] text-zinc-400">#{r.attempt}</span>
                  <StatusChip status={r.status} />
                  {r.model && <span className="truncate text-[11px] text-zinc-400">{r.model}</span>}
                  {duration(r) && <span className="shrink-0 text-[11px] text-zinc-400">{duration(r)}</span>}
                  <span className="ml-auto shrink-0 text-[11px] text-zinc-400">{fmt(r.started_at ?? r.created_at)}</span>
                </button>
                {openRun === r.id && <RunDetail projectId={projectId} seedId={seedId} run={r} />}
              </div>
            ))}
          </div>
        ))}
      </Card>
    </section>
  )
}