import { useEffect, useState } from 'react'
import { Link, Route, Routes, useLocation, useNavigate } from 'react-router-dom'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { api, ApiError } from './api'
import { EmptyState, LoginPage } from './pages'
import { ReviewInboxPage } from './workspace/ReviewInboxPage'
import { HostsPage } from './workspace/HostsPage'
import { FactoriesPage } from './factories/FactoriesPage'
import { ConnectorsPage } from './connectors/ConnectorsPage'
import { useMe } from './hooks'
import { WorkspacePage } from './workspace/WorkspacePage'
import { Sidebar } from './Sidebar'
import { SetupWizard } from './SetupWizard'

export function App() {
  const qc = useQueryClient()
  const [creating, setCreating] = useState(false)
  const { pathname, search, state } = useLocation()
  const nav = useNavigate()
  // "Back to the new workstream" on the Connectors page (connectors/wizardReturn.ts) comes back
  // with this state: reopen the wizard once, then drop the state so a reload doesn't.
  const reopenWizard = (state as { newWorkstream?: boolean } | null)?.newWorkstream === true
  useEffect(() => {
    if (!reopenWizard) return
    setCreating(true)
    nav(pathname + search, { replace: true, state: null })
  }, [reopenWizard, nav, pathname, search])
  // Below 900px the sidebar is a drawer. It remembers the path it was opened on, so it closes
  // by itself when the route changes.
  const [navOpenAt, setNavOpenAt] = useState<string | null>(null)
  const navOpen = navOpenAt === pathname
  const isAdmin = useMe().data?.is_admin === true
  const setNavOpen = (open: boolean) => setNavOpenAt(open ? pathname : null)
  // Session probe: the list endpoint answers 401 without a valid cookie.
  const probe = useQuery({
    queryKey: ['workstreams'],
    queryFn: api.workstreams,
    retry: false,
  })
  if (probe.isLoading) return <p className="muted center">Loading...</p>
  if (probe.error instanceof ApiError && probe.error.status === 401) {
    return (
      <LoginPage
        onLoggedIn={() => {
          qc.invalidateQueries({ queryKey: ['workstreams'] })
          qc.invalidateQueries({ queryKey: ['me'] })
        }}
      />
    )
  }
  const signOut = async () => {
    await api.logout()
    qc.clear()
    location.assign('/app/')
  }
  const flush = pathname.startsWith('/workstreams/')
  return (
    <div className={navOpen ? 'app nav-open' : 'app'}>
      <Sidebar onNew={() => setCreating(true)} onSignOut={signOut} />
      {navOpen && <button type="button" className="scrim" aria-label="Close menu" onClick={() => setNavOpen(false)} />}
      <div className="mbar">
        <button type="button" className="menu" aria-expanded={navOpen} aria-controls="sidebar" onClick={() => setNavOpen(!navOpen)}>
          Menu
        </button>
        <Link to="/" className="logo">
          AgentOrbit
        </Link>
        <button type="button" onClick={() => setCreating(true)}>
          + New workstream
        </button>
        <Link to="/reviews">Reviews</Link>
        <Link to="/connectors">Connectors</Link>
        <Link to="/factories">Factories</Link>
        {isAdmin && <Link to="/hosts">Hosts</Link>}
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
          <Route path="/connectors/:tab?" element={<ConnectorsPage />} />
          <Route path="/factories/:id?" element={<FactoriesPage />} />
          <Route path="/workstreams/:id/:panel?" element={<WorkspacePage />} />
        </Routes>
      </div>
      {creating && <SetupWizard onCancel={() => setCreating(false)} />}
    </div>
  )
}
