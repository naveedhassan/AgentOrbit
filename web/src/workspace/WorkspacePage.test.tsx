import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen, within } from '@testing-library/react'
import { MemoryRouter, Route, Routes, useLocation } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render } from '@testing-library/react'
import { WorkspacePage } from './WorkspacePage'
import { stubApi } from './testutil'

class FakeES {
  addEventListener() {}
  close() {}
  onerror: (() => void) | null = null
}

beforeEach(() => vi.stubGlobal('EventSource', FakeES))
afterEach(() => vi.unstubAllGlobals())

const ws = { id: 'ws-1', title: 'Alpha', worker_cap: 3, state: 'active', settings: { autonomy: 'medium', worker_cap: 3 }, created_at: 'x', updated_at: 'x' }
const pr = (n: number) => ({
  workstream_id: 'ws-1', task_id: 'TASK-1', number: n, state: 'open', mergeable: 'mergeable', checks: 'success',
  review_state: 'none', head_sha: 's', updated_at: 'x', task_title: `feature ${n}`,
})
const prFull = (n: number) => ({
  pr: pr(n),
  detail: { title: `PR title ${n}`, body: `body ${n}`, author: 'worker', url: `https://github.com/o/r/pull/${n}`, base: 'main', head: 'feat', commits: 1 },
  conversation: [], files: [], checks: [],
})

function Where() {
  const l = useLocation()
  return <p data-testid="where">{l.pathname + l.search}</p>
}

function at(path: string, extra: Record<string, unknown> = {}) {
  stubApi({
    'GET /api/workstreams/ws-1': ws,
    'GET /api/workstreams/ws-1/activity?limit=100': [],
    'GET /api/workstreams/ws-1/tasks': [],
    'GET /api/workstreams/ws-1/agents': [],
    'GET /api/workstreams/ws-1/notifications?unacked=1': [],
    'GET /api/workstreams/ws-1/waiting': { approvals: [], in_review: [] },
    'GET /api/workstreams/ws-1/prs': [pr(6), pr(7)],
    'GET /api/workstreams/ws-1/prs/6': prFull(6),
    'GET /api/workstreams/ws-1/prs/7': prFull(7),
    'GET /api/workstreams/ws-1/files': [
      { path: 'notes', dir: true, size: 0 },
      { path: 'notes/plan.md', dir: false, size: 7 },
    ],
    'GET /api/workstreams/ws-1/files/notes/plan.md': { path: 'notes/plan.md', size: 7, content: '# plan\n', truncated: false, binary: false, etag: 'e1' },
    'GET /api/workstreams/ws-1/automations': [],
    ...extra,
  })
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <MemoryRouter initialEntries={[path]}>
        <Routes>
          <Route path="/workstreams/:id/:panel?" element={<><WorkspacePage /><Where /></>} />
          <Route path="/" element={<p>home</p>} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

const dockTab = (name: string) => within(screen.getByRole('tablist', { name: 'Workspace panels' })).getByRole('tab', { name })

describe('WorkspacePage', () => {
  it('shows chat in the middle and the Tasks dock tab by default', async () => {
    at('/workstreams/ws-1')
    expect(await screen.findByLabelText('Message the orchestrator')).toBeTruthy()
    expect(dockTab('Tasks')).toHaveAttribute('aria-selected', 'true')
    expect(screen.getByLabelText('Task funnel')).toBeTruthy()
    expect(await screen.findByRole('heading', { name: 'Alpha' })).toBeTruthy()
  })

  it('has the six dock tabs in the mockup order', async () => {
    at('/workstreams/ws-1')
    await screen.findByLabelText('Message the orchestrator')
    const tabs = within(screen.getByRole('tablist', { name: 'Workspace panels' })).getAllByRole('tab')
    expect(tabs.map((t) => t.textContent)).toEqual(['Tasks', 'Agents', 'PRs', 'Files', 'Automations', 'Settings'])
  })

  it('picks the dock panel from the URL and keeps the chat', async () => {
    at('/workstreams/ws-1/agents')
    expect(await screen.findByText('0 running')).toBeTruthy()
    expect(dockTab('Agents')).toHaveAttribute('aria-selected', 'true')
    expect(screen.getByLabelText('Message the orchestrator')).toBeTruthy()
  })

  it.each([
    ['chat', '/workstreams/ws-1/tasks'],
    ['overview', '/workstreams/ws-1/tasks'],
    ['activity', '/workstreams/ws-1/tasks'],
    ['board', '/workstreams/ws-1/tasks?view=board'],
    ['nope', '/workstreams/ws-1'],
  ])('redirects the old key %s', async (key, to) => {
    at(`/workstreams/ws-1/${key}`)
    await screen.findByLabelText('Message the orchestrator')
    // "nope" lands on the default panel, whose URL has no segment.
    expect(screen.getByTestId('where').textContent).toBe(to)
  })

  it('has an Orchestrator tab, the state pill and the bell in the top bar', async () => {
    at('/workstreams/ws-1')
    await screen.findByLabelText('Message the orchestrator')
    const main = screen.getByRole('tablist', { name: 'Main views' })
    expect(within(main).getAllByRole('tab').map((t) => t.textContent)).toEqual(['Orchestrator'])
    expect(within(main).getByRole('tab', { name: 'Orchestrator' })).toHaveAttribute('aria-selected', 'true')
    expect(await screen.findByText('active')).toHaveClass('badge')
    expect(screen.getByLabelText('Notifications (0)')).toBeTruthy()
  })

  it('opens a PR in the main area from the PRs tab, adds a PR tab, and Orchestrator returns to chat', async () => {
    at('/workstreams/ws-1/prs')
    const row = (await screen.findByText('feature 6')).closest('a')!
    fireEvent.click(row)
    expect(await screen.findByRole('heading', { name: /PR title 6/ })).toBeTruthy()
    expect(screen.queryByLabelText('Message the orchestrator')).toBeNull()
    expect(screen.getByTestId('where').textContent).toBe('/workstreams/ws-1/prs?pr=6')
    const main = screen.getByRole('tablist', { name: 'Main views' })
    expect(within(main).getByRole('tab', { name: 'PR #6' })).toHaveAttribute('aria-selected', 'true')
    expect(within(main).getByRole('tab', { name: 'Orchestrator' })).toHaveAttribute('aria-selected', 'false')
    // A second PR gets its own tab; the first stays.
    fireEvent.click(screen.getByText('feature 7').closest('a')!)
    await screen.findByRole('heading', { name: /PR title 7/ })
    expect(within(main).getAllByRole('tab').map((t) => t.textContent)).toEqual(['Orchestrator', 'PR #6', 'PR #7'])
    fireEvent.click(within(main).getByRole('tab', { name: 'Orchestrator' }))
    expect(await screen.findByLabelText('Message the orchestrator')).toBeTruthy()
    expect(within(main).getByRole('tab', { name: 'PR #7' })).toBeTruthy()
  })

  it('survives a reload on ?pr=6', async () => {
    at('/workstreams/ws-1/prs?pr=6')
    expect(await screen.findByRole('heading', { name: /PR title 6/ })).toBeTruthy()
    expect(screen.getByRole('tab', { name: 'PR #6' })).toHaveAttribute('aria-selected', 'true')
  })

  it('lists files in the dock and opens one in the main area', async () => {
    at('/workstreams/ws-1/files')
    fireEvent.click(await screen.findByRole('button', { name: 'plan.md' }))
    expect(await screen.findByRole('heading', { name: 'plan' })).toBeTruthy() // markdown rendered in the main column
    expect(screen.queryByLabelText('Message the orchestrator')).toBeNull()
    expect(screen.getByTestId('where').textContent).toBe('/workstreams/ws-1/files?file=notes%2Fplan.md')
    expect(screen.getByRole('tab', { name: 'plan.md' })).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Edit' })).toBeTruthy()
  })

  it('switching dock tabs keeps an open PR page', async () => {
    at('/workstreams/ws-1/prs?pr=6')
    await screen.findByRole('heading', { name: /PR title 6/ })
    fireEvent.click(dockTab('Agents'))
    expect(await screen.findByText('0 running')).toBeTruthy()
    expect(screen.getByRole('heading', { name: /PR title 6/ })).toBeTruthy()
  })

  it('shows the settings summary rows above the form', async () => {
    at('/workstreams/ws-1/settings', { 'GET /api/workstreams/ws-1/usage': { executions: [{}, {}], roles: {}, total: { prompt_tokens: 0, completion_tokens: 0, requests: 12, usd: null }, price_model: '', priced: false, budget_usd: 0, over_budget: false } })
    const summary = await screen.findByTestId('settings-summary')
    expect(within(summary).getByText('Medium')).toBeTruthy()
    expect(within(summary).getByText('Worker cap')).toBeTruthy()
    expect(await within(summary).findByText('2 agents · 12 requests')).toBeTruthy()
    expect(await screen.findByLabelText('Title')).toBeTruthy()
  })

  it('redirects home when the workstream is gone', async () => {
    at('/workstreams/ws-1', { 'GET /api/workstreams/ws-1': undefined })
    expect(await screen.findByText('home')).toBeTruthy()
  })
})
