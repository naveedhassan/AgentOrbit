import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { PRPanel } from './PRPanel'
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
const mount = (ui: React.ReactElement, at = '/workstreams/ws-1/prs?pr=7') =>
  renderWithQuery(<MemoryRouter initialEntries={[at]}>{ui}</MemoryRouter>)

describe('PRPanel', () => {
  it('shows conversation, files changed and checks', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/prs': [summary()], 'GET /api/workstreams/ws-1/prs/7': full() })
    mount(<PRPanel wsId="ws-1" />)
    expect(await screen.findByText('What changed')).toBeTruthy()
    expect(screen.getByText('looks fine')).toBeTruthy()
    fireEvent.click(screen.getByRole('tab', { name: 'Files changed (1)' }))
    fireEvent.click(screen.getByText(/a\.go/))
    expect(screen.getByText('@@ -1 +1 @@')).toBeTruthy()
    fireEvent.click(screen.getByRole('tab', { name: 'Checks (1)' }))
    expect(screen.getByText('ci')).toBeTruthy()
  })

  it('merges only after a second click, with the chosen method', async () => {
    const calls = stubApi({
      'GET /api/workstreams/ws-1/prs': [summary()],
      'GET /api/workstreams/ws-1/prs/7': full(),
      'POST /api/workstreams/ws-1/prs/7/merge': { merged: 7 },
    })
    mount(<PRPanel wsId="ws-1" />)
    await screen.findByText('What changed')
    fireEvent.change(screen.getByLabelText('Merge method'), { target: { value: 'rebase' } })
    fireEvent.click(screen.getByRole('button', { name: 'Merge' }))
    expect(calls.some((c) => c.method === 'POST')).toBe(false)
    fireEvent.click(screen.getByRole('button', { name: 'Confirm rebase merge' }))
    await vi.waitFor(() => expect(calls.some((c) => c.method === 'POST')).toBe(true))
    expect(calls.find((c) => c.method === 'POST')?.body).toEqual({ method: 'rebase' })
  })

  it('submits a review, requiring text unless approving', async () => {
    const calls = stubApi({
      'GET /api/workstreams/ws-1/prs': [summary()],
      'GET /api/workstreams/ws-1/prs/7': full(),
      'POST /api/workstreams/ws-1/prs/7/review': { reviewed: 7 },
    })
    mount(<PRPanel wsId="ws-1" />)
    await screen.findByText('What changed')
    const submit = screen.getByRole('button', { name: 'Submit review' }) as HTMLButtonElement
    expect(submit.disabled).toBe(true)
    fireEvent.change(screen.getByLabelText('Review type'), { target: { value: 'REQUEST_CHANGES' } })
    fireEvent.change(screen.getByLabelText('Review body'), { target: { value: 'fix it' } })
    fireEvent.click(submit)
    await vi.waitFor(() => expect(calls.some((c) => c.method === 'POST')).toBe(true))
    expect(calls.find((c) => c.method === 'POST')?.body).toEqual({ event: 'REQUEST_CHANGES', body: 'fix it' })
  })

  it('hides merge for a merged PR and shows an empty state', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/prs': [summary({ state: 'merged' })], 'GET /api/workstreams/ws-1/prs/7': full({ state: 'merged' }) })
    mount(<PRPanel wsId="ws-1" />)
    await screen.findByText('What changed')
    expect(screen.queryByRole('button', { name: 'Merge' })).toBeNull()
    vi.unstubAllGlobals()
    stubApi({ 'GET /api/workstreams/ws-1/prs': [] })
    mount(<PRPanel wsId="ws-1" />, '/workstreams/ws-1/prs')
    expect(await screen.findByText('No pull requests yet.')).toBeTruthy()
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
