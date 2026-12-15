import { useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { api } from './api'
import { useWaiting } from './hooks'
import type { WaitingItem } from './types'

function Item({ wsId, item }: { wsId: string; item: WaitingItem }) {
  const qc = useQueryClient()
  const [text, setText] = useState('')
  const answer = useMutation({
    mutationFn: (v: { answer: string; approved: boolean }) => api.answer(item.execution_id, v.answer, v.approved),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['workstream', wsId, 'waiting'] }),
  })
  const isQuestion = item.kind === 'question'
  return (
    <li className="waiting-item" data-testid="waiting-item">
      <div className="waiting-head">
        <span className="badge">{item.role || 'agent'}</span>
        {item.task_id && <span className="muted">{item.task_id}</span>}
      </div>
      <p>{isQuestion ? item.question : item.title || `Approve tool ${item.tool ?? ''}`}</p>
      {isQuestion ? (
        <form
          onSubmit={(e) => {
            e.preventDefault()
            if (text.trim()) answer.mutate({ answer: text, approved: true })
          }}
        >
          <input value={text} onChange={(e) => setText(e.target.value)} placeholder="Your answer" aria-label="Answer" />
          <button className="btn" disabled={answer.isPending || !text.trim()}>
            Answer
          </button>
        </form>
      ) : (
        <div className="row">
          <button className="btn" onClick={() => answer.mutate({ answer: '', approved: true })} disabled={answer.isPending}>
            Approve
          </button>
          <button className="btn ghost" onClick={() => answer.mutate({ answer: '', approved: false })} disabled={answer.isPending}>
            Reject
          </button>
        </div>
      )}
      {answer.isError && <p className="error">{(answer.error as Error).message}</p>}
    </li>
  )
}

export function WaitingList({ wsId }: { wsId: string }) {
  const { data, isLoading } = useWaiting(wsId)
  if (isLoading || !data) return <p className="muted">Loading...</p>
  if (data.approvals.length === 0 && data.in_review.length === 0) {
    return <p className="muted">Nothing is waiting on you.</p>
  }
  return (
    <ul className="plain">
      {data.approvals.map((a) => (
        <Item key={a.execution_id} wsId={wsId} item={a} />
      ))}
      {data.in_review.map((t) => (
        <li key={t.id} className="waiting-item" data-testid="review-item">
          <div className="waiting-head">
            <span className="badge">review</span>
            <span className="muted">{t.id}</span>
          </div>
          <p>{t.title}</p>
          {t.pr_url && (
            <a href={t.pr_url} target="_blank" rel="noreferrer">
              Open pull request
            </a>
          )}
        </li>
      ))}
    </ul>
  )
}
