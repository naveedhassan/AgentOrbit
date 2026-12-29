import { useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { api } from '../api'
import { useNotifications } from '../hooks'

const LABEL: Record<string, string> = {
  ask_user: 'Question',
  ask_lead: 'Question',
  approval: 'Approval',
  pr_ready: 'PR ready',
  automation_approval: 'Automation',
}

/** Bell with the count of unacknowledged notifications and a list to dismiss them. */
export function NotificationBell({ wsId }: { wsId: string }) {
  const [open, setOpen] = useState(false)
  const qc = useQueryClient()
  const { data } = useNotifications(wsId)
  const ack = useMutation({
    mutationFn: (id?: number) => api.ackNotifications(wsId, id),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['workstream', wsId, 'notifications'] }),
  })
  const items = data ?? []
  return (
    <div className="notif">
      <button
        className="btn g"
        aria-label={`Notifications (${items.length})`}
        aria-expanded={open}
        onClick={() => setOpen(!open)}
      >
        <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true"><path d="M6 8a6 6 0 0 1 12 0c0 7 3 9 3 9H3s3-2 3-9" /><path d="M10.3 21a1.94 1.94 0 0 0 3.4 0" /></svg>{items.length > 0 && <span className="badge" data-testid="notif-count">{items.length}</span>}
      </button>
      {open && (
        <div className="card notif-list" role="region" aria-label="Notifications">
          {items.length === 0 ? (
            <p className="muted">Nothing needs you.</p>
          ) : (
            <>
              <ul className="plain">
                {items.map((n) => (
                  <li key={n.id} data-testid="notif-item">
                    <span className="badge">{LABEL[n.kind] ?? n.kind}</span> <strong>{n.title}</strong>
                    {n.body && <p>{n.body}</p>}
                    <button className="btn g" onClick={() => ack.mutate(n.id)} disabled={ack.isPending}>
                      Dismiss
                    </button>
                  </li>
                ))}
              </ul>
              <button className="btn g" onClick={() => ack.mutate(undefined)} disabled={ack.isPending}>
                Dismiss all
              </button>
            </>
          )}
        </div>
      )}
    </div>
  )
}
