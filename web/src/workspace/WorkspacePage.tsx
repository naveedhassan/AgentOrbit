import { useEffect, useState, type ReactNode } from 'react'
import { Link, Navigate, useNavigate, useParams, useSearchParams } from 'react-router-dom'
import { useWorkstream, useWorkstreamEvents } from '../hooks'
import { FileList, FileViewer } from '../FilesTab'
import { AgentsPanel } from './AgentsPanel'
import { AutomationsPanel } from './AutomationsPanel'
import { ChatPanel } from './ChatPanel'
import { NotificationBell } from './NotificationBell'
import { PRPage } from './PRPage'
import { PRPanel } from './PRPanel'
import { SettingsPanel } from './SettingsPanel'
import { TasksPanel } from './TasksPanel'

type Render = (wsId: string) => ReactNode

/** Dock tabs, in the mockup's order. The URL segment after the workstream id picks one. */
export const DOCK_TABS: { key: string; label: string }[] = [
  { key: 'tasks', label: 'Tasks' },
  { key: 'agents', label: 'Agents' },
  { key: 'prs', label: 'PRs' },
  { key: 'files', label: 'Files' },
  { key: 'automations', label: 'Automations' },
  { key: 'settings', label: 'Settings' },
]

/** Old panel keys keep working: where they land now. */
const LEGACY: Record<string, string> = {
  chat: 'tasks',
  overview: 'tasks',
  board: 'tasks?view=board',
  activity: 'tasks',
}

const qs = (p: Record<string, string | number | undefined>) => {
  const s = new URLSearchParams()
  for (const [k, v] of Object.entries(p)) if (v) s.set(k, String(v))
  const out = s.toString()
  return out ? `?${out}` : ''
}

export function WorkspacePage() {
  const { id = '' } = useParams()
  // Keyed by id so the opened PR tabs reset when another workstream is picked.
  return <Workspace key={id} id={id} />
}

function Workspace({ id }: { id: string }) {
  const { panel = 'tasks' } = useParams()
  const [search] = useSearchParams()
  const nav = useNavigate()
  useWorkstreamEvents(id)
  const ws = useWorkstream(id)
  const pr = Number(search.get('pr')) || 0
  const file = search.get('file') ?? ''
  const view = search.get('view') ?? ''
  const [opened, setOpened] = useState<number[]>(pr ? [pr] : [])
  useEffect(() => {
    if (pr) setOpened((o) => (o.includes(pr) ? o : [...o, pr]))
  }, [pr])
  if (ws.isError) return <Navigate to="/" replace />
  if (panel in LEGACY) return <Navigate to={`/workstreams/${id}/${LEGACY[panel]}`} replace />
  const current = DOCK_TABS.find((t) => t.key === panel)
  if (!current) return <Navigate to={`/workstreams/${id}`} replace />
  const base = `/workstreams/${id}/${current.key}`
  const prTabs = pr && !opened.includes(pr) ? [...opened, pr] : opened
  const dock: Record<string, Render> = {
    tasks: (w) => <TasksPanel wsId={w} />,
    agents: (w) => <AgentsPanel wsId={w} />,
    prs: (w) => <PRPanel wsId={w} />,
    files: (w) => <FileList wsId={w} selected={file || null} onOpen={(p) => nav(`/workstreams/${w}/files${qs({ file: p })}`)} />,
    automations: (w) => <AutomationsPanel wsId={w} />,
    settings: (w) => <SettingsPanel wsId={w} />,
  }
  const onChat = !pr && !file
  return (
    <div className="ws">
      <div className="chat">
        <div className="top">
          <h1>{ws.data?.title ?? 'Workstream'}</h1>
          <div role="tablist" aria-label="Main views" style={{ display: 'contents' }}>
            <Link to={`${base}${qs({ view: current.key === 'tasks' ? view : '' })}`} role="tab" aria-selected={onChat} className="tab">
              Orchestrator
            </Link>
            {prTabs.map((n) => (
              <Link key={n} to={`${base}${qs({ pr: n })}`} role="tab" aria-selected={pr === n} className="tab">
                PR #{n}
              </Link>
            ))}
            {file && (
              <Link to={`/workstreams/${id}/files${qs({ file })}`} role="tab" aria-selected className="tab">
                {file.split('/').pop()}
              </Link>
            )}
          </div>
          <div className="right">
            {ws.data && <span className={`st badge s-${ws.data.state}`}>{ws.data.state}</span>}
            <NotificationBell wsId={id} />
          </div>
        </div>
        {pr ? (
          <div className="main-pane">
            <PRPage wsId={id} number={pr} />
          </div>
        ) : file ? (
          <div className="main-pane fileview">
            <FileViewer wsId={id} path={file} />
          </div>
        ) : (
          <ChatPanel wsId={id} />
        )}
      </div>
      <aside className="dock" aria-label="Dock">
        <div className="dt" role="tablist" aria-label="Workspace panels">
          {DOCK_TABS.map((t) => (
            <Link
              key={t.key}
              to={`/workstreams/${id}/${t.key}${qs({ pr, file, view: t.key === 'tasks' ? view : '' })}`}
              role="tab"
              aria-selected={t.key === current.key}
            >
              {t.label}
            </Link>
          ))}
        </div>
        <div className="dp" role="tabpanel" aria-label={current.label}>
          {dock[current.key](id)}
        </div>
      </aside>
    </div>
  )
}
