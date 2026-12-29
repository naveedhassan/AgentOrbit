import { Link, useSearchParams } from 'react-router-dom'
import { usePRs } from '../hooks'
import type { PRSummary } from '../types'
import { statusText } from './status'

export function prBadge(p: Pick<PRSummary, 'state' | 'checks' | 'review_state'>) {
  return `${p.state} · checks ${p.checks} · review ${p.review_state.replace('_', ' ')}`
}

const CHECKS: Record<PRSummary['checks'], { text: string; cls: string }> = {
  success: { text: 'checks pass', cls: 'ck' },
  failure: { text: 'checks fail', cls: 'ck bad' },
  pending: { text: 'checks pending', cls: 'ck wait' },
  none: { text: 'no checks', cls: 'num' },
}

/**
 * Dock "PRs": one row per pull request. A row opens the PR page in the main column
 * (?pr=n on the same dock tab). The list API has no line counts, so rows show
 * state and review instead of "+a -d".
 */
export function PRPanel({ wsId }: { wsId: string }) {
  const [search] = useSearchParams()
  const prs = usePRs(wsId)
  const picked = Number(search.get('pr')) || 0
  const rows = prs.data ?? []
  return (
    <div>
      {prs.isLoading && <p className="muted">Loading...</p>}
      {prs.isError && <p className="error">{(prs.error as Error).message}</p>}
      {!prs.isLoading && rows.length === 0 && <p className="muted">No pull requests yet.</p>}
      {rows.map((p) => (
        <Link key={p.number} className="row" to={`/workstreams/${wsId}/prs?pr=${p.number}`} aria-current={p.number === picked ? 'true' : undefined}>
          <span>
            {p.task_title}
            <br />
            <span className="num">
              #{p.number} · {statusText(p.state)} · review {p.review_state.replace('_', ' ')}
            </span>
          </span>
          <span className={CHECKS[p.checks].cls}>{CHECKS[p.checks].text}</span>
        </Link>
      ))}
      <p className="hint">Open a row to see the PR page in the main area.</p>
    </div>
  )
}
