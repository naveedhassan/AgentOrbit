import { useMutation, useQueryClient } from '@tanstack/react-query'
import { api } from '../api'
import { useAgents } from '../hooks'
import { RUNNING_STATES, statusText, stClass } from './status'
import type { AgentMCP } from '../types'

/** How the dock names a server's connection: "github (yours)", "docs (no sign-in)". */
const SOURCE_LABEL: Record<string, string> = {
  yours: 'yours',
  shared: 'shared',
  no_auth: 'no sign-in',
  none: 'not connected',
  not_in_catalog: 'not in catalog',
}

function mcpLabel(m: AgentMCP): string {
  const src = SOURCE_LABEL[m.source]
  return src ? `${m.name} (${src})` : m.name
}

/** Dock "Agents": "N running" with Stop all, then one row per agent with the model and skills it runs with. */
export function AgentsPanel({ wsId }: { wsId: string }) {
  const qc = useQueryClient()
  const agents = useAgents(wsId)
  const rows = agents.data ?? []
  const running = rows.filter((a) => RUNNING_STATES.includes(a.state))
  const refresh = () => {
    qc.invalidateQueries({ queryKey: ['workstream', wsId, 'agents'] })
    qc.invalidateQueries({ queryKey: ['workstream', wsId, 'activity'] })
  }
  // Stop all and Stop use the per-agent interrupt route; there is no bulk route.
  const stopAll = useMutation({
    mutationFn: async () => {
      const results = await Promise.allSettled(running.map((a) => api.interrupt(wsId, a.execution_id)))
      const failed = results.filter((r) => r.status === 'rejected') as PromiseRejectedResult[]
      if (failed.length) throw new Error(`Could not stop ${failed.length} of ${results.length}: ${(failed[0].reason as Error).message}`)
    },
    onSettled: refresh,
  })
  const stopOne = useMutation({ mutationFn: (execId: string) => api.interrupt(wsId, execId), onSettled: refresh })
  const err = (stopAll.error ?? stopOne.error) as Error | null
  return (
    <div>
      <div className="hdr">
        <b>{running.length} running</b>
        <button type="button" className="btn g" disabled={running.length === 0 || stopAll.isPending} onClick={() => stopAll.mutate()}>
          Stop all
        </button>
      </div>
      {err && <p className="error">{err.message}</p>}
      {agents.isLoading && <p className="muted">Loading...</p>}
      {!agents.isLoading && rows.length === 0 && <p className="muted">No agents yet.</p>}
      {rows.map((a) => (
        <div key={a.execution_id} className="row agent-row" data-testid="agent-row">
          <span>
            {a.role}
            {a.task_id && <> · {a.task_id}</>}
            <div className="num">
              Model: <code>{a.model || 'unknown'}</code>
              {a.model_source === 'override' && ' (override)'}
            </div>
            <div className="num">Skills: {a.skills.length ? a.skills.join(', ') : 'template default'}</div>
            {a.mcp.length > 0 && <div className="num">MCP: {a.mcp.map(mcpLabel).join(', ')}</div>}
            {a.error && (
              <div className="num error agent-error" data-testid="agent-error">
                {a.error}
              </div>
            )}
            <div className="num">
              <a href={`/chat/${a.execution_id}`}>Open run</a>
              {RUNNING_STATES.includes(a.state) && (
                <>
                  {' · '}
                  <button type="button" className="link-btn" disabled={stopOne.isPending} onClick={() => stopOne.mutate(a.execution_id)}>
                    Stop
                  </button>
                </>
              )}
            </div>
          </span>
          <span>
            <span className={`st ${stClass(a.state)}`}>{statusText(a.state)}</span>
            {a.idle && (
              <>
                {' '}
                <span className="st td">idle, reusable</span>
              </>
            )}
          </span>
        </div>
      ))}
    </div>
  )
}
