import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from '../api'
import { usePR, useWorkstream } from '../hooks'
import type { MergeMethod, PRFull, ReviewEvent } from '../types'
import { ago, stClass } from './status'

type Tab = 'conversation' | 'files'

const STATE_TEXT: Record<string, string> = { open: 'Open', draft: 'Draft', closed: 'Closed', merged: 'Merged' }

/** Repository name from the PR url (https://github.com/org/repo/pull/7), else the workstream title. */
function repoName(url: string, fallback: string) {
  const m = /github\.com\/[^/]+\/([^/]+)\//.exec(url)
  return m ? m[1] : fallback
}

/** One diff, line by line: added lines green, removed lines red. */
function Patch({ patch }: { patch: string }) {
  return (
    <div className="diff">
      {patch.split('\n').map((l, i) => (
        <div key={i} className={l.startsWith('+') ? 'add' : l.startsWith('-') ? 'del' : undefined}>
          {l || ' '}
        </div>
      ))}
    </div>
  )
}

function mergeStatus(sum: PRFull['pr']) {
  if (sum.state === 'merged') return { text: 'Merged', cls: 'ck' }
  if (sum.state === 'closed') return { text: 'Closed', cls: '' }
  if (sum.mergeable === 'conflicting') return { text: 'Conflicts', cls: 'ck bad' }
  if (sum.mergeable === 'mergeable') return { text: 'Ready', cls: 'ck' }
  return { text: 'Unknown', cls: '' }
}

const REVIEW_TEXT = { none: 'None yet', approved: 'Approved', changes_requested: 'Changes requested' }

/** Pull request page (mockup screen 3): header, tabs, story on the left, status column on the right. */
export function PRPage({ wsId, number }: { wsId: string; number: number }) {
  const qc = useQueryClient()
  const pr = usePR(wsId, number)
  const ws = useWorkstream(wsId)
  const [tab, setTab] = useState<Tab>('conversation')
  const [popover, setPopover] = useState<'' | 'review' | 'merge'>('')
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
      setPopover('')
      refresh()
    },
  })
  const [reviewNote, setReviewNote] = useState('')
  const review = useMutation({
    mutationFn: () => api.reviewPR(wsId, number, event, body),
    onMutate: () => setReviewNote(''),
    onSuccess: (r) => {
      setBody('')
      setPopover('')
      setReviewNote(r.note ?? '')
      refresh()
    },
  })
  if (pr.isLoading) return <p className="pr muted">Loading pull request...</p>
  if (pr.isError || !pr.data) return <p className="pr error">{(pr.error as Error | null)?.message ?? 'Could not load the pull request'}</p>
  const { detail, conversation, files, checks } = pr.data
  const sum = pr.data.pr
  const canMerge = sum.state === 'open'
  const needsBody = event !== 'APPROVE'
  const fix = ws.data?.settings?.pr_auto_fix
  const fixOn = fix ? ([fix.ci && 'failing CI', fix.comments && 'review comments', fix.conflicts && 'merge conflicts'].filter(Boolean) as string[]) : []
  const ms = mergeStatus(sum)
  const passed = checks.filter((c) => c.status === 'completed' && c.conclusion === 'success').length
  const toggle = (p: 'review' | 'merge') => {
    setPopover(popover === p ? '' : p)
    setConfirming(false)
  }
  return (
    <div className="pr">
      <span className={`st ${stClass(sum.state)}`}>{STATE_TEXT[sum.state] ?? sum.state}</span>{' '}
      <span className="num">
        {repoName(detail.url, ws.data?.title ?? '')} #{number} · {detail.base} ← {detail.head}
      </span>
      <h4>
        {detail.title}{' '}
        <a href={detail.url} target="_blank" rel="noreferrer" className="num">
          GitHub
        </a>
      </h4>
      <div className="meta">
        <span className="num">
          {sum.task_id} · {detail.author} · {detail.commits} commits · {ago(sum.updated_at) === 'now' ? 'just now' : `${ago(sum.updated_at)} ago`}
        </span>
        <span className="btns">
          <button type="button" className="btn g" aria-expanded={popover === 'review'} onClick={() => toggle('review')}>
            Review ▾
          </button>
          {canMerge && (
            <button type="button" className="btn" aria-expanded={popover === 'merge'} onClick={() => toggle('merge')}>
              Merge ▾
            </button>
          )}
        </span>
      </div>
      {reviewNote && (
        <p className="hint" role="status">
          {reviewNote}
        </p>
      )}
      {popover === 'review' && (
        <div className="pop" role="group" aria-label="Review">
          <label>
            Review type
            <select value={event} onChange={(e) => setEvent(e.target.value as ReviewEvent)}>
              <option value="COMMENT">Comment</option>
              <option value="APPROVE">Approve</option>
              <option value="REQUEST_CHANGES">Request changes</option>
            </select>
          </label>
          <textarea aria-label="Review body" value={body} onChange={(e) => setBody(e.target.value)} rows={3} />
          <div className="actions">
            <button type="button" className="btn" disabled={review.isPending || (needsBody && !body.trim())} onClick={() => review.mutate()}>
              Submit review
            </button>
          </div>
          {review.isError && <p className="error">{(review.error as Error).message}</p>}
        </div>
      )}
      {popover === 'merge' && canMerge && (
        <div className="pop" role="group" aria-label="Merge">
          <label>
            Merge method
            <select value={method} onChange={(e) => setMethod(e.target.value as MergeMethod)}>
              <option value="squash">Squash</option>
              <option value="merge">Merge commit</option>
              <option value="rebase">Rebase</option>
            </select>
          </label>
          <div className="actions">
            {!confirming ? (
              <button type="button" className="btn" onClick={() => setConfirming(true)}>
                Merge
              </button>
            ) : (
              <>
                <button type="button" className="btn" disabled={merge.isPending} onClick={() => merge.mutate()}>
                  Confirm {method} merge
                </button>
                <button type="button" className="btn g" onClick={() => setConfirming(false)}>
                  Cancel
                </button>
              </>
            )}
          </div>
          {merge.isError && <p className="error">{(merge.error as Error).message}</p>}
        </div>
      )}
      <div className="ptabs" role="tablist" aria-label="Pull request views">
        {(['conversation', 'files'] as Tab[]).map((t) => (
          <button key={t} type="button" role="tab" aria-selected={tab === t} onClick={() => setTab(t)}>
            {t === 'files' ? `Files changed (${files.length})` : 'Conversation'}
          </button>
        ))}
      </div>
      <div className="prgrid">
        <div>
          {tab === 'conversation' && (
            <>
              <p>
                <b>{detail.author}</b>
              </p>
              <pre>{detail.body || '(no description)'}</pre>
              <p style={{ marginTop: 12 }}>
                <b>Activity</b>
              </p>
              {conversation.length === 0 && <p className="muted">No comments or reviews yet.</p>}
              {conversation.map((c, i) => (
                <div className="row" key={i}>
                  <span>
                    <b>{c.user}</b> <span className="num">{c.kind === 'review' ? `review: ${c.state}` : 'comment'}</span>
                    {c.body && <pre>{c.body}</pre>}
                  </span>
                  <span className="num">{ago(c.created_at)}</span>
                </div>
              ))}
              {sum.state === 'merged' && <p className="muted">Merged. The task is done.</p>}
            </>
          )}
          {tab === 'files' && (
            <div>
              {files.length === 0 && <p className="muted">No files changed.</p>}
              {files.map((f) => (
                <details key={f.filename}>
                  <summary>
                    {f.filename} <span className="num">{f.status} +{f.additions} -{f.deletions}</span>
                  </summary>
                  {f.patch ? <Patch patch={f.patch} /> : <pre>(no textual diff)</pre>}
                </details>
              ))}
              <button type="button" className="btn g" onClick={() => setShowDiff(true)} disabled={showDiff}>
                Load full diff
              </button>
              {diff.isLoading && <p className="muted">Loading diff...</p>}
              {diff.isError && <p className="error">{(diff.error as Error).message}</p>}
              {diff.data !== undefined && <pre data-testid="full-diff">{diff.data}</pre>}
            </div>
          )}
          {fixOn.length > 0 && fix && (
            <div className="note ok">
              <b>Autofix on.</b> The agent fixes {fixOn.join(', ')}, up to {fix.update_limit} updates.
            </div>
          )}
        </div>
        <aside aria-label="Status">
          <div className="kv">
            <span>Merge status</span>
            <span className={ms.cls}>{ms.text}</span>
          </div>
          <div className="kv">
            <span>Reviews</span>
            <span>{REVIEW_TEXT[sum.review_state]}</span>
          </div>
          <div className="kv">
            <span>Checks</span>
            <span className={passed === checks.length && checks.length > 0 ? 'ck' : ''}>
              {checks.length === 0 ? 'None' : `${passed} / ${checks.length}`}
            </span>
          </div>
          {checks.map((c) => (
            <div className="kv" key={c.name}>
              <span>{c.name}</span>
              <span className={c.conclusion === 'success' ? 'ck' : c.conclusion === 'failure' ? 'ck bad' : 'num'}>
                {c.status === 'completed' ? c.conclusion : c.status}
              </span>
            </div>
          ))}
        </aside>
      </div>
    </div>
  )
}
