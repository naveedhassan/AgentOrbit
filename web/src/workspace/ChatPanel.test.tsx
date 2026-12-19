import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, fireEvent, screen, waitFor, within } from '@testing-library/react'
import { invalidateForChange } from '../hooks'
import { ChatPanel, proseText, toBlocks } from './ChatPanel'
import { renderWithQuery, stubApi } from './testutil'

afterEach(() => vi.unstubAllGlobals())

const row = (id: number, kind: string, summary: string, role = 'lead', name = kind) => ({
  id, workstream_id: 'ws-1', execution_id: 'e1', role, kind, name, summary, created_at: '2026-01-01T00:00:00Z',
})
const ws = { id: 'ws-1', title: 'Alpha', worker_cap: 3, state: 'active', settings: { autonomy: 'medium', worker_cap: 3 }, created_at: 'x', updated_at: 'x' }
const lead = { execution_id: 'l1', role: 'lead', template: 'lead', state: 'executing', model: 'deepseek-v4-flash', model_source: 'template', skills: [], mcp: [], config: {} }

describe('ChatPanel', () => {
  it('shows you bubbles, a framed activity block of tool calls, then the reply, oldest first', async () => {
    stubApi({
      'GET /api/workstreams/ws-1/activity?limit=100': [
        row(5, 'event', 'Two tasks created', 'lead'),
        row(4, 'tool_call', 'queued: worker cap 4', 'lead', 'start_agent'),
        row(3, 'tool_call', 'title=A', 'lead', 'create_task'),
        row(1, 'human_message', 'please start', 'human'),
      ],
    })
    renderWithQuery(<ChatPanel wsId="ws-1" />)
    await screen.findByText('please start')
    const items = screen.getAllByRole('listitem')
    expect(items).toHaveLength(2)
    expect(items[0]).toHaveClass('you')
    expect(items[1]).toHaveClass('bot')
    const act = within(items[1]).getByLabelText('Activity')
    expect(Array.from(act.children).map((c) => c.textContent)).toEqual(['Create task title=A', 'Start agent queued: worker cap 4'])
    expect(act.children[0]).not.toHaveClass('f')
    // Reads as a failure only when the summary says so.
    expect(within(items[1]).getByText('Two tasks created')).toBeTruthy()
  })

  it('marks failed tool calls with the amber variant', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/activity?limit=100': [row(2, 'tool_call', 'request failed: 500', 'lead', 'merge_pr')] })
    renderWithQuery(<ChatPanel wsId="ws-1" />)
    const act = await screen.findByLabelText('Activity')
    expect(act.children[0]).toHaveClass('f')
  })

  it('groups tool calls before an event and keeps leftovers as their own block', () => {
    const rows = [row(1, 'tool_call', 'a'), row(2, 'event', 'done'), row(3, 'tool_call', 'b')]
    const blocks = toBlocks(rows as never)
    expect(blocks.map((b) => b.type)).toEqual(['bot', 'bot'])
    expect(blocks[0]).toMatchObject({ act: [{ id: 1 }], prose: { id: 2 } })
    expect(blocks[1]).toMatchObject({ act: [{ id: 3 }] })
  })

  it('posts a message, clears the box and shows the queue note', async () => {
    const calls = stubApi({
      'GET /api/workstreams/ws-1/activity?limit=100': [],
      'POST /api/workstreams/ws-1/messages': { queued: true },
    })
    renderWithQuery(<ChatPanel wsId="ws-1" />)
    await screen.findByText('No messages yet.')
    const box = screen.getByLabelText('Message the orchestrator') as HTMLTextAreaElement
    expect(box.placeholder).toBe('Message the orchestrator...  (Cmd+Enter queues for later)')
    expect(screen.getByRole('button', { name: 'Send' })).toBeDisabled()
    fireEvent.change(box, { target: { value: ' hello ' } })
    fireEvent.click(screen.getByRole('button', { name: 'Send' }))
    expect(await screen.findByText(/Queued/)).toBeTruthy()
    expect(calls.find((c) => c.method === 'POST')?.body).toEqual({ text: 'hello', queue: true })
    await waitFor(() => expect(box.value).toBe(''))
  })

  it('says the lead is waiting on a question and that the next message answers it', async () => {
    stubApi({
      'GET /api/workstreams/ws-1/activity?limit=100': [],
      'GET /api/workstreams/ws-1/waiting': {
        approvals: [
          { execution_id: 'w1', role: 'worker', kind: 'question', question: 'worker asks', gated_at: 'x' },
          { execution_id: 'l1', role: 'lead', kind: 'question', question: 'Merge PR 12 and 13?', gated_at: 'x' },
        ],
        in_review: [],
      },
    })
    renderWithQuery(<ChatPanel wsId="ws-1" />)
    expect(await screen.findByText(/The lead is waiting for your answer: Merge PR 12 and 13\?/)).toBeTruthy()
    expect(screen.getByText(/Your next message answers it/)).toBeTruthy()
    expect(screen.queryByText(/worker asks/)).toBeNull()
  })

  it('says nothing about a question when the lead is not waiting', async () => {
    stubApi({
      'GET /api/workstreams/ws-1/activity?limit=100': [],
      'GET /api/workstreams/ws-1/waiting': {
        approvals: [{ execution_id: 'l1', role: 'lead', kind: 'tool_gate', title: 'bash', gated_at: 'x' }],
        in_review: [],
      },
    })
    renderWithQuery(<ChatPanel wsId="ws-1" />)
    await screen.findByText('No messages yet.')
    expect(screen.queryByText(/waiting for your answer/)).toBeNull()
  })

  it('tells the user when the message was taken as the answer', async () => {
    stubApi({
      'GET /api/workstreams/ws-1/activity?limit=100': [],
      'POST /api/workstreams/ws-1/messages': { queued: false, answered: true },
    })
    renderWithQuery(<ChatPanel wsId="ws-1" />)
    await screen.findByText('No messages yet.')
    fireEvent.change(screen.getByLabelText('Message the orchestrator'), { target: { value: 'yes merge' } })
    fireEvent.click(screen.getByRole('button', { name: 'Send' }))
    expect(await screen.findByText(/Sent as your answer/)).toBeTruthy()
    expect(screen.queryByText(/Queued/)).toBeNull()
  })

  it('says the orchestrator is working while the lead runs a turn, and stops when it does not', async () => {
    const idle = { ...lead, state: 'completed' }
    const feedKey = 'GET /api/workstreams/ws-1/activity?limit=100'
    stubApi({ [feedKey]: [], 'GET /api/workstreams/ws-1/agents': [lead] })
    const first = renderWithQuery(<ChatPanel wsId="ws-1" />)
    expect(await screen.findByRole('status')).toHaveTextContent('Orchestrator is working')
    first.unmount()
    stubApi({ [feedKey]: [], 'GET /api/workstreams/ws-1/agents': [idle] })
    renderWithQuery(<ChatPanel wsId="ws-1" />)
    await screen.findByText('deepseek-v4-flash')
    expect(screen.queryByRole('status')).toBeNull()
  })

  it('keeps the newest message in view, until the reader scrolls up', async () => {
    const feedKey = 'GET /api/workstreams/ws-1/activity?limit=100'
    stubApi({ [feedKey]: [row(1, 'human_message', 'hi', 'human')] })
    const { qc } = renderWithQuery(<ChatPanel wsId="ws-1" />)
    const list = (await screen.findByLabelText('Messages')) as HTMLUListElement
    // jsdom does no layout: give the list a size so scrolling means something.
    Object.defineProperty(list, 'scrollHeight', { configurable: true, value: 1000 })
    Object.defineProperty(list, 'clientHeight', { configurable: true, value: 400 })
    list.scrollTop = 600
    fireEvent.scroll(list)
    qc.setQueryData(['workstream', 'ws-1', 'activity'], [row(2, 'event', 'more'), row(1, 'human_message', 'hi', 'human')])
    await waitFor(() => expect(list.scrollTop).toBe(1000))
    // The reader scrolls up to read: new text must not drag them down.
    list.scrollTop = 100
    fireEvent.scroll(list)
    qc.setQueryData(['workstream', 'ws-1', 'activity'], [row(3, 'event', 'even more'), row(2, 'event', 'more'), row(1, 'human_message', 'hi', 'human')])
    await screen.findByText('even more')
    expect(list.scrollTop).toBe(100)
  })

  it('sends with Cmd+Enter and Ctrl+Enter but not with plain Enter', async () => {
    const calls = stubApi({
      'GET /api/workstreams/ws-1/activity?limit=100': [],
      'POST /api/workstreams/ws-1/messages': { queued: true },
    })
    renderWithQuery(<ChatPanel wsId="ws-1" />)
    const box = (await screen.findByLabelText('Message the orchestrator')) as HTMLTextAreaElement
    fireEvent.change(box, { target: { value: 'one' } })
    fireEvent.keyDown(box, { key: 'Enter' })
    expect(calls.some((c) => c.method === 'POST')).toBe(false)
    fireEvent.keyDown(box, { key: 'Enter', metaKey: true })
    await waitFor(() => expect(calls.filter((c) => c.method === 'POST')).toHaveLength(1))
    await waitFor(() => expect(box.value).toBe(''))
    fireEvent.change(box, { target: { value: 'two' } })
    fireEvent.keyDown(box, { key: 'Enter', ctrlKey: true })
    await waitFor(() => expect(calls.filter((c) => c.method === 'POST')).toHaveLength(2))
  })

  it('shows autonomy, role and the lead model as chips, with no cost chip', async () => {
    stubApi({
      'GET /api/workstreams/ws-1': ws,
      'GET /api/workstreams/ws-1/agents': [lead],
      'GET /api/workstreams/ws-1/activity?limit=100': [],
    })
    renderWithQuery(<ChatPanel wsId="ws-1" />)
    expect(await screen.findByText('Medium autonomy')).toHaveClass('chip', 'a')
    expect(screen.getByText('Orchestrator')).toHaveClass('chip')
    expect(await screen.findByText('deepseek-v4-flash')).toHaveClass('chip')
    expect(document.querySelectorAll('.chip')).toHaveLength(3)
  })

  it('shows a send error', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/activity?limit=100': [] })
    renderWithQuery(<ChatPanel wsId="ws-1" />)
    const box = await screen.findByLabelText('Message the orchestrator')
    fireEvent.change(box, { target: { value: 'x' } })
    fireEvent.click(screen.getByRole('button', { name: 'Send' }))
    expect(await screen.findByText('not found')).toBeTruthy()
  })

  it('shows the summary of a JSON event payload, not the raw object', () => {
    expect(proseText({ name: '', summary: '{"task_id":"TASK-1","summary":"PR #6: mergeable clean"}' })).toBe('PR #6: mergeable clean')
    expect(proseText({ name: '', summary: '{"odd":1}' })).toBe('{"odd":1}')
    expect(proseText({ name: '', summary: 'plain text' })).toBe('plain text')
  })

  it('shows the lead message as it is written, then drops it when the stored message arrives', async () => {
    stubApi({
      'GET /api/workstreams/ws-1/activity?limit=100': [row(1, 'human_message', 'status?', 'human')],
      'GET /api/workstreams/ws-1/agents': [lead],
    })
    const { qc } = renderWithQuery(<ChatPanel wsId="ws-1" />)
    await screen.findByText('status?')
    expect(screen.queryByLabelText('Orchestrator is writing')).toBeNull()

    act(() => invalidateForChange(qc, 'ws-1', { kind: 'draft', id: 'p1', text: 'Creating the' }))
    expect(within(await screen.findByLabelText('Orchestrator is writing')).getByText('Creating the')).toBeTruthy()
    act(() => invalidateForChange(qc, 'ws-1', { kind: 'draft', id: 'p1', text: 'Creating the tasks.' }))
    expect(await screen.findByText('Creating the tasks.')).toBeTruthy()
    expect(screen.queryByText('Creating the')).toBeNull()

    act(() => invalidateForChange(qc, 'ws-1', { kind: 'draft', id: 'p1', text: '' }))
    await waitFor(() => expect(screen.queryByLabelText('Orchestrator is writing')).toBeNull())
  })

  it('shows a lead failure as a card with Retry on the pinned version and on a newer one', async () => {
    const fail = { ...row(3, 'event', "The lead couldn't start (runner linux-standard, image ubuntu:24.04): image lacks: git", 'lead', 'lead_failed'), execution_id: 'l1' }
    const calls = stubApi({
      'GET /api/workstreams/ws-1/activity?limit=100': [fail, row(2, 'tool_call', 'x', 'lead', 'create_task')],
      'GET /api/workstreams/ws-1': { ...ws, state: 'failed', factory_version: { id: 'v1', n: 1 }, newer_factory_version: { id: 'v2', n: 2 } },
      'POST /api/workstreams/ws-1/retry': { ...ws, state: 'active' },
    })
    renderWithQuery(<ChatPanel wsId="ws-1" />)
    const card = await screen.findByTestId('lead-failed')
    expect(within(card).getByText("Lead couldn't start")).toBeTruthy()
    expect(within(card).getByText(/image lacks: git/)).toBeTruthy()
    expect(within(card).getByRole('link', { name: 'Open run' }).getAttribute('href')).toBe('/chat/l1')
    // Earlier tool calls stay in their own block, not inside the card.
    expect(within(card).queryByLabelText('Activity')).toBeNull()
    fireEvent.click(await within(card).findByRole('button', { name: 'Retry on v2 (latest)' }))
    await waitFor(() => expect(calls.find((c) => c.method === 'POST')?.body).toEqual({ factory_version_id: 'v2' }))
    fireEvent.click(within(card).getByRole('button', { name: 'Retry on v1' }))
    await waitFor(() => expect(calls.filter((c) => c.method === 'POST')[1]?.body).toEqual({}))
  })

  it('offers no Retry once the workstream is no longer failed', async () => {
    stubApi({
      'GET /api/workstreams/ws-1/activity?limit=100': [row(3, 'event', 'The lead failed: boom', 'lead', 'lead_failed')],
      'GET /api/workstreams/ws-1': ws,
    })
    renderWithQuery(<ChatPanel wsId="ws-1" />)
    const card = await screen.findByTestId('lead-failed')
    expect(within(card).getByText('Lead failed')).toBeTruthy()
    await waitFor(() => expect(within(card).queryByRole('button')).toBeNull())
  })
})
