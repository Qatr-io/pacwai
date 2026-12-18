import { useState } from 'react'
import { Button } from '@heroui/react'
import { Modal } from './Modal'
import {
  Boxes,
  KeyRound,
  LayoutGrid,
  LogOut,
  Moon,
  Shield,
  Sun,
} from 'lucide-react'
import { NavLink, Outlet, useNavigate } from 'react-router-dom'
import { useQueryClient } from '@tanstack/react-query'
import { api, type User, type WorkspaceWithRole } from '../api'
import { useTheme } from '../lib/theme'

function NavItem({
  to,
  icon,
  label,
  end,
}: {
  to: string
  icon: React.ReactNode
  label: string
  end?: boolean
}) {
  return (
    <NavLink
      to={to}
      end={end}
      className={({ isActive }) =>
        `flex items-center gap-2.5 rounded-xl px-3 py-2 text-[13.5px] font-medium transition-colors ${
          isActive
            ? 'bg-teal-500/10 text-teal-700 dark:text-teal-300'
            : 'text-zinc-600 hover:bg-zinc-200/60 dark:text-zinc-400 dark:hover:bg-zinc-800/60'
        }`
      }
    >
      <span className="shrink-0">{icon}</span>
      <span className="truncate">{label}</span>
    </NavLink>
  )
}

export default function Layout({
  user,
  workspaces,
  children,
}: {
  user: User
  workspaces: WorkspaceWithRole[]
  children?: React.ReactNode
}) {
  const { theme, toggle } = useTheme()
  const navigate = useNavigate()
  const qc = useQueryClient()
  const [logoutOpen, setLogoutOpen] = useState(false)

  const logout = async () => {
    await api.logout()
    qc.clear()
    navigate('/login')
  }

  return (
    <div className="flex min-h-screen">
      <aside className="fixed inset-y-0 left-0 z-20 flex w-64 flex-col border-r border-zinc-200 bg-white dark:border-zinc-800 dark:bg-zinc-900">
        {/* Brand */}
        <div className="flex items-center gap-2.5 px-5 pt-5 pb-4">
          <div className="grid h-8 w-8 place-items-center rounded-lg bg-teal-600 text-white shadow-[0_0_14px_rgba(13,148,136,0.35)]">
            <Boxes size={17} />
          </div>
          <span className="font-heading text-[17px] font-bold tracking-tight">pacwai</span>
        </div>

        <nav className="flex-1 space-y-4 overflow-y-auto px-3 pb-4">
          <div>
            <p className="px-3 pb-1.5 pt-2 text-[11px] font-semibold uppercase tracking-wider text-zinc-400 dark:text-zinc-500">
              Workspaces
            </p>
            <div className="space-y-0.5">
              <NavItem to="/" icon={<LayoutGrid size={15} />} label="Overview" end />
              {workspaces.map((w) => (
                <NavItem
                  key={w.workspace.id}
                  to={`/w/${w.workspace.slug}`}
                  icon={<Boxes size={15} />}
                  label={w.workspace.name}
                />
              ))}
              {user.org_role === 'admin' && (
                <NavItem to="/admin" icon={<Shield size={15} />} label="Instance admin" />
              )}
            </div>
          </div>
          <div>
            <p className="px-3 pb-1.5 pt-2 text-[11px] font-semibold uppercase tracking-wider text-zinc-400 dark:text-zinc-500">
              Account
            </p>
            <div className="space-y-0.5">
              <NavItem to="/profile" icon={<KeyRound size={15} />} label="Profile & tokens" />
            </div>
          </div>
        </nav>

        {/* User footer */}
        <div className="border-t border-zinc-200 p-3 dark:border-zinc-800">
          <div className="flex items-center gap-2.5 px-2 py-1.5">
            <div className="grid h-8 w-8 shrink-0 place-items-center rounded-full bg-teal-500/15 text-[13px] font-semibold text-teal-700 dark:text-teal-300">
              {(user.display_name || user.email).slice(0, 1).toUpperCase()}
            </div>
            <div className="min-w-0 flex-1">
              <p className="truncate text-[13px] font-medium">{user.display_name || user.email}</p>
              <p className="truncate text-[11.5px] text-zinc-500">{user.email}</p>
            </div>
            <button
              onClick={toggle}
              aria-label="Toggle theme"
              className="rounded-lg p-1.5 text-zinc-500 hover:bg-zinc-200/60 dark:hover:bg-zinc-800/60"
            >
              {theme === 'dark' ? <Sun size={15} /> : <Moon size={15} />}
            </button>
            <button
              onClick={() => setLogoutOpen(true)}
              aria-label="Sign out"
              className="rounded-lg p-1.5 text-zinc-500 hover:bg-zinc-200/60 dark:hover:bg-zinc-800/60"
            >
              <LogOut size={15} />
            </button>
          </div>
        </div>
      </aside>

      <main className="ml-64 flex-1 px-8 py-8">
        {children ?? <Outlet />}
      </main>

      <Modal isOpen={logoutOpen} onClose={() => setLogoutOpen(false)} title="Sign out">
        <p className="text-sm text-zinc-600 dark:text-zinc-400">
          End your session on this device?
        </p>
        <div className="mt-5 flex justify-end gap-2">
          <Button variant="secondary" size="sm" onPress={() => setLogoutOpen(false)}>
            Cancel
          </Button>
          <Button size="sm" onPress={logout}>
            Sign out
          </Button>
        </div>
      </Modal>
    </div>
  )
}
