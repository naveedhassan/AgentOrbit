import { useState } from 'react'
import { Link, useSearchParams } from 'react-router-dom'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from '../api'
import { usePR, usePRs } from '../hooks'
import type { MergeMethod, PRSummary, ReviewEvent } from '../types'

type Tab = 'conversation' | 'files' | 'checks'

export function prBadge(p: Pick<PRSummary, 'state' | 'checks' | 'review_state'>) {
  return `${p.state} · checks ${p.checks} · review ${p.review_state.replace('_', ' ')}`
}

/** Pull requests of one workstream: list, then conversation, files and checks of the picked one. */
export function PRPanel({ wsId }: { wsId: string }) {
  const [search] = useSearchParams()
  const prs = usePRs(wsId)
  const picked = Number(search.get('pr')) || 0
  const rows = prs.data ?? []
  return (
    <section className="card">
      <h2>Pull requests</h2>
      {prs.isLoading && <p className="muted">Loading...</p>}
      {prs.isError && <p className="error">{(prs.error as Error).message}</p>}
      {!prs.isLoading && rows.length === 0 && <p className="muted">No pull requests yet.</p>}
      <ul className="plain">
        {rows.map((p) => (
          <li key={p.number}>
            <Link to={`/workstreams/${wsId}/prs?pr=${p.number}`} aria-current={p.number === picked}>
              #{p.number} {p.task_title}
            </Link>{' '}
            <span className="badge">{prBadge(p)}</span>
          </li>
        ))}
      </ul>
      {picked > 0 && <PRDetailView wsId={wsId} number={picked} />}
    </section>
  )
}

function PRDetailView({ wsId, number }: { wsId: string; number: number }) {
  const qc = useQueryClient()
  const pr = usePR(wsId, number)
  const [tab, setTab] = useState<Tab>('conversation')
  const [method, setMethod] = useState<MergeMethod>('squash')
  const [confirming, setConfirming] = useState(false)
  const [event, setEvent] = useState<ReviewEvent>('COMMENT')
  const [body, setBody] = useState('')
  const [showDiff, setShowDiff] = useState(false)
  const diff = useQuery({
    queryKey: ['workstream', wsId, 'prs', number, 'diff'],
    queryFn: () => api.prDiff(wsId, number),
    enabled: showDiff,
  })
  const refresh = () => {
    qc.invalidateQueries({ queryKey: ['workstream', wsId, 'prs'] })
    qc.invalidateQueries({ queryKey: ['workstream', wsId, 'tasks'] })
    qc.invalidateQueries({ queryKey: ['pr-inbox'] })
  }
  const merge = useMutation({
    mutationFn: () => api.mergePR(wsId, number, method),
    onSuccess: () => {
      setConfirming(false)
      refresh()
    },
  })
  const review = useMutation({
    mutationFn: () => api.reviewPR(wsId, number, event, body),
    onSuccess: () => {
      setBody('')
      refresh()
    },
  })
  if (pr.isLoading) return <p className="muted">Loading pull request...</p>
  if (pr.isError || !pr.data) return <p className="error">{(pr.error as Error | null)?.message ?? 'Could not load the pull request'}</p>
  const { detail, conversation, files, checks } = pr.data
  const sum = pr.data.pr
  const canMerge = sum.state === 'open'
  const needsBody = event !== 'APPROVE'
  return (
    <div className="pr-detail">
      <h3>
        #{number} {detail.title}{' '}
        <a href={detail.url} target="_blank" rel="noreferrer">
          GitHub
        </a>
      </h3>
      <p className="muted">
        {detail.author} · {detail.head} into {detail.base} · {detail.commits} commits · <span className="badge">{prBadge(sum)}</span>
      </p>
      <div className="tabs" role="tablist" aria-label="Pull request views">
        {(['conversation', 'files', 'checks'] as Tab[]).map((t) => (
          <button key={t} role="tab" aria-selected={tab === t} className={tab === t ? 'tab active' : 'tab'} onClick={() => setTab(t)}>
            {t === 'files' ? `Files changed (${files.length})` : t === 'checks' ? `Checks (${checks.length})` : 'Conversation'}
          </button>
        ))}
      </div>
      {tab === 'conversation' && (
        <ul className="plain">
          <li>
            <strong>{detail.author}</strong>
            <pre>{detail.body || '(no description)'}</pre>
          </li>
          {conversation.map((c, i) => (
            <li key={i}>
              <strong>{c.user}</strong> <span className="muted">{c.kind === 'review' ? `review: ${c.state}` : 'comment'}</span>
              {c.body && <pre>{c.body}</pre>}
            </li>
          ))}
        </ul>
      )}
      {tab === 'files' && (
        <div>
          {files.length === 0 && <p className="muted">No files changed.</p>}
          {files.map((f) => (
            <details key={f.filename}>
              <summary>
                {f.filename} <span className="muted">{f.status} +{f.additions} -{f.deletions}</span>
              </summary>
              <pre>{f.patch || '(no textual diff)'}</pre>
            </details>
          ))}
          <button className="btn ghost" onClick={() => setShowDiff(true)} disabled={showDiff}>
            Load full diff
          </button>
          {diff.isLoading && <p className="muted">Loading diff...</p>}
          {diff.isError && <p className="error">{(diff.error as Error).message}</p>}
          {diff.data !== undefined && <pre data-testid="full-diff">{diff.data}</pre>}
        </div>
      )}
      {tab === 'checks' && (
        <ul className="plain">
          {checks.length === 0 && <li className="muted">No checks.</li>}
          {checks.map((c) => (
            <li key={c.name}>
              {c.name} <span className="badge">{c.status === 'completed' ? c.conclusion : c.status}</span>
            </li>
          ))}
        </ul>
      )}
      <h3>Review</h3>
      <label>
        Review type{' '}
        <select value={event} onChange={(e) => setEvent(e.target.value as ReviewEvent)}>
          <option value="COMMENT">Comment</option>
          <option value="APPROVE">Approve</option>
          <option value="REQUEST_CHANGES">Request changes</option>
        </select>
      </label>
      <textarea aria-label="Review body" value={body} onChange={(e) => setBody(e.target.value)} rows={3} />
      <button className="btn" disabled={review.isPending || (needsBody && !body.trim())} onClick={() => review.mutate()}>
        Submit review
      </button>
      {review.isError && <p className="error">{(review.error as Error).message}</p>}
      {canMerge && (
        <div>
          <h3>Merge</h3>
          <label>
            Merge method{' '}
            <select value={method} onChange={(e) => setMethod(e.target.value as MergeMethod)}>
              <option value="squash">Squash</option>
              <option value="merge">Merge commit</option>
              <option value="rebase">Rebase</option>
            </select>
          </label>{' '}
          {!confirming ? (
            <button className="btn" onClick={() => setConfirming(true)}>
              Merge
            </button>
          ) : (
            <>
              <button className="btn" disabled={merge.isPending} onClick={() => merge.mutate()}>
                Confirm {method} merge
              </button>{' '}
              <button className="btn ghost" onClick={() => setConfirming(false)}>
                Cancel
              </button>
            </>
          )}
          {merge.isError && <p className="error">{(merge.error as Error).message}</p>}
        </div>
      )}
      {sum.state === 'merged' && <p className="muted">Merged. The task is done.</p>}
    </div>
  )
}
