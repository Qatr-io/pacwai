import { useEffect } from 'react'
import { Navigate, Route, Routes } from 'react-router-dom'
import { useQuery } from '@tanstack/react-query'
import { api, ApiError } from './api'
import { MeProvider } from './lib/hooks'
import Layout from './components/Layout'
import LoginPage from './pages/Login'
import OverviewPage from './pages/Overview'
import WorkspacePage from './pages/Workspace'
import TeamsPage from './pages/Teams'
import TeamPage from './pages/Team'
import ProfilePage from './pages/Profile'
import InstancePage from './pages/Instance'

function RequireAuth({ children }: { children: React.ReactNode }) {
  const { data, isError } = useQuery({
    queryKey: ['me'],
    queryFn: api.me,
    retry: (count, err) => {
      // 401 = not logged in: do not retry, redirect to login.
      if (err instanceof ApiError && err.status === 401) return false
      return count < 1
    },
  })

  useEffect(() => {
    if (isError && !data) {
      window.location.assign('/login')
    }
  }, [isError, data])

  if (isError || !data) {
    return (
      <div className="grid min-h-screen place-items-center text-sm text-zinc-500">
        Loading…
      </div>
    )
  }
  return (
    <MeProvider value={data}>
      <Layout user={data.user} workspaces={data.workspaces}>
        {children}
      </Layout>
    </MeProvider>
  )
}

export default function App() {
  return (
    <Routes>
      <Route path="/login" element={<LoginPage />} />
      <Route path="/" element={<RequireAuth><OverviewPage /></RequireAuth>} />
      <Route path="/w/:slug" element={<RequireAuth><WorkspacePage /></RequireAuth>} />
      <Route path="/w/:slug/teams" element={<RequireAuth><TeamsPage /></RequireAuth>} />
      <Route path="/w/:slug/teams/:teamId" element={<RequireAuth><TeamPage /></RequireAuth>} />
      <Route path="/profile" element={<RequireAuth><ProfilePage /></RequireAuth>} />
      <Route path="/admin" element={<RequireAuth><InstancePage /></RequireAuth>} />
      <Route path="*" element={<Navigate to="/" replace />} />
    </Routes>
  )
}
