import { NavLink } from 'react-router-dom'

const TABS: { to: string; label: string; end?: boolean }[] = [
  { to: '', label: 'Overview', end: true },
  { to: '/projects', label: 'Projects' },
  { to: '/agents', label: 'Agents' },
  { to: '/skills', label: 'Skills' },
  { to: '/policies', label: 'Policies' },
  { to: '/routines', label: 'Routines' },
  { to: '/settings', label: 'Settings' },
]

/** Tab navigation for the M1 workspace sections. */
export function WsNav({ slug }: { slug: string }) {
  return (
    <div className="mb-6">
      <nav className="flex gap-1 overflow-x-auto border-b border-zinc-200 dark:border-zinc-800">
        {TABS.map((t) => (
          <NavLink
            key={t.to}
            to={`/w/${slug}${t.to}`}
            end={t.end}
            className={({ isActive }) =>
              `whitespace-nowrap border-b-2 px-3 py-2 text-[13px] font-medium transition-colors ${
                isActive
                  ? 'border-teal-600 text-teal-700 dark:text-teal-300'
                  : 'border-transparent text-zinc-500 hover:text-zinc-700 dark:hover:text-zinc-300'
              }`
            }
          >
            {t.label}
          </NavLink>
        ))}
      </nav>
    </div>
  )
}
