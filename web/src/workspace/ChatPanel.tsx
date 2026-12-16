import { useState, type FormEvent } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { api } from '../api'
import { useActivity } from '../hooks'

/** Conversation view of the activity feed: what the human said and what the agents reported. */
export function ChatPanel({ wsId }: { wsId: string }) {
  const qc = useQueryClient()
  const feed = useActivity(wsId)
  const [text, setText] = useState('')
  const send = useMutation({
    mutationFn: (t: string) => api.sendMessage(wsId, t),
    onSuccess: () => {
      setText('')
      qc.invalidateQueries({ queryKey: ['workstream', wsId, 'activity'] })
    },
  })
  // The API is newest-first; a chat reads oldest-first.
  const rows = [...(feed.data ?? [])]
    .filter((a) => a.kind === 'human_message' || a.kind === 'event' || a.kind === 'state_change')
    .reverse()
  const submit = (e: FormEvent) => {
    e.preventDefault()
    const t = text.trim()
    if (t) send.mutate(t)
  }
  return (
    <section className="card chat">
      <h2>Chat</h2>
      <ul className="plain chat-log" aria-label="Messages">
        {feed.isLoading && <li className="muted">Loading...</li>}
        {!feed.isLoading && rows.length === 0 && <li className="muted">No messages yet.</li>}
        {rows.map((a) => (
          <li key={a.id} className={a.kind === 'human_message' ? 'msg human' : 'msg'}>
            <span className="badge">{a.kind === 'human_message' ? 'you' : a.role || 'system'}</span> {a.summary || a.name}
          </li>
        ))}
      </ul>
      <form onSubmit={submit}>
        <label>
          Message the lead
          <textarea value={text} onChange={(e) => setText(e.target.value)} rows={3} />
        </label>
        <button className="btn" disabled={send.isPending || !text.trim()}>
          Send
        </button>
        {send.isSuccess && <p className="muted">Queued. The lead reads it when its current turn ends.</p>}
        {send.isError && <p className="error">{(send.error as Error).message}</p>}
      </form>
    </section>
  )
}
