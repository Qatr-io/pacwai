import { useState } from 'react'
import { Button, Card } from '@heroui/react'
import { Boxes } from 'lucide-react'
import { useNavigate } from 'react-router-dom'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { api } from '../api'
import { useTheme } from '../lib/theme'
import { ErrorBanner, Field } from '../components/ui'
import { Moon, Sun } from 'lucide-react'

export default function LoginPage() {
  const [mode, setMode] = useState<'login' | 'register'>('login')
  const [email, setEmail] = useState('')
  const [password, setPassword] = useState('')
  const [displayName, setDisplayName] = useState('')
  const [error, setError] = useState('')
  const { theme, toggle } = useTheme()
  const navigate = useNavigate()
  const qc = useQueryClient()

  const mutation = useMutation({
    mutationFn: (data: { email: string; password: string; display_name: string }) =>
      mode === 'login'
        ? api.login({ email: data.email, password: data.password })
        : api.register(data),
    onSuccess: () => {
      qc.invalidateQueries()
      navigate('/')
    },
    onError: (e) => setError(e instanceof Error ? e.message : 'Request failed'),
  })

  const submit = (e: React.FormEvent) => {
    e.preventDefault()
    setError('')
    mutation.mutate({ email, password, display_name: displayName })
  }

  return (
    <div className="relative flex min-h-screen items-center justify-center overflow-hidden">
      <div aria-hidden="true" className="pointer-events-none absolute inset-0">
        <div className="absolute top-1/4 -right-24 h-[480px] w-[480px] rounded-full bg-teal-400/10 blur-[140px]" />
        <div className="absolute -bottom-24 -left-24 h-[420px] w-[520px] rounded-full bg-lime-400/8 blur-[130px]" />
      </div>

      <div className="absolute right-6 top-6 z-20">
        <Button
          variant="secondary"
          size="sm"
          isIconOnly
          onPress={toggle}
          aria-label="Toggle theme"
          className="rounded-xl border border-zinc-200 bg-white/80 shadow-sm backdrop-blur-md dark:border-zinc-700/80 dark:bg-zinc-900/80"
        >
          {theme === 'dark' ? <Sun size={16} className="text-amber-400" /> : <Moon size={16} />}
        </Button>
      </div>

      <div className="relative z-10 w-full max-w-md px-4">
        <Card className="rounded-3xl border border-zinc-200/90 bg-white/95 px-9 py-11 shadow-2xl shadow-teal-500/10 backdrop-blur-2xl dark:border-zinc-700/80 dark:bg-zinc-900/95">
          <div className="mb-8 text-center">
            <div className="mb-3 flex items-center justify-center gap-2.5">
              <div className="grid h-10 w-10 place-items-center overflow-hidden rounded-xl bg-teal-600 shadow-[0_0_16px_rgba(20,184,166,0.3)]">
                <Boxes size={20} className="text-white" />
              </div>
              <h1 className="font-heading text-2xl font-extrabold tracking-tight">pacwai</h1>
            </div>
            <p className="text-[14.5px] font-medium text-zinc-500 dark:text-zinc-400">
              {mode === 'login'
                ? 'Sign in to your control plane'
                : 'Create your account'}
            </p>
          </div>

          <ErrorBanner message={error} />

          <form onSubmit={submit} className="mt-6 space-y-4">
            <Field label="Email">
              <input
                className="pw-input"
                type="email"
                autoComplete="email"
                value={email}
                onChange={(e) => setEmail(e.target.value)}
                placeholder="you@company.com"
                required
              />
            </Field>
            {mode === 'register' && (
              <Field label="Display name">
                <input
                  className="pw-input"
                  value={displayName}
                  onChange={(e) => setDisplayName(e.target.value)}
                  placeholder="Ada Lovelace"
                />
              </Field>
            )}
            <Field label="Password">
              <input
                className="pw-input"
                type="password"
                autoComplete={mode === 'login' ? 'current-password' : 'new-password'}
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                placeholder="••••••••"
                required
                minLength={8}
              />
            </Field>
            <Button type="submit" size="lg" className="w-full" isPending={mutation.isPending}>
              {mutation.isPending ? '…' : mode === 'login' ? 'Sign in' : 'Create account'}
            </Button>
          </form>

          <p className="mt-6 text-center text-[13px] text-zinc-500">
            {mode === 'login' ? (
              <>
                No account yet?{' '}
                <button className="font-semibold text-teal-700 dark:text-teal-300" onClick={() => { setMode('register'); setError('') }}>
                  Register
                </button>
              </>
            ) : (
              <>
                Already registered?{' '}
                <button className="font-semibold text-teal-700 dark:text-teal-300" onClick={() => { setMode('login'); setError('') }}>
                  Sign in
                </button>
              </>
            )}
          </p>
          <p className="mt-2 text-center text-[11.5px] text-zinc-400 dark:text-zinc-500">
            {mode === 'register'
              ? 'The first account registered becomes the instance admin.'
              : 'Single sign-on is coming in M3.'}
          </p>
        </Card>
      </div>
    </div>
  )
}
