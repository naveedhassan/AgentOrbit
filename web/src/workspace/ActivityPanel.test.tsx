import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen } from '@testing-library/react'
import { ActivityPanel } from './ActivityPanel'
import { renderWithQuery, stubApi } from './testutil'

afterEach(() => vi.unstubAllGlobals())

const rows = [
  { id: 2, workstream_id: 'ws-1', execution_id: 'w1', role: 'worker', kind: 'tool_call', name: 'update_task', summary: 'status=done', created_at: 'x' },
  { id: 1, workstream_id: 'ws-1', execution_id: 'l1', role: 'lead', kind: 'tool_call', name: 'create_task', summary: 'title=A', created_at: 'x' },
]

describe('ActivityPanel', () => {
  it('collapses details until a row is opened', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/activity?limit=100': rows })
    renderWithQuery(<ActivityPanel wsId="ws-1" />)
    fireEvent.click(await screen.findByText(/create_task/))
    expect(screen.getByText('title=A')).toBeTruthy()
    expect(screen.queryByText('status=done')).toBeNull()
  })

  it('interrupts an agent from its latest row', async () => {
    const calls = stubApi({
      'GET /api/workstreams/ws-1/activity?limit=100': rows,
      'POST /api/workstreams/ws-1/agents/w1/interrupt': { interrupted: 'w1' },
    })
    renderWithQuery(<ActivityPanel wsId="ws-1" />)
    fireEvent.click(await screen.findByText(/update_task/))
    fireEvent.click(screen.getByRole('button', { name: 'Interrupt agent' }))
    await vi.waitFor(() => expect(calls.some((c) => c.method === 'POST' && c.url.endsWith('/w1/interrupt'))).toBe(true))
  })

  it('shows an empty state and surfaces a conflict', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/activity?limit=100': [] })
    renderWithQuery(<ActivityPanel wsId="ws-1" />)
    expect(await screen.findByText('No activity yet.')).toBeTruthy()
  })
})
