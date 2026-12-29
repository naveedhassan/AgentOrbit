import { describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor, fireEvent } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { useWorkstreamEvents } from './hooks'
import { WaitingList } from './WaitingList'

class FakeES {
  listeners: Record<string, ((e: MessageEvent) => void)[]> = {}
  onerror: (() => void) | null = null
  closed = false
  addEventListener(n: string, f: (e: MessageEvent) => void) {
    ;(this.listeners[n] ??= []).push(f)
  }
  emit(n: string, data: unknown = {}) {
    this.listeners[n]?.forEach((f) => f({ data: JSON.stringify(data) } as MessageEvent))
  }
  close() {
    this.closed = true
  }
}

function Probe({ es }: { es: FakeES }) {
  useWorkstreamEvents('ws-1', () => es as unknown as EventSource)
  return null
}

describe('useWorkstreamEvents', () => {
  it('keeps a draft in the cache without refetching anything, and clears it on reconnect', () => {
    const qc = new QueryClient()
    const spy = vi.spyOn(qc, 'invalidateQueries')
    const es = new FakeES()
    render(
      <QueryClientProvider client={qc}>
        <Probe es={es} />
      </QueryClientProvider>,
    )
    es.emit('change', { kind: 'draft', id: 'p1', text: 'Working on' })
    expect(qc.getQueryData(['workstream', 'ws-1', 'draft'])).toEqual({ id: 'p1', text: 'Working on' })
    expect(spy).not.toHaveBeenCalled()
    es.onerror?.()
    es.emit('ready')
    expect(qc.getQueryData(['workstream', 'ws-1', 'draft'])).toBeNull()
  })

  it('invalidates the query matching the event kind', () => {
    const qc = new QueryClient()
    const spy = vi.spyOn(qc, 'invalidateQueries')
    const es = new FakeES()
    const { unmount } = render(
      <QueryClientProvider client={qc}>
        <Probe es={es} />
      </QueryClientProvider>,
    )
    es.emit('change', { kind: 'tasks', id: 'TASK-1' })
    const keys = spy.mock.calls.map((c) => (c[0] as { queryKey: unknown[] }).queryKey)
    expect(keys).toContainEqual(['workstream', 'ws-1', 'tasks'])
    expect(keys).toContainEqual(['workstream', 'ws-1', 'waiting'])
    es.emit('change', { kind: 'waiting' })
    const after = spy.mock.calls.map((c) => (c[0] as { queryKey: unknown[] }).queryKey)
    expect(after).toContainEqual(['workstream', 'ws-1', 'waiting'])
    // A lead turn ending is a state change; the agent list (and the "working" note) must follow.
    expect(after).toContainEqual(['workstream', 'ws-1', 'agents'])
    unmount()
    expect(es.closed).toBe(true)
  })

  it('invalidates the activity feed on an activity change', () => {
    const qc = new QueryClient()
    const spy = vi.spyOn(qc, 'invalidateQueries')
    const es = new FakeES()
    render(
      <QueryClientProvider client={qc}>
        <Probe es={es} />
      </QueryClientProvider>,
    )
    es.emit('change', { kind: 'activity' })
    expect(spy.mock.calls.map((c) => (c[0] as { queryKey: unknown[] }).queryKey)).toContainEqual([
      'workstream', 'ws-1', 'activity',
    ])
  })

  it('refetches everything after a dropped connection', () => {
    const qc = new QueryClient()
    const spy = vi.spyOn(qc, 'invalidateQueries')
    const es = new FakeES()
    render(
      <QueryClientProvider client={qc}>
        <Probe es={es} />
      </QueryClientProvider>,
    )
    es.emit('ready')
    expect(spy).not.toHaveBeenCalled()
    es.onerror?.()
    es.emit('ready')
    expect(spy).toHaveBeenCalledWith({ queryKey: ['workstream', 'ws-1'] })
  })
})

describe('WaitingList', () => {
  it('lists questions and reviews and posts the answer', async () => {
    const calls: { url: string; body: string }[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (init?.method === 'POST') {
          calls.push({ url, body: String(init.body) })
          return new Response('{"execution_id":"e1"}', { status: 200 })
        }
        return new Response(
          JSON.stringify({
            approvals: [{ execution_id: 'e1', role: 'worker', task_id: 'TASK-1', kind: 'question', question: 'Which db?', gated_at: '' }],
            in_review: [{ id: 'TASK-2', title: 'Add login', status: 'in_review', pr_url: 'https://github.com/o/r/pull/1' }],
          }),
          { status: 200 },
        )
      }),
    )
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <WaitingList wsId="ws-1" />
      </QueryClientProvider>,
    )
    expect(await screen.findByText('Which db?')).toBeInTheDocument()
    expect(screen.getByText('Add login')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /pull request/i })).toHaveAttribute('href', 'https://github.com/o/r/pull/1')
    fireEvent.change(screen.getByLabelText('Answer'), { target: { value: 'sqlite' } })
    fireEvent.click(screen.getByRole('button', { name: 'Answer' }))
    await waitFor(() => expect(calls).toHaveLength(1))
    expect(calls[0].url).toBe('/api/executions/e1/answer')
    expect(JSON.parse(calls[0].body)).toEqual({ answer: 'sqlite', approved: true })
    vi.unstubAllGlobals()
  })

  it('shows an empty state', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response('{"approvals":[],"in_review":[]}', { status: 200 })))
    render(
      <QueryClientProvider client={new QueryClient()}>
        <WaitingList wsId="ws-1" />
      </QueryClientProvider>,
    )
    expect(await screen.findByText(/nothing is waiting/i)).toBeInTheDocument()
    vi.unstubAllGlobals()
  })
})
