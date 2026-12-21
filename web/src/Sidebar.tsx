import { Link, matchPath, NavLink, useLocation } from 'react-router-dom'
import { useMe, useWaiting, useWorkstreams } from './hooks'
import type { Workstream } from './types'

/**
 * One workstream in the sidebar. The dot is amber (.w) when the workstream is
 * paused or something waits on the user (questions, tool gates, tasks in review),
 * and red (.f) when its lead failed.
 */
function WsItem({ w, active }: { w: Workstream; active: boolean }) {
  const waiting = useWaiting(w.id)
  const count = (waiting.data?.approvals.length ?? 0) + (waiting.data?.in_review.length ?? 0)
  const attention = w.state === 'paused' || w.state === 'failed' || count > 0
  return (
    <Link
      to={`/workstreams/${w.id}`}
      className={`it${active ? ' on' : ''}${w.state === 'archived' ? ' dim' : ''}`}
      aria-current={active ? 'page' : undefined}
      title={
        w.state === 'failed' ? 'Lead failed' : attention ? (count > 0 ? `${count} waiting on you` : 'Paused') : undefined
      }
    >
      <span className={w.state === 'failed' ? 'dot f' : attention ? 'dot w' : 'dot'} aria-hidden="true" />
      {w.title}
    </Link>
  )
}

/** Left rail on every logged-in page (the mockup's .sb). */
export function Sidebar({ onNew, onSignOut }: { onNew: () => void; onSignOut: () => void }) {
  const { pathname } = useLocation()
  const { data, isLoading } = useWorkstreams()
  const isAdmin = useMe().data?.is_admin === true
  const activeId = matchPath('/workstreams/:id/*', pathname)?.params.id
  // Automations are per workstream: inside one, jump to its Automations tab; otherwise the
  // closest existing page is the executions dashboard (there is no global automations page).
  const automations = activeId ? `/workstreams/${activeId}/automations` : null
  return (
    <aside className="sb" id="sidebar" aria-label="Navigation">
      <Link to="/" className="logo">
        AgentOrbit
      </Link>
      <button type="button" className="it" onClick={onNew}>
        + New workstream
      </button>
      <a className="it" href="/dashboard">
        Executions
      </a>
      {automations ? (
        <Link className="it" to={automations}>
          Automations
        </Link>
      ) : (
        <a className="it" href="/dashboard">
          Automations
        </a>
      )}
      <NavLink className={({ isActive }) => `it${isActive ? ' on' : ''}`} to="/reviews">
        Reviews
      </NavLink>
      <NavLink className={({ isActive }) => `it${isActive ? ' on' : ''}`} to="/connectors">
        Connectors
      </NavLink>
      <NavLink className={({ isActive }) => `it${isActive ? ' on' : ''}`} to="/factories">
        Factories
      </NavLink>
      {isAdmin && (
        <NavLink className={({ isActive }) => `it${isActive ? ' on' : ''}`} to="/hosts">
          Hosts
        </NavLink>
      )}
      <div className="hd">Workstreams</div>
      {isLoading && <div className="none">Loading...</div>}
      {!isLoading && (data ?? []).length === 0 && <div className="none">None yet</div>}
      {(data ?? []).map((w) => (
        <WsItem key={w.id} w={w} active={w.id === activeId} />
      ))}
      <div className="grow" />
      <button type="button" className="it" onClick={onSignOut}>
        Sign out
      </button>
    </aside>
  )
}
