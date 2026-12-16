import { Link, Route, Routes } from 'react-router-dom'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { api, ApiError } from './api'
import { LoginPage, WorkstreamListPage } from './pages'
import { ReviewInboxPage } from './workspace/ReviewInboxPage'
import { HostsPage } from './workspace/HostsPage'
import { WorkspacePage } from './workspace/WorkspacePage'

export function App() {
  const qc = useQueryClient()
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
  return (
    <>
      <nav>
        <Link to="/" className="brand">
          AgentOrbit
        </Link>
        <span>
          <Link to="/">Workstreams</Link>
          <Link to="/reviews">Reviews</Link>
          <Link to="/hosts">Hosts</Link>
          <a href="/dashboard">Executions</a>
          <button
            className="link"
            onClick={async () => {
              await api.logout()
              qc.clear()
              location.assign('/app/')
            }}
          >
            Sign out
          </button>
        </span>
      </nav>
      <Routes>
        <Route path="/" element={<WorkstreamListPage />} />
        <Route path="/reviews" element={<ReviewInboxPage />} />
        <Route path="/hosts" element={<HostsPage />} />
        <Route path="/workstreams/:id/:panel?" element={<WorkspacePage />} />
      </Routes>
    </>
  )
}
