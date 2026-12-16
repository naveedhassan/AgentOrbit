import { Link } from 'react-router-dom'
import { useQuery } from '@tanstack/react-query'
import { api } from '../api'
import { prBadge } from './PRPanel'

/** Pull requests awaiting review across all of the user's workstreams. */
export function ReviewInboxPage() {
  const inbox = useQuery({ queryKey: ['pr-inbox'], queryFn: api.prInbox, refetchInterval: 60_000 })
  const rows = inbox.data ?? []
  return (
    <main>
      <section className="card">
        <h2>Awaiting review</h2>
        {inbox.isLoading && <p className="muted">Loading...</p>}
        {inbox.isError && <p className="error">{(inbox.error as Error).message}</p>}
        {!inbox.isLoading && !inbox.isError && rows.length === 0 && <p className="muted">Nothing is waiting for review.</p>}
        <ul className="plain">
          {rows.map((p) => (
            <li key={`${p.workstream_id}#${p.number}`}>
              <Link to={`/workstreams/${p.workstream_id}/prs?pr=${p.number}`}>
                {p.workstream_title}: #{p.number} {p.task_title}
              </Link>{' '}
              <span className="badge">{prBadge(p)}</span>
            </li>
          ))}
        </ul>
      </section>
    </main>
  )
}
