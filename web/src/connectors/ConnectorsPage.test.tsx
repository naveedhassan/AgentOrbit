import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { ConnectorsPage } from './ConnectorsPage'
import { ago, connectionPill } from './ServerRow'
import { renderWithQuery, stubApi } from '../workspace/testutil'
import type { Connector } from '../types'

afterEach(() => vi.unstubAllGlobals())

const base = { token_help: { scopes: [] as string[] }, built_in: false, mine: null, shared: null, needed_by: [] }
const github: Connector = {
  ...base,
  name: 'github',
  display_name: 'GitHub',
  auth_type: 'bearer',
  built_in: true,
  token_help: { url: 'https://github.com/settings/personal-access-tokens/new', scopes: ['repo', 'read:org'] },
  mine: { account: '@naveed', status: 'connected', last_error: '', last_used_at: new Date(Date.now() - 120_000).toISOString(), created_at: '2026-12-21T10:00:00Z' },
  needed_by: [{ factory: 'feature-work', required: true }],
}
const sentry: Connector = {
  ...base,
  name: 'sentry',
  display_name: 'Sentry',
  auth_type: 'bearer',
  mine: { account: 'n@acme.dev', status: 'failing', last_error: 'sentry answered 401 Unauthorized: token expired', last_used_at: '', created_at: '2026-12-01T10:00:00Z' },
}
const linear: Connector = { ...base, name: 'linear', display_name: 'Linear', auth_type: 'bearer', needed_by: [{ factory: 'maintenance-triage', required: false }] }
const jira: Connector = { ...base, name: 'jira', display_name: 'Jira', auth_type: 'bearer', shared: { account: '@bot', status: 'connected' } }
const docs: Connector = { ...base, name: 'docs', display_name: 'Docs search', auth_type: 'none' }
const all = [github, sentry, linear, jira, docs]

function mount(routes: Record<string, unknown> = {}) {
  const calls = stubApi({ 'GET /api/connectors': all, ...routes })
  renderWithQuery(
    <MemoryRouter>
      <ConnectorsPage />
    </MemoryRouter>,
  )
  return calls
}

const row = (name: string) => screen.getByTestId(`connector-${name}`)

describe('ConnectorsPage', () => {
  it('lists every catalog server with its pill, account and actions', async () => {
    mount()
    await screen.findByText('GitHub')
    expect(screen.getByRole('heading', { name: 'Connectors' })).toBeTruthy()
    expect(screen.getByRole('tab', { name: 'Your connections' })).toHaveAttribute('aria-selected', 'true')
    // Not an admin (who-am-I is not stubbed): no catalog tab.
    expect(screen.queryByRole('tab', { name: /Catalog/ })).toBeNull()

    const gh = within(row('github'))
    expect(gh.getByText('connected')).toHaveClass('st', 'dn')
    expect(row('github').textContent).toContain('As @naveed')
    expect(row('github').textContent).toContain('last used 2 min ago')
    expect(row('github').textContent).toContain('Used for MCP tools, branch pushes and pull requests.')
    expect(row('github').textContent).toContain('Needed by feature-work.')
    for (const b of ['Test', 'Replace token', 'Disconnect']) expect(gh.getByRole('button', { name: b })).toBeTruthy()

    const se = within(row('sentry'))
    expect(se.getByText('failing')).toHaveClass('st', 'fl')
    expect(row('sentry').textContent).toContain('last check: sentry answered 401 Unauthorized: token expired')
    expect(se.getByRole('button', { name: 'Replace token' })).toHaveClass('btn')
    expect(se.queryByRole('button', { name: 'Test' })).toBeNull()

    expect(within(row('linear')).getByText('not connected')).toHaveClass('st', 'td')
    expect(row('linear').textContent).toContain('Optional for maintenance-triage.')
    expect(within(row('linear')).getByRole('button', { name: 'Connect' })).toBeTruthy()

    expect(within(row('jira')).getByText('shared')).toHaveClass('st')
    expect(row('jira').textContent).toContain('shared connection as @bot')
    expect(within(row('jira')).getByRole('button', { name: 'Connect' })).toBeTruthy()

    expect(within(row('docs')).getByText('no sign-in')).toBeTruthy()
    expect(row('docs').textContent).toContain('Nothing to connect')
    expect(within(row('docs')).queryByRole('button')).toBeNull()
  })

  it('re-tests a connection and shows the result', async () => {
    const calls = mount({ 'POST /api/connectors/github/connection/test': { account: '@naveed', status: 'connected', error: '' } })
    await screen.findByText('GitHub')
    fireEvent.click(within(row('github')).getByRole('button', { name: 'Test' }))
    expect(await within(row('github')).findByText('✓ Connected as @naveed')).toBeTruthy()
    expect(calls.some((c) => c.method === 'POST' && c.url === '/api/connectors/github/connection/test')).toBe(true)
  })

  it('shows a failing re-test as an error', async () => {
    mount({ 'POST /api/connectors/github/connection/test': { account: '@naveed', status: 'failing', error: 'github answered 401 Unauthorized' } })
    await screen.findByText('GitHub')
    fireEvent.click(within(row('github')).getByRole('button', { name: 'Test' }))
    expect(await within(row('github')).findByText('github answered 401 Unauthorized')).toHaveClass('error')
  })

  it('asks before disconnecting, then deletes only on confirm', async () => {
    const calls = mount({ 'DELETE /api/connectors/github/connection': { disconnected: 'github' } })
    await screen.findByText('GitHub')
    fireEvent.click(within(row('github')).getByRole('button', { name: 'Disconnect' }))
    const confirm = within(row('github')).getByRole('group', { name: 'Disconnect GitHub?' })
    expect(confirm.textContent).toContain("won't be able to use it")
    fireEvent.click(within(confirm).getByRole('button', { name: 'Keep' }))
    expect(calls.some((c) => c.method === 'DELETE')).toBe(false)

    fireEvent.click(within(row('github')).getByRole('button', { name: 'Disconnect' }))
    fireEvent.click(within(within(row('github')).getByRole('group')).getByRole('button', { name: 'Disconnect' }))
    await waitFor(() => expect(calls.find((c) => c.method === 'DELETE')?.url).toBe('/api/connectors/github/connection'))
  })

  it('opens the connect modal for a server', async () => {
    mount()
    await screen.findByText('Linear')
    fireEvent.click(within(row('linear')).getByRole('button', { name: 'Connect' }))
    expect(await screen.findByRole('dialog', { name: 'Connect Linear' })).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(screen.queryByRole('dialog')).toBeNull()
    fireEvent.click(within(row('github')).getByRole('button', { name: 'Replace token' }))
    expect(await screen.findByRole('dialog', { name: 'Replace GitHub token' })).toBeTruthy()
  })

  it('shows why the list could not load', async () => {
    stubApi({ 'GET /api/connectors': new Response(JSON.stringify({ ok: false, error: 'connectors are not available' }), { status: 503 }) })
    renderWithQuery(
      <MemoryRouter>
        <ConnectorsPage />
      </MemoryRouter>,
    )
    expect(await screen.findByText('connectors are not available')).toHaveClass('error')
  })
})

const admin = { id: 'u-admin', username: 'root', is_admin: true }
const adminView = (c: Connector, extra: Partial<Connector> = {}): Connector => ({
  ...c,
  url: `https://${c.name}.example/mcp`,
  headers: {},
  users: [],
  user_count: 0,
  ...extra,
})

function mountAt(path: string, routes: Record<string, unknown>) {
  const calls = stubApi(routes)
  renderWithQuery(
    <MemoryRouter initialEntries={[path]}>
      <Routes>
        <Route path="/connectors/:tab?" element={<ConnectorsPage />} />
      </Routes>
    </MemoryRouter>,
  )
  return calls
}

describe('ConnectorsPage catalog tab', () => {
  const catalog = [
    adminView(github, { headers: { 'X-MCP-Toolsets': 'repos' }, users: ['naveed'], user_count: 1, shared: { account: '@bot', status: 'connected' } }),
    adminView(sentry),
    adminView(docs),
  ]

  it('shows the catalog to admins at /connectors/admin', async () => {
    mountAt('/connectors/admin', { 'GET /api/me': admin, 'GET /api/connectors': catalog })
    const tab = await screen.findByRole('tab', { name: /Catalog & shared/ })
    expect(tab).toHaveAttribute('aria-selected', 'true')
    expect(tab).toHaveAttribute('href', '/connectors/admin')
    expect(within(tab).getByText('admin')).toHaveClass('st', 'td')
    expect(screen.getByRole('tab', { name: 'Your connections' })).toHaveAttribute('aria-selected', 'false')
    expect(await screen.findByTestId('catalog-github')).toBeTruthy()
    expect(screen.getByRole('heading', { name: 'Catalog' })).toBeTruthy()
    expect(screen.getByTestId('catalog-github').textContent).toContain('1 user connected · shared: @bot')
    expect(screen.queryByTestId('connector-github')).toBeNull()
    expect(screen.getByRole('button', { name: '+ Add server' })).toBeTruthy()
  })

  it('opens the add form, the edit form and the shared connection form', async () => {
    mountAt('/connectors/admin', { 'GET /api/me': admin, 'GET /api/connectors': catalog })
    fireEvent.click(await screen.findByRole('button', { name: '+ Add server' }))
    expect(screen.getByRole('dialog', { name: 'Add server' })).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))

    fireEvent.click(within(screen.getByTestId('catalog-github')).getByRole('button', { name: 'Edit' }))
    expect(screen.getByRole('dialog', { name: 'Edit github' })).toBeTruthy()
    expect((screen.getByLabelText('Name') as HTMLInputElement).readOnly).toBe(true)
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))

    fireEvent.click(within(screen.getByTestId('catalog-sentry')).getByRole('button', { name: 'Add shared connection' }))
    expect(screen.getByRole('dialog', { name: 'Add shared Sentry connection' })).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    fireEvent.click(within(screen.getByTestId('catalog-github')).getByRole('button', { name: 'Replace shared token' }))
    expect(screen.getByRole('dialog', { name: 'Replace shared GitHub token' })).toBeTruthy()
  })

  it('switches between the tabs', async () => {
    mountAt('/connectors', { 'GET /api/me': admin, 'GET /api/connectors': catalog })
    expect(await screen.findByTestId('connector-github')).toBeTruthy()
    fireEvent.click(await screen.findByRole('tab', { name: /Catalog & shared/ }))
    expect(await screen.findByTestId('catalog-github')).toBeTruthy()
    fireEvent.click(screen.getByRole('tab', { name: 'Your connections' }))
    expect(await screen.findByTestId('connector-github')).toBeTruthy()
  })

  it('lists factories that refer to servers missing from the catalog', async () => {
    mountAt('/connectors/admin', {
      'GET /api/me': admin,
      'GET /api/connectors': catalog,
      'GET /api/connectors/unknown': [
        { factory: 'mine', name: 'wiki', required: false },
        { factory: 'self-improving', name: 'datadog', required: true },
        { factory: 'self-improving', name: 'pagerduty', required: true },
        { factory: 'self-improving', name: 'linear', required: false },
      ],
    })
    const card = (await screen.findByRole('heading', { name: 'Factories referring to unknown servers' })).closest('section')!
    expect(await within(card).findByTestId('unknown-self-improving')).toBeTruthy()
    expect(within(card).getByTestId('unknown-self-improving').textContent).toBe(
      "self-improving needs datadog and pagerduty, which aren't in the catalog. Workstreams from this factory can't start. " +
        "It also lists linear (optional), which isn't in the catalog: its agents run without it.",
    )
    expect(within(card).getByTestId('unknown-mine').textContent).toBe(
      "mine lists wiki (optional), which isn't in the catalog: its agents run without it.",
    )
    expect(within(card).getByRole('link', { name: 'mine' })).toHaveAttribute('href', '/factories/mine')
  })

  it('says when every factory server is in the catalog', async () => {
    mountAt('/connectors/admin', { 'GET /api/me': admin, 'GET /api/connectors': catalog, 'GET /api/connectors/unknown': [] })
    expect(await screen.findByText('Every server a published factory lists is in the catalog.')).toBeTruthy()
  })

  it('does not ask non-admins for unknown servers', async () => {
    const calls = mountAt('/connectors', { 'GET /api/me': { id: 'u-a', username: 'alice', is_admin: false }, 'GET /api/connectors': all })
    expect(await screen.findByTestId('connector-github')).toBeTruthy()
    expect(calls.some((c) => c.url === '/api/connectors/unknown')).toBe(false)
  })

  it('shows a non-admin their own connections at /connectors/admin', async () => {
    mountAt('/connectors/admin', { 'GET /api/me': { id: 'u-a', username: 'alice', is_admin: false }, 'GET /api/connectors': all })
    expect(await screen.findByTestId('connector-github')).toBeTruthy()
    expect(screen.getByRole('tab', { name: 'Your connections' })).toHaveAttribute('aria-selected', 'true')
    expect(screen.queryByRole('tab', { name: /Catalog/ })).toBeNull()
    expect(screen.queryByRole('button', { name: '+ Add server' })).toBeNull()
  })
})

describe('connector helpers', () => {
  it('picks the pill from the connection state', () => {
    expect(all.map((c) => connectionPill(c).label)).toEqual(['connected', 'failing', 'not connected', 'shared', 'no sign-in'])
  })

  it('formats relative times', () => {
    const now = Date.parse('2026-12-21T12:00:00Z')
    expect(ago('2026-12-21T11:59:30Z', now)).toBe('just now')
    expect(ago('2026-12-21T11:58:00Z', now)).toBe('2 min ago')
    expect(ago('2026-12-21T09:00:00Z', now)).toBe('3 h ago')
    expect(ago('2026-12-01T09:00:00Z', now)).toBe('1 Dec')
    expect(ago('nope', now)).toBe('')
  })
})
