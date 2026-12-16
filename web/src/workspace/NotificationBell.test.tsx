import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen, waitFor } from '@testing-library/react'
import { NotificationBell } from './NotificationBell'
import { renderWithQuery, stubApi } from './testutil'
import { invalidateForChange } from '../hooks'
import { QueryClient } from '@tanstack/react-query'

afterEach(() => vi.unstubAllGlobals())

const n = (id: number, over = {}) => ({
  id, workstream_id: 'ws-1', kind: 'ask_user', title: 'An agent is asking you a question',
  body: `Q${id}?`, created_at: 'x', ...over,
})

describe('NotificationBell', () => {
  it('shows the unacked count and lists items', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/notifications?unacked=1': [n(1), n(2, { kind: 'approval' })] })
    renderWithQuery(<NotificationBell wsId="ws-1" />)
    expect((await screen.findByTestId('notif-count')).textContent).toBe('2')
    fireEvent.click(screen.getByRole('button', { name: /Notifications/ }))
    expect(screen.getAllByTestId('notif-item').length).toBe(2)
    expect(screen.getByText('Q1?')).toBeTruthy()
    expect(screen.getByText('Approval')).toBeTruthy()
  })

  it('acks one and all', async () => {
    const calls = stubApi({
      'GET /api/workstreams/ws-1/notifications?unacked=1': [n(1), n(2)],
      'POST /api/workstreams/ws-1/notifications/ack/1': { acked: 1 },
      'POST /api/workstreams/ws-1/notifications/ack': { acked: 2 },
    })
    renderWithQuery(<NotificationBell wsId="ws-1" />)
    await screen.findByTestId('notif-count')
    fireEvent.click(screen.getByRole('button', { name: /Notifications/ }))
    fireEvent.click(screen.getAllByText('Dismiss')[0])
    await waitFor(() => expect(calls.some((c) => c.method === 'POST' && c.url.endsWith('/ack/1'))).toBe(true))
    fireEvent.click(screen.getByText('Dismiss all'))
    await waitFor(() => expect(calls.some((c) => c.method === 'POST' && c.url.endsWith('/notifications/ack'))).toBe(true))
  })

  it('shows an empty state and tolerates a failing endpoint', async () => {
    stubApi({})
    renderWithQuery(<NotificationBell wsId="ws-1" />)
    fireEvent.click(screen.getByRole('button', { name: /Notifications/ }))
    expect(screen.getByText('Nothing needs you.')).toBeTruthy()
  })

  it('a notifications change from the SSE stream invalidates the query', () => {
    const qc = new QueryClient()
    const spy = vi.spyOn(qc, 'invalidateQueries')
    invalidateForChange(qc, 'ws-1', { kind: 'notifications' })
    expect(spy).toHaveBeenCalledWith({ queryKey: ['workstream', 'ws-1', 'notifications'] })
  })
})
