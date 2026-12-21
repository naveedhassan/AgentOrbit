import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { SetupWizard } from './SetupWizard'
import { renderWithQuery, stubApi } from './workspace/testutil'

afterEach(() => vi.unstubAllGlobals())

const factory = (name: string, title: string, description: string, extra: object) => ({
  id: `id-${name}`, name, title, description, built_in: true, version: 1, version_id: `v-${name}`, workers: ['lead', 'worker'], ...extra,
})
const factories = [
  factory('feature-work', 'Feature work', 'Build features.', { goal_prompt: 'Describe it', goal_hints: ['Name the files.'], settings: { autonomy: 'medium', worker_cap: 4 } }),
  factory('research', 'Research', 'Answer questions.', { goal_prompt: 'Q', goal_hints: ['State the decision.'], settings: { autonomy: 'high' } }),
]
const ready = { connectors: [{ name: 'github', required: true, source: 'shared', account: '@bot' }], repo: null, can_start: true }
const mount = (onCancel = () => {}) => renderWithQuery(<MemoryRouter><SetupWizard onCancel={onCancel} /></MemoryRouter>)

describe('SetupWizard (create modal)', () => {
  it('is a dialog with the factory heading, option cards and the three field blocks', async () => {
    stubApi({ 'GET /api/factories': factories })
    mount()
    const dialog = screen.getByRole('dialog')
    expect(dialog).toHaveClass('modal')
    expect(screen.getByRole('heading', { name: 'Start from a factory' }).querySelector('u')?.textContent).toBe('factory')
    const cards = await screen.findAllByRole('radio', { name: /Feature work|Research/ })
    expect(cards).toHaveLength(2)
    expect(cards[0]).toHaveClass('opt')
    expect(cards[0].textContent).toContain('Build features.')
    expect(screen.getByLabelText(/Where it runs/)).toBeTruthy()
    expect(screen.getByLabelText('Repository')).toBeTruthy()
    expect(screen.getByText(/Advanced · models and autonomy/)).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Start workstream' })).toBeDisabled()
  })

  it('creates with factory, title, goal, repo and chosen autonomy, in one screen', async () => {
    const calls = stubApi({
      'GET /api/factories': factories,
      'POST /api/workstreams/preflight': ready,
      'POST /api/workstreams': { id: 'ws-9', title: 'T' },
    })
    mount()
    fireEvent.click(await screen.findByRole('radio', { name: /Feature work/ }))
    expect(screen.getByRole('radio', { name: /Feature work/ })).toHaveClass('sel')
    expect(screen.getByTestId('goal-hints').textContent).toContain('Name the files.')
    // Autonomy defaults to the factory's x-agentorbit autonomy.
    expect(screen.getByLabelText('Medium')).toBeChecked()
    fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'T' } })
    fireEvent.change(screen.getByLabelText('Goal'), { target: { value: 'ship' } })
    fireEvent.change(screen.getByLabelText('Repository'), { target: { value: 'https://github.com/o/r' } })
    fireEvent.click(screen.getByLabelText('High'))
    fireEvent.click(screen.getByRole('button', { name: 'Start workstream' }))
    await vi.waitFor(() => expect(calls.some((c) => c.method === 'POST' && c.url === '/api/workstreams')).toBe(true))
    expect(calls.find((c) => c.method === 'POST' && c.url === '/api/workstreams')?.body).toEqual({
      title: 'T', repo_url: 'https://github.com/o/r', goal: 'ship', factory: 'feature-work', autonomy: 'high',
    })
  })

  it('closes with Cancel, Escape and a backdrop click, but not on a click inside', async () => {
    stubApi({ 'GET /api/factories': factories })
    const onCancel = vi.fn()
    mount(onCancel)
    fireEvent.mouseDown(screen.getByRole('dialog'))
    expect(onCancel).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(onCancel).toHaveBeenCalledTimes(1)
    fireEvent.keyDown(document, { key: 'Escape' })
    expect(onCancel).toHaveBeenCalledTimes(2)
    fireEvent.mouseDown(screen.getByTestId('modal-backdrop'))
    expect(onCancel).toHaveBeenCalledTimes(3)
  })

  it('shows the create error', async () => {
    stubApi({ 'GET /api/factories': factories })
    mount()
    fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'T' } })
    fireEvent.click(screen.getByRole('button', { name: 'Start workstream' }))
    expect(await screen.findByText('not found')).toBeTruthy()
  })
})

describe('SetupWizard connectors check', () => {
  afterEach(() => sessionStorage.clear())

  const missing = {
    connectors: [
      { name: 'github', required: true, source: 'none', account: '' },
      { name: 'docs', required: false, source: 'no_auth', account: '' },
      { name: 'sentry', required: false, source: 'none', account: '' },
    ],
    repo: null,
    can_start: false,
  }

  const fill = async () => {
    fireEvent.click(await screen.findByRole('radio', { name: /Feature work/ }))
    fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'T' } })
  }

  it('checks the picked factory and keeps Start off while a required server is missing', async () => {
    const calls = stubApi({ 'GET /api/factories': factories, 'POST /api/workstreams/preflight': missing })
    mount()
    await fill()
    const check = await screen.findByTestId('connector-checklist')
    await within(check).findByText(/not connected$/)
    expect(calls.find((c) => c.url === '/api/workstreams/preflight')?.body).toEqual({ factory: 'feature-work', repo_url: '' })
    const rows = within(check).getAllByRole('listitem')
    expect(rows[0].textContent).toContain('✗')
    expect(rows[0].textContent).toContain('github · not connected')
    expect(within(rows[0]).getByRole('link', { name: 'Connect' }).getAttribute('href')).toBe('/connectors?return=wizard')
    expect(rows[1].textContent).toContain('✓')
    expect(rows[1].textContent).toContain('docs · no sign-in needed')
    expect(rows[2].textContent).toContain('!')
    expect(rows[2].textContent).toContain('optional, not connected')
    expect(screen.getByRole('button', { name: 'Start workstream' })).toBeDisabled()
  })

  it('checks the repository when the field loses focus and says whose token reached it', async () => {
    const calls = stubApi({
      'GET /api/factories': factories,
      'POST /api/workstreams/preflight': (b: unknown) => {
        const repo = (b as { repo_url: string }).repo_url
        if (repo === '') return ready
        return repo.endsWith('/private')
          ? { ...ready, repo: { repo: 'o/private', checked_with: 'shared', account: '@bot', ok: false, error: 'Repo o/private is not reachable as the shared GitHub connection (@bot): GitHub answered 404 Not Found' }, can_start: false }
          : { ...ready, repo: { repo: 'o/r', checked_with: 'yours', account: '@me', ok: true, error: '' } }
      },
    })
    mount()
    await fill()
    const repo = screen.getByLabelText('Repository')
    fireEvent.change(repo, { target: { value: 'https://github.com/o/r' } })
    fireEvent.blur(repo)
    expect(await screen.findByText('Repo: o/r reachable as @me')).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Start workstream' })).toBeEnabled()
    expect(calls.filter((c) => c.url === '/api/workstreams/preflight').map((c) => (c.body as { repo_url: string }).repo_url)).toEqual(['', 'https://github.com/o/r'])

    fireEvent.change(repo, { target: { value: 'https://github.com/o/private' } })
    fireEvent.blur(repo)
    expect(await screen.findByText(/not reachable as the shared GitHub connection \(@bot\)/)).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Start workstream' })).toBeDisabled()
  })

  it('Connect keeps the draft; the reopened wizard rechecks and turns Start back on', async () => {
    let connected = false
    const calls = stubApi({
      'GET /api/factories': factories,
      'POST /api/workstreams/preflight': () => (connected ? ready : missing),
    })
    const onCancel = vi.fn()
    const first = mount(onCancel)
    await fill()
    fireEvent.change(screen.getByLabelText('Goal'), { target: { value: 'ship' } })
    await screen.findByText(/not connected$/)
    expect(screen.getByRole('button', { name: 'Start workstream' })).toBeDisabled()
    fireEvent.click(within(screen.getByTestId('connector-checklist')).getAllByRole('link', { name: 'Connect' })[0])
    expect(onCancel).toHaveBeenCalledTimes(1)
    first.unmount()

    // The user connects GitHub on the Connectors page, then comes back.
    connected = true
    const before = calls.length
    mount()
    expect(screen.getByLabelText('Name')).toHaveValue('T')
    expect(screen.getByLabelText('Goal')).toHaveValue('ship')
    expect(await screen.findByRole('radio', { name: /Feature work/ })).toHaveAttribute('aria-checked', 'true')
    await vi.waitFor(() => expect(screen.getByTestId('connector-checklist').textContent).toContain('github · shared as @bot'))
    expect(calls.slice(before).some((c) => c.url === '/api/workstreams/preflight')).toBe(true)
    expect(screen.getByRole('button', { name: 'Start workstream' })).toBeEnabled()
    // The draft fills one wizard only.
    expect(sessionStorage.length).toBe(0)
  })

  it('a 409 on create shows the check, even with no factory picked', async () => {
    stubApi({
      'GET /api/factories': factories,
      'POST /api/workstreams/preflight': missing,
      'POST /api/workstreams': () =>
        new Response(JSON.stringify({ ok: false, error: "This workstream can't start yet: github is not connected.", data: missing }), { status: 409 }),
    })
    mount()
    expect(screen.queryByTestId('connector-checklist')).toBeNull()
    fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'T' } })
    fireEvent.click(screen.getByRole('button', { name: 'Start workstream' }))
    const check = await screen.findByTestId('connector-checklist')
    await vi.waitFor(() => expect(check.textContent).toContain('github · not connected'))
    expect(screen.getByText(/can't start yet: see Connectors above/)).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Start workstream' })).toBeDisabled()
  })
})
