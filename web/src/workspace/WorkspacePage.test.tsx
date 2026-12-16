import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { screen } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render } from '@testing-library/react'
import { WorkspacePage } from './WorkspacePage'
import { SidePanel } from './SidePanel'
import { stubApi } from './testutil'

class FakeES {
  addEventListener() {}
  close() {}
  onerror: (() => void) | null = null
}

beforeEach(() => vi.stubGlobal('EventSource', FakeES))
afterEach(() => vi.unstubAllGlobals())

const ws = { id: 'ws-1', title: 'Alpha', worker_cap: 3, state: 'active', created_at: 'x', updated_at: 'x' }

function at(path: string) {
  stubApi({
    'GET /api/workstreams/ws-1': ws,
    'GET /api/workstreams/ws-1/activity?limit=100': [],
    'GET /api/workstreams/ws-1/tasks': [],
    'GET /api/workstreams/ws-1/waiting': { approvals: [], in_review: [] },
  })
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <MemoryRouter initialEntries={[path]}>
        <Routes>
          <Route path="/workstreams/:id/:panel?" element={<WorkspacePage />} />
          <Route path="/" element={<p>home</p>} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

describe('WorkspacePage', () => {
  it('defaults to the chat panel and marks its tab', async () => {
    at('/workstreams/ws-1')
    expect(await screen.findByLabelText('Message the lead')).toBeTruthy()
    expect(screen.getByRole('tab', { name: 'Chat' })).toHaveAttribute('aria-selected', 'true')
  })

  it('picks the panel from the URL', async () => {
    at('/workstreams/ws-1/activity')
    expect(await screen.findByText('No activity yet.')).toBeTruthy()
    expect(screen.getByRole('tab', { name: 'Activity' })).toHaveAttribute('aria-selected', 'true')
  })

  it('keeps a chat beside another panel with ?side=chat', async () => {
    at('/workstreams/ws-1/activity?side=chat')
    expect(await screen.findByLabelText('Side chat')).toBeTruthy()
    expect(await screen.findByLabelText('Message the lead')).toBeTruthy()
    expect(screen.getByText('Hide side chat')).toBeTruthy()
  })

  it('falls back to chat for an unknown panel', async () => {
    at('/workstreams/ws-1/nope')
    expect(await screen.findByLabelText('Message the lead')).toBeTruthy()
  })
})

describe('SidePanel', () => {
  it('renders children next to a chat', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/activity?limit=100': [] })
    render(
      <QueryClientProvider client={new QueryClient()}>
        <SidePanel wsId="ws-1">
          <p>main view</p>
        </SidePanel>
      </QueryClientProvider>,
    )
    expect(screen.getByText('main view')).toBeTruthy()
    expect(await screen.findByLabelText('Message the lead')).toBeTruthy()
  })
})
