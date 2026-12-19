import { useEffect, useRef, useState, type FormEvent, type KeyboardEvent } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { api } from '../api'
import { useActivity, useAgents, useDraft, useWaiting, useWorkstream } from '../hooks'
import type { Activity } from '../types'

type Block =
  | { type: 'you'; id: number; text: string }
  | { type: 'bot'; id: number; act: Activity[]; prose?: Activity }

const FAILED = /\b(fail(ed|ure|s)?|error|denied|rejected|blocked)\b/i
const cut = (s: string, n = 110) => (s.length > n ? `${s.slice(0, n)}...` : s)

/** Event rows can carry a JSON payload; show its summary/message/text instead of the raw object. */
export function proseText(a: Pick<Activity, 'name' | 'summary'>): string {
  const raw = a.summary || a.name
  if (!raw.trimStart().startsWith('{')) return raw
  try {
    const o = JSON.parse(raw) as Record<string, unknown>
    for (const k of ['summary', 'message', 'text']) if (typeof o[k] === 'string' && o[k]) return o[k] as string
  } catch {
    /* not JSON: show it as written */
  }
  return raw
}

/** "create_task" + "title=A" reads as "Create task title=A"; a summary that already starts with the name is shown as is. */
export function actLine(a: Pick<Activity, 'name' | 'summary'>): string {
  const label = a.name.replace(/_/g, ' ').replace(/^./, (c) => c.toUpperCase())
  const sum = cut(a.summary)
  if (!a.name) return sum
  if (!sum) return label
  return sum.toLowerCase().startsWith(label.toLowerCase()) ? sum : `${label} ${sum}`
}

/**
 * Turns the activity feed (oldest first) into chat blocks: human messages are "you" bubbles;
 * consecutive tool calls collect into one framed activity block that leads the next
 * agent message (event or state change); leftover tool calls form a bot block of their own.
 */
export function toBlocks(rows: Activity[]): Block[] {
  const out: Block[] = []
  let act: Activity[] = []
  const flush = () => {
    if (act.length) out.push({ type: 'bot', id: act[0].id, act })
    act = []
  }
  for (const a of rows) {
    if (a.kind === 'tool_call') act.push(a)
    else if (a.kind === 'human_message') {
      flush()
      out.push({ type: 'you', id: a.id, text: a.summary || a.name })
    } else if (a.name === 'lead_failed') {
      // The failure card stands alone; earlier tool calls keep their own block.
      flush()
      out.push({ type: 'bot', id: a.id, act: [], prose: a })
    } else {
      out.push({ type: 'bot', id: a.id, act, prose: a })
      act = []
    }
  }
  flush()
  return out
}

/** Conversation with the orchestrator: what the human said, tool calls as a framed activity block, and the agents' replies. */
export function ChatPanel({ wsId }: { wsId: string }) {
  const qc = useQueryClient()
  const feed = useActivity(wsId)
  const ws = useWorkstream(wsId)
  const agents = useAgents(wsId)
  const waiting = useWaiting(wsId)
  const draft = useDraft(wsId).data
  const [text, setText] = useState('')
  // Follow new messages while the reader is at the bottom; leave them alone once they scroll up.
  const listRef = useRef<HTMLUListElement>(null)
  const atBottom = useRef(true)
  const send = useMutation({
    mutationFn: (t: string) => api.sendMessage(wsId, t),
    onSuccess: () => {
      setText('')
      qc.invalidateQueries({ queryKey: ['workstream', wsId, 'activity'] })
      qc.invalidateQueries({ queryKey: ['workstream', wsId, 'waiting'] })
    },
  })
  // The API is newest-first; a chat reads oldest-first.
  const blocks = toBlocks([...(feed.data ?? [])].reverse())
  const working0 = agents.data?.find((a) => a.role === 'lead')?.state === 'executing'
  useEffect(() => {
    const el = listRef.current
    if (el && atBottom.current) el.scrollTop = el.scrollHeight
  }, [feed.data, working0, draft?.text])
  const submit = (e?: FormEvent) => {
    e?.preventDefault()
    const t = text.trim()
    if (t && !send.isPending) send.mutate(t)
  }
  const onKey = (e: KeyboardEvent) => {
    if (e.key === 'Enter' && (e.metaKey || e.ctrlKey)) submit()
  }
  // A lead parked on ask_user reads no inbox; the next message is its answer.
  const question = waiting.data?.approvals.find((a) => a.role === 'lead' && a.kind === 'question')
  const autonomy = ws.data?.settings?.autonomy ?? 'low'
  // Settings carry no model; the lead agent reports the one it runs with.
  const leadAgent = agents.data?.find((a) => a.role === 'lead')
  const leadModel = leadAgent?.model
  // A lead turn runs as "executing"; say so, or a quiet minute reads as a hang.
  const working = leadAgent?.state === 'executing'
  // Only the newest lead failure card offers Retry, and only while the workstream is failed.
  const failed = ws.data?.state === 'failed'
  const lastFailId = [...blocks].reverse().find((b) => b.type === 'bot' && b.prose?.name === 'lead_failed')?.id
  const retry = useMutation({
    mutationFn: (versionId?: string) => api.retryLead(wsId, versionId),
    onSuccess: () => {
      for (const k of ['workstream', 'activity', 'agents', 'waiting']) qc.invalidateQueries({ queryKey: ['workstream', wsId, k] })
      qc.invalidateQueries({ queryKey: ['workstreams'] })
    },
  })
  const pinned = ws.data?.factory_version
  const newer = ws.data?.newer_factory_version
  return (
    <>
      <ul
        className="msgs"
        aria-label="Messages"
        ref={listRef}
        onScroll={(e) => {
          const el = e.currentTarget
          atBottom.current = el.scrollHeight - el.scrollTop - el.clientHeight < 80
        }}
      >
        {feed.isLoading && <li className="none">Loading...</li>}
        {!feed.isLoading && blocks.length === 0 && <li className="none">No messages yet.</li>}
        {blocks.map((b) =>
          b.type === 'bot' && b.prose?.name === 'lead_failed' ? (
            <li key={`f${b.id}`} className="fail-card" role="alert" data-testid="lead-failed">
              <b>{b.prose.summary.startsWith("The lead couldn't start") ? "Lead couldn't start" : 'Lead failed'}</b>
              <p>{b.prose.summary}</p>
              <div className="acts">
                {failed && b.id === lastFailId && (
                  <>
                    <button type="button" className="btn" disabled={retry.isPending} onClick={() => retry.mutate(undefined)}>
                      {pinned ? `Retry on v${pinned.n}` : 'Retry'}
                    </button>
                    {newer && (
                      <button type="button" className="btn" disabled={retry.isPending} onClick={() => retry.mutate(newer.id)}>
                        Retry on v{newer.n} (latest)
                      </button>
                    )}
                  </>
                )}
                {b.prose.execution_id && (
                  <a className="btn g" href={`/chat/${b.prose.execution_id}`}>
                    Open run
                  </a>
                )}
              </div>
              {b.id === lastFailId && retry.isError && <p className="error">{(retry.error as Error).message}</p>}
            </li>
          ) : b.type === 'you' ? (
            <li key={`y${b.id}`} className="you">
              {b.text}
            </li>
          ) : (
            <li key={`b${b.id}`} className="bot">
              {b.act.length > 0 && (
                <div className="act" aria-label="Activity">
                  {b.act.map((a) => (
                    <div key={a.id} className={FAILED.test(`${a.name} ${a.summary}`) ? 'f' : undefined}>
                      {actLine(a)}
                    </div>
                  ))}
                </div>
              )}
              {b.prose && (
                <p>
                  {b.prose.role && b.prose.role !== 'lead' && <span className="who">{b.prose.role}</span>}
                  {proseText(b.prose)}
                </p>
              )}
            </li>
          ),
        )}
        {draft && (
          <li className="bot draft" aria-label="Orchestrator is writing">
            <p>{draft.text}</p>
          </li>
        )}
        {working && (
          <li className="working" role="status">
            <span className="dots" aria-hidden="true" />
            Orchestrator is working...
          </li>
        )}
      </ul>
      <form className="comp" onSubmit={submit}>
        <textarea
          aria-label="Message the orchestrator"
          placeholder="Message the orchestrator...  (Cmd+Enter queues for later)"
          value={text}
          rows={2}
          onChange={(e) => setText(e.target.value)}
          onKeyDown={onKey}
        />
        <div className="chips">
          <span className="chip a">{autonomy[0].toUpperCase() + autonomy.slice(1)} autonomy</span>
          <span className="chip">Orchestrator</span>
          {leadModel && <span className="chip">{leadModel}</span>}
          <button className="btn" disabled={send.isPending || !text.trim()}>
            Send
          </button>
        </div>
        {question && !send.isSuccess && (
          <p className="muted note-line">
            The lead is waiting for your answer: {question.question}. Your next message answers it.
          </p>
        )}
        {send.isSuccess && (
          <p className="muted note-line">
            {send.data?.answered
              ? 'Sent as your answer. The lead is picking it up.'
              : 'Queued. The lead reads it when its current turn ends.'}
          </p>
        )}
        {send.isError && <p className="error">{(send.error as Error).message}</p>}
      </form>
    </>
  )
}
