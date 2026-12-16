import { useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { api } from '../api'
import { useActivity } from '../hooks'

/** Full feed, newest first; each row opens to show its summary. */
export function ActivityPanel({ wsId }: { wsId: string }) {
  const qc = useQueryClient()
  const feed = useActivity(wsId)
  const [open, setOpen] = useState<Set<number>>(new Set())
  const interrupt = useMutation({
    mutationFn: (execId: string) => api.interrupt(wsId, execId),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['workstream', wsId, 'activity'] }),
  })
  const rows = feed.data ?? []
  // Offer interrupt on the latest row of each agent only.
  const latest = new Map<string, number>()
  for (const a of rows) if (a.execution_id && !latest.has(a.execution_id)) latest.set(a.execution_id, a.id)
  const toggle = (id: number) =>
    setOpen((prev) => {
      const next = new Set(prev)
      if (!next.delete(id)) next.add(id)
      return next
    })
  return (
    <section className="card">
      <h2>Activity</h2>
      {feed.isLoading && <p className="muted">Loading...</p>}
      {!feed.isLoading && rows.length === 0 && <p className="muted">No activity yet.</p>}
      <ul className="plain">
        {rows.map((a) => (
          <li key={a.id}>
            <button className="link-btn" aria-expanded={open.has(a.id)} onClick={() => toggle(a.id)}>
              {open.has(a.id) ? '▾' : '▸'} {a.name || a.kind}
            </button>{' '}
            <span className="badge">{a.role || 'system'}</span> <span className="muted">{a.kind}</span>
            {open.has(a.id) && (
              <div className="activity-detail">
                <pre>{a.summary || '(no details)'}</pre>
                {a.execution_id && latest.get(a.execution_id) === a.id && (
                  <button className="btn ghost" disabled={interrupt.isPending} onClick={() => interrupt.mutate(a.execution_id)}>
                    Interrupt agent
                  </button>
                )}
              </div>
            )}
          </li>
        ))}
      </ul>
      {interrupt.isError && <p className="error">{(interrupt.error as Error).message}</p>}
    </section>
  )
}
