import { useState } from 'react'
import { Link, Route, Routes, useLocation } from 'react-router-dom'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { api, ApiError } from './api'
import { EmptyState, LoginPage } from './pages'
import { ReviewInboxPage } from './workspace/ReviewInboxPage'
import { HostsPage } from './workspace/HostsPage'
import { WorkspacePage } from './workspace/WorkspacePage'
import { Sidebar } from './Sidebar'
import { SetupWizard } from './SetupWizard'

export function App() {
  const qc = useQueryClient()
  const [creating, setCreating] = useState(false)
  const { pathname } = useLocation()
  // Session probe: the list endpoint answers 401 without a valid cookie.
  const probe = useQuery({
    queryKey: ['workstreams'],
    queryFn: api.workstreams,
    retry: false,
  })
  if (probe.isLoading) return <p className="muted center">Loading...</p>
  if (probe.error instanceof ApiError && probe.error.status === 401) {
    return <LoginPage onLoggedIn={() => qc.invalidateQueries({ queryKey: ['workstreams'] })} />
  }
  const signOut = async () => {
    await api.logout()
    qc.clear()
    location.assign('/app/')
  }
  const flush = pathname.startsWith('/workstreams/')
  return (
    <div className="app">
      <Sidebar onNew={() => setCreating(true)} onSignOut={signOut} />
      <div className="mbar">
        <Link to="/" className="logo">
          AgentOrbit
        </Link>
        <button type="button" onClick={() => setCreating(true)}>
          + New workstream
        </button>
        <Link to="/reviews">Reviews</Link>
        <Link to="/hosts">Hosts</Link>
        <a href="/dashboard">Executions</a>
        <button type="button" onClick={signOut}>
          Sign out
        </button>
      </div>
      <div className={flush ? 'view flush' : 'view'}>
        <Routes>
          <Route path="/" element={<EmptyState onNew={() => setCreating(true)} />} />
          <Route path="/reviews" element={<ReviewInboxPage />} />
          <Route path="/hosts" element={<HostsPage />} />
          <Route path="/workstreams/:id/:panel?" element={<WorkspacePage />} />
        </Routes>
      </div>
      {creating && <SetupWizard onCancel={() => setCreating(false)} />}
    </div>
  )
}
