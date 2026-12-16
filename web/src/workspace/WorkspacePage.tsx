import type { ReactNode } from 'react'
import { Link, Navigate, useParams, useSearchParams } from 'react-router-dom'
import { useWorkstream, useWorkstreamEvents } from '../hooks'
import { WorkstreamPage } from '../pages'
import { ActivityPanel } from './ActivityPanel'
import { AgentsPanel } from './AgentsPanel'
import { BoardPanel } from './BoardPanel'
import { AutomationsPanel } from './AutomationsPanel'
import { ChatPanel } from './ChatPanel'
import { PRPanel } from './PRPanel'
import { NotificationBell } from './NotificationBell'
import { SettingsPanel } from './SettingsPanel'
import { SidePanel } from './SidePanel'

type Render = (wsId: string) => ReactNode

/** Panel registry: the URL segment after the workstream id picks one. */
export const PANELS: { key: string; label: string; render: Render }[] = [
  { key: 'chat', label: 'Chat', render: (id) => <ChatPanel wsId={id} /> },
  { key: 'overview', label: 'Overview', render: () => <WorkstreamPage /> },
  { key: 'board', label: 'Board', render: (id) => <BoardPanel wsId={id} /> },
  { key: 'agents', label: 'Agents', render: (id) => <AgentsPanel wsId={id} /> },
  { key: 'activity', label: 'Activity', render: (id) => <ActivityPanel wsId={id} /> },
  { key: 'prs', label: 'PRs', render: (id) => <PRPanel wsId={id} /> },
  { key: 'automations', label: 'Automations', render: (id) => <AutomationsPanel wsId={id} /> },
  { key: 'settings', label: 'Settings', render: (id) => <SettingsPanel wsId={id} /> },
]

export function WorkspacePage() {
  const { id = '', panel = 'chat' } = useParams()
  const [search] = useSearchParams()
  useWorkstreamEvents(id)
  const ws = useWorkstream(id)
  if (ws.isError) return <Navigate to="/" replace />
  const current = PANELS.find((p) => p.key === panel)
  if (!current) return <Navigate to={`/workstreams/${id}`} replace />
  // ?side=chat keeps a chat beside any panel except chat itself.
  const side = search.get('side') === 'chat' && current.key !== 'chat'
  const body = current.render(id)
  return (
    <div className="workspace">
      <header className="ws-head">
        <h1>{ws.data?.title ?? 'Workstream'}</h1>
        {ws.data && <span className={`badge s-${ws.data.state}`}>{ws.data.state}</span>}
        <NotificationBell wsId={id} />
        <div className="tabs" role="tablist" aria-label="Workspace panels">
          {PANELS.map((p) => (
            <Link
              key={p.key}
              to={`/workstreams/${id}/${p.key}${side ? '?side=chat' : ''}`}
              role="tab"
              aria-selected={p.key === current.key}
              className={p.key === current.key ? 'tab active' : 'tab'}
            >
              {p.label}
            </Link>
          ))}
          {current.key !== 'chat' && (
            <Link
              className="tab side-toggle"
              to={`/workstreams/${id}/${current.key}${side ? '' : '?side=chat'}`}
            >
              {side ? 'Hide side chat' : 'Chat beside'}
            </Link>
          )}
        </div>
      </header>
      <div className="ws-body">{side ? <SidePanel wsId={id}>{body}</SidePanel> : body}</div>
    </div>
  )
}
