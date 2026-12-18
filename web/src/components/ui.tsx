import { AlertCircle, Check } from 'lucide-react'

export function ErrorBanner({ message }: { message: string }) {
  if (!message) return null
  return (
    <div className="flex items-start gap-2.5 rounded-xl border border-red-300/60 bg-red-50 px-3.5 py-2.5 text-[13px] font-medium text-red-700 dark:border-red-900/50 dark:bg-red-950/40 dark:text-red-300">
      <AlertCircle size={15} className="mt-0.5 shrink-0" />
      <span>{message}</span>
    </div>
  )
}

export function Field({
  label,
  children,
}: {
  label: string
  children: React.ReactNode
}) {
  return (
    <div>
      <label className="pw-label">{label}</label>
      {children}
    </div>
  )
}

export function Spinner() {
  return (
    <div className="flex items-center gap-2 text-sm text-zinc-500">
      <span className="h-4 w-4 animate-spin rounded-full border-2 border-zinc-300 border-t-teal-600" />
      Loading…
    </div>
  )
}

export function Empty({ text }: { text: string }) {
  return (
    <div className="flex flex-col items-center gap-1 rounded-2xl border border-dashed border-zinc-300 py-10 text-sm text-zinc-500 dark:border-zinc-700">
      <Check size={16} className="text-zinc-400" />
      {text}
    </div>
  )
}

export function RoleChip({ role }: { role: string }) {
  const admin = role === 'admin'
  return (
    <span
      className={`rounded-md px-1.5 py-0.5 text-[11px] font-semibold ${
        admin
          ? 'bg-teal-500/10 text-teal-700 dark:text-teal-300'
          : 'bg-zinc-200/70 text-zinc-600 dark:bg-zinc-800 dark:text-zinc-400'
      }`}
    >
      {role}
    </span>
  )
}
