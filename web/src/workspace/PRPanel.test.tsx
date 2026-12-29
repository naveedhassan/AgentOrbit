import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { PRPanel } from './PRPanel'
import { PRPage } from './PRPage'
import { ReviewInboxPage } from './ReviewInboxPage'
import { renderWithQuery, stubApi } from './testutil'

afterEach(() => vi.unstubAllGlobals())

const summary = (over = {}) => ({
  workstream_id: 'ws-1', task_id: 'TASK-1', number: 7, state: 'open', mergeable: 'mergeable', checks: 'success',
  review_state: 'none', head_sha: 'sha1', updated_at: 'x', task_title: 'feature', ...over,
})
const full = (over = {}) => ({
  pr: summary(over),
  detail: { title: 'Add feature', body: 'What changed', author: 'worker', url: 'https://github.com/o/r/pull/7', base: 'main', head: 'feat', commits: 2 },
  conversation: [{ kind: 'comment', user: 'carol', body: 'looks fine', created_at: 'x' }],
  files: [{ filename: 'a.go', status: 'modified', additions: 3, deletions: 1, patch: '@@ -1 +1 @@' }],
  checks: [{ name: 'ci', status: 'completed', conclusion: 'success' }],
})
const wsBody = (autofix = true) => ({
  id: 'ws-1', title: 'Alpha', worker_cap: 3, state: 'active', created_at: 'x', updated_at: 'x',
  settings: { autonomy: 'low', worker_cap: 3, pr_auto_fix: { ci: autofix, comments: autofix, conflicts: autofix, update_limit: 250 } },
})
const mount = (ui: React.ReactElement, at = '/workstreams/ws-1/prs?pr=7') =>
  renderWithQuery(<MemoryRouter initialEntries={[at]}>{ui}</MemoryRouter>)

const routes = (over = {}, ws = wsBody()) => ({
  'GET /api/workstreams/ws-1': ws,
  'GET /api/workstreams/ws-1/prs/7': full(over),
})

describe('PRPanel (dock list)', () => {
  it('lists rows with title, number, state and a check status, linking to the PR page', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/prs': [summary(), summary({ number: 8, task_title: 'second', checks: 'failure' })] })
    mount(<PRPanel wsId="ws-1" />, '/workstreams/ws-1/prs')
    const row = (await screen.findByText('feature')).closest('a')!
    expect(row).toHaveClass('row')
    expect(row.getAttribute('href')).toBe('/workstreams/ws-1/prs?pr=7')
    expect(row.textContent).toContain('#7')
    expect(screen.getByText('checks pass')).toBeTruthy()
    expect(screen.getByText('checks fail')).toBeTruthy()
  })

  it('shows an empty state', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/prs': [] })
    mount(<PRPanel wsId="ws-1" />, '/workstreams/ws-1/prs')
    expect(await screen.findByText('No pull requests yet.')).toBeTruthy()
  })
})

describe('PRPage (main area)', () => {
  it('has a header with state pill, repo, base and head, title and the right status column', async () => {
    stubApi(routes())
    mount(<PRPage wsId="ws-1" number={7} />)
    expect(await screen.findByRole('heading', { name: /Add feature/ })).toBeTruthy()
    expect(screen.getByText('Open')).toHaveClass('st', 'rv')
    expect(screen.getByText(/r #7 · main ← feat/)).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Review ▾' })).toHaveClass('btn', 'g')
    expect(screen.getByRole('button', { name: 'Merge ▾' })).toHaveClass('btn')
    const side = screen.getByLabelText('Status')
    expect(side.textContent).toContain('Merge statusReady')
    expect(side.textContent).toContain('ReviewsNone yet')
    expect(side.textContent).toContain('Checks1 / 1')
    expect(side.textContent).toContain('cisuccess')
    // Walkthrough and Validation are not built.
    expect(screen.queryByRole('tab', { name: 'Walkthrough' })).toBeNull()
    expect(screen.queryByRole('tab', { name: 'Validation' })).toBeNull()
    expect(screen.getAllByRole('tab').map((t) => t.textContent)).toEqual(['Conversation', 'Files changed (1)'])
  })

  it('shows conversation then files changed in diff style', async () => {
    stubApi(routes())
    mount(<PRPage wsId="ws-1" number={7} />)
    expect(await screen.findByText('What changed')).toBeTruthy()
    expect(screen.getByText('looks fine')).toBeTruthy()
    fireEvent.click(screen.getByRole('tab', { name: 'Files changed (1)' }))
    fireEvent.click(screen.getByText(/a\.go/))
    expect(screen.getByText('@@ -1 +1 @@').closest('.diff')).toBeTruthy()
  })

  it('shows the Autofix note only when PR auto-fix is on', async () => {
    stubApi(routes())
    mount(<PRPage wsId="ws-1" number={7} />)
    const note = await screen.findByText(/Autofix on/)
    expect(note.closest('.note')).toHaveClass('ok')
    expect(note.closest('.note')?.textContent).toContain('up to 250 updates')
    vi.unstubAllGlobals()
    stubApi(routes({}, wsBody(false)))
    mount(<PRPage wsId="ws-1" number={7} />)
    await screen.findAllByText('What changed')
    await vi.waitFor(() => expect(screen.queryAllByText(/Autofix on/)).toHaveLength(1))
  })

  it('merges only after a second click, with the chosen method', async () => {
    const calls = stubApi({ ...routes(), 'POST /api/workstreams/ws-1/prs/7/merge': { merged: 7 } })
    mount(<PRPage wsId="ws-1" number={7} />)
    await screen.findByText('What changed')
    fireEvent.click(screen.getByRole('button', { name: 'Merge ▾' }))
    fireEvent.change(screen.getByLabelText('Merge method'), { target: { value: 'rebase' } })
    fireEvent.click(screen.getByRole('button', { name: 'Merge' }))
    expect(calls.some((c) => c.method === 'POST')).toBe(false)
    fireEvent.click(screen.getByRole('button', { name: 'Confirm rebase merge' }))
    await vi.waitFor(() => expect(calls.some((c) => c.method === 'POST')).toBe(true))
    expect(calls.find((c) => c.method === 'POST')?.body).toEqual({ method: 'rebase' })
  })

  it('submits a review, requiring text unless approving', async () => {
    const calls = stubApi({ ...routes(), 'POST /api/workstreams/ws-1/prs/7/review': { reviewed: 7 } })
    mount(<PRPage wsId="ws-1" number={7} />)
    await screen.findByText('What changed')
    fireEvent.click(screen.getByRole('button', { name: 'Review ▾' }))
    const submit = screen.getByRole('button', { name: 'Submit review' }) as HTMLButtonElement
    expect(submit.disabled).toBe(true)
    fireEvent.change(screen.getByLabelText('Review type'), { target: { value: 'REQUEST_CHANGES' } })
    fireEvent.change(screen.getByLabelText('Review body'), { target: { value: 'fix it' } })
    fireEvent.click(submit)
    await vi.waitFor(() => expect(calls.some((c) => c.method === 'POST')).toBe(true))
    expect(calls.find((c) => c.method === 'POST')?.body).toEqual({ event: 'REQUEST_CHANGES', body: 'fix it' })
  })

  it('says when a change request on its own PR was posted as a comment', async () => {
    stubApi({
      ...routes(),
      'POST /api/workstreams/ws-1/prs/7/review': { reviewed: 7, event: 'COMMENT', note: 'Posted as a comment: GitHub does not let the author request changes.' },
    })
    mount(<PRPage wsId="ws-1" number={7} />)
    await screen.findByText('What changed')
    fireEvent.click(screen.getByRole('button', { name: 'Review ▾' }))
    fireEvent.change(screen.getByLabelText('Review type'), { target: { value: 'REQUEST_CHANGES' } })
    fireEvent.change(screen.getByLabelText('Review body'), { target: { value: 'fix it' } })
    fireEvent.click(screen.getByRole('button', { name: 'Submit review' }))
    expect(await screen.findByText(/Posted as a comment/)).toBeTruthy()
  })

  it('hides merge for a merged PR', async () => {
    stubApi(routes({ state: 'merged' }))
    mount(<PRPage wsId="ws-1" number={7} />)
    await screen.findByText('What changed')
    expect(screen.queryByRole('button', { name: 'Merge ▾' })).toBeNull()
    expect(screen.getByText('Merged', { selector: '.st' })).toHaveClass('dn')
  })
})

describe('ReviewInboxPage', () => {
  it('lists PRs across workstreams with links into the panel', async () => {
    stubApi({ 'GET /api/pr-inbox': [summary({ workstream_title: 'Alpha' }), summary({ workstream_id: 'ws-2', number: 9, workstream_title: 'Beta', task_title: 'other' })] })
    mount(<ReviewInboxPage />, '/reviews')
    const link = (await screen.findByText(/Alpha: #7 feature/)).closest('a')
    expect(link?.getAttribute('href')).toBe('/workstreams/ws-1/prs?pr=7')
    expect(screen.getByText(/Beta: #9 other/).closest('a')?.getAttribute('href')).toBe('/workstreams/ws-2/prs?pr=9')
  })

  it('shows an empty state', async () => {
    stubApi({ 'GET /api/pr-inbox': [] })
    mount(<ReviewInboxPage />, '/reviews')
    expect(await screen.findByText('Nothing is waiting for review.')).toBeTruthy()
  })
})
