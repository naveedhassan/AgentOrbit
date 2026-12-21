import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { App } from './App'
import { reply, stubApi } from './workspace/testutil'

class FakeES {
  addEventListener() {}
  close() {}
  onerror: (() => void) | null = null
}
beforeEach(() => vi.stubGlobal('EventSource', FakeES))
afterEach(() => vi.unstubAllGlobals())

const w = (id: string, title: string, state = 'active') => ({ id, title, worker_cap: 3, state, created_at: 'x', updated_at: 'x', settings: { autonomy: 'low', worker_cap: 3 } })
const factories = [{ id: 'core', name: 'core', title: 'Core Engineering', description: 'd', built_in: true, version: 1, version_id: 'v1', goal_prompt: 'g', goal_hints: [], settings: {}, workers: [] }]

function mount(path: string, routes: Record<string, unknown> = {}) {
  stubApi({
    'GET /api/workstreams': [w('ws-1', 'Core Engineering'), w('ws-2', 'Go to TS migration', 'paused'), w('ws-3', 'Nightly vuln scan')],
    'GET /api/workstreams/ws-1/waiting': { approvals: [], in_review: [] },
    'GET /api/workstreams/ws-2/waiting': { approvals: [], in_review: [] },
    'GET /api/workstreams/ws-3/waiting': { approvals: [{ execution_id: 'e', role: 'worker', kind: 'question', question: 'q', gated_at: 'x' }], in_review: [] },
    'GET /api/factories': factories,
    'GET /api/me': { id: 'u-admin', username: 'root', is_admin: true },
    // Without it the workspace page redirects to / on the 404, racing the sidebar assertions.
    'GET /api/workstreams/ws-1': w('ws-1', 'Core Engineering'),
    ...routes,
  })
  return render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <MemoryRouter initialEntries={[path]}>
        <App />
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

describe('App shell', () => {
  it('shows the sidebar on every page with the nav items and the live workstream list', async () => {
    mount('/reviews', { 'GET /api/pr-inbox': [] })
    const sb = await screen.findByRole('complementary', { name: 'Navigation' })
    expect(within(sb).getByText('AgentOrbit')).toBeTruthy()
    for (const name of ['+ New workstream', 'Executions', 'Automations', 'Reviews', 'Connectors', 'Factories', 'Sign out']) {
      expect(within(sb).getByText(name)).toBeTruthy()
    }
    expect(await within(sb).findByText('Hosts')).toBeTruthy() // admin
    expect(within(sb).getByText('Workstreams')).toBeTruthy()
    expect(await within(sb).findByText('Core Engineering')).toBeTruthy()
    expect(within(sb).getByText('Go to TS migration')).toBeTruthy()
    expect(within(sb).queryByText('Recent')).toBeNull()
    expect(document.querySelector('nav')).toBeNull()
  })

  it('marks paused and waiting workstreams with the amber dot and highlights the open one', async () => {
    mount('/workstreams/ws-1')
    const sb = await screen.findByRole('complementary', { name: 'Navigation' })
    const dotOf = (t: string) => within(sb).getByText(t).querySelector('.dot')!
    const active = within(sb).getByText('Core Engineering')
    expect(active).toHaveClass('on')
    expect(dotOf('Core Engineering')).not.toHaveClass('w')
    expect(dotOf('Go to TS migration')).toHaveClass('w')
    await vi.waitFor(() => expect(dotOf('Nightly vuln scan')).toHaveClass('w'))
  })

  it('points Automations at the open workstream, else at the dashboard', async () => {
    mount('/workstreams/ws-1')
    const sb = await screen.findByRole('complementary', { name: 'Navigation' })
    expect(within(sb).getByText('Automations').getAttribute('href')).toBe('/workstreams/ws-1/automations')
    expect(within(sb).getByText('Executions').getAttribute('href')).toBe('/dashboard')
  })

  it('shows the empty state at / and opens the create modal from it', async () => {
    mount('/')
    expect(await screen.findByTestId('empty-state')).toBeTruthy()
    expect(screen.getByText(/Pick a workstream from the sidebar/)).toBeTruthy()
    // The old inline form is gone.
    expect(screen.queryByLabelText('Title')).toBeNull()
    fireEvent.click(within(screen.getByTestId('empty-state')).getByRole('button', { name: '+ New workstream' }))
    expect(await screen.findByRole('dialog')).toBeTruthy()
  })

  it('opens the create modal from the sidebar and closes it with Escape', async () => {
    mount('/')
    const sb = await screen.findByRole('complementary', { name: 'Navigation' })
    fireEvent.click(within(sb).getByText('+ New workstream'))
    expect(await screen.findByRole('radio', { name: /Core Engineering/ })).toBeTruthy()
    fireEvent.keyDown(document, { key: 'Escape' })
    expect(screen.queryByRole('dialog')).toBeNull()
  })

  it('links Connectors for everyone and Hosts only for admins, in the sidebar and the mobile bar', async () => {
    mount('/reviews', { 'GET /api/pr-inbox': [], 'GET /api/me': { id: 'u-a', username: 'alice', is_admin: false } })
    const sb = await screen.findByRole('complementary', { name: 'Navigation' })
    const mbar = document.querySelector('.mbar') as HTMLElement
    await within(sb).findByText('Core Engineering')
    await vi.waitFor(() => expect(within(sb).getByText('Connectors').getAttribute('href')).toBe('/connectors'))
    expect(within(mbar).getByText('Connectors').getAttribute('href')).toBe('/connectors')
    expect(within(sb).queryByText('Hosts')).toBeNull()
    expect(within(mbar).queryByText('Hosts')).toBeNull()
  })

  it('shows Hosts in the mobile bar for an admin', async () => {
    mount('/reviews', { 'GET /api/pr-inbox': [] })
    await screen.findByRole('complementary', { name: 'Navigation' })
    const mbar = document.querySelector('.mbar') as HTMLElement
    expect(await within(mbar).findByText('Hosts')).toBeTruthy()
  })

  it('hides Hosts when who-am-I fails', async () => {
    mount('/reviews', { 'GET /api/pr-inbox': [], 'GET /api/me': reply('Internal error', 500) })
    const sb = await screen.findByRole('complementary', { name: 'Navigation' })
    await within(sb).findByText('Core Engineering')
    expect(within(sb).queryByText('Hosts')).toBeNull()
  })

  it('opens the Connectors page', async () => {
    mount('/connectors', { 'GET /api/connectors': [] })
    expect(await screen.findByRole('heading', { name: 'Connectors' })).toBeTruthy()
    expect(await screen.findByText('The catalog is empty. An admin can add servers.')).toBeTruthy()
  })

  it('shows the login page on 401', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => reply('unauthorized', 401)))
    render(
      <QueryClientProvider client={new QueryClient()}>
        <MemoryRouter>
          <App />
        </MemoryRouter>
      </QueryClientProvider>,
    )
    expect(await screen.findByRole('button', { name: 'Sign in' })).toBeTruthy()
    expect(screen.queryByRole('complementary', { name: 'Navigation' })).toBeNull()
  })

  it('comes back from Connectors to the new workstream it left, with what was typed', async () => {
    sessionStorage.setItem(
      'agentorbit.wizardDraft',
      JSON.stringify({ factory: 'core', title: 'Ship it', goal: 'g', repo: '', autonomy: '', from: '/reviews' }),
    )
    mount('/connectors?return=wizard', {
      'GET /api/connectors': [],
      'GET /api/pr-inbox': [],
      'POST /api/workstreams/preflight': { connectors: [], repo: null, can_start: true },
    })
    // The tabs keep the way back.
    expect((await screen.findByRole('tab', { name: 'Your connections' })).getAttribute('href')).toBe('/connectors?return=wizard')
    expect(screen.queryByRole('dialog')).toBeNull()
    fireEvent.click(screen.getByRole('link', { name: '← Back to the new workstream' }))
    const dialog = await screen.findByRole('dialog')
    expect(within(dialog).getByLabelText('Name')).toHaveValue('Ship it')
    expect(await within(dialog).findByText('This factory needs no connectors.')).toBeTruthy()
    sessionStorage.clear()
  })

  it('shows no way back on the Connectors page when not coming from the wizard', async () => {
    mount('/connectors', { 'GET /api/connectors': [] })
    await screen.findByRole('tab', { name: 'Your connections' })
    expect(screen.queryByRole('link', { name: /Back to the new workstream/ })).toBeNull()
  })
})
