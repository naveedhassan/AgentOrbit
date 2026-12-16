import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen, waitFor } from '@testing-library/react'
import { ChatPanel } from './ChatPanel'
import { renderWithQuery, stubApi } from './testutil'

afterEach(() => vi.unstubAllGlobals())

const row = (id: number, kind: string, summary: string, role = 'lead') => ({
  id, workstream_id: 'ws-1', execution_id: 'e1', role, kind, name: kind, summary, created_at: '2026-01-01T00:00:00Z',
})

describe('ChatPanel', () => {
  it('shows messages oldest first and hides tool calls', async () => {
    stubApi({
      'GET /api/workstreams/ws-1/activity?limit=100': [
        row(3, 'event', 'worker finished', 'worker'),
        row(2, 'tool_call', 'create_task args'),
        row(1, 'human_message', 'please start', 'human'),
      ],
    })
    renderWithQuery(<ChatPanel wsId="ws-1" />)
    await screen.findByText('please start')
    const items = screen.getAllByRole('listitem')
    expect(items.map((i) => i.textContent)).toEqual(['you please start', 'worker worker finished'])
  })

  it('posts a message, clears the box and shows the queue note', async () => {
    const calls = stubApi({
      'GET /api/workstreams/ws-1/activity?limit=100': [],
      'POST /api/workstreams/ws-1/messages': { queued: true },
    })
    renderWithQuery(<ChatPanel wsId="ws-1" />)
    await screen.findByText('No messages yet.')
    const box = screen.getByLabelText('Message the lead') as HTMLTextAreaElement
    expect(screen.getByRole('button', { name: 'Send' })).toBeDisabled()
    fireEvent.change(box, { target: { value: ' hello ' } })
    fireEvent.click(screen.getByRole('button', { name: 'Send' }))
    expect(await screen.findByText(/Queued/)).toBeTruthy()
    expect(calls.find((c) => c.method === 'POST')?.body).toEqual({ text: 'hello', queue: true })
    await waitFor(() => expect(box.value).toBe(''))
  })
})
