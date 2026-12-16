import { useAgents } from '../hooks'

/** Each agent of the workstream with the model and skills it runs with. */
export function AgentsPanel({ wsId }: { wsId: string }) {
  const agents = useAgents(wsId)
  const rows = agents.data ?? []
  return (
    <section className="card">
      <h2>Agents</h2>
      {agents.isLoading && <p className="muted">Loading...</p>}
      {!agents.isLoading && rows.length === 0 && <p className="muted">No agents yet.</p>}
      <ul className="plain">
        {rows.map((a) => (
          <li key={a.execution_id} className="agent-row">
            <strong>{a.role}</strong>
            {a.task_id && <> {a.task_id}</>} <span className={`badge s-${a.state}`}>{a.state}</span>
            {a.idle && <> <span className="badge s-paused">idle, reusable</span></>}
            <div className="muted">
              Model: <code>{a.model || 'unknown'}</code>
              {a.model_source === 'override' && ' (override)'}
            </div>
            <div className="muted">Skills: {a.skills.length ? a.skills.join(', ') : 'template default'}</div>
            {a.mcp.length > 0 && <div className="muted">MCP: {a.mcp.join(', ')}</div>}
          </li>
        ))}
      </ul>
    </section>
  )
}
