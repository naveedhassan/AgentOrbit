import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { CatalogRow, nameList, signInLabel } from './CatalogRow'
import { renderWithQuery, reply, stubApi } from '../workspace/testutil'
import type { Connector } from '../types'

afterEach(() => vi.unstubAllGlobals())

const base = { token_help: { scopes: [] as string[] }, built_in: false, mine: null, shared: null, needed_by: [], headers: {}, users: [], user_count: 0 }
const github: Connector = {
  ...base,
  name: 'github',
  display_name: 'GitHub',
  auth_type: 'bearer',
  built_in: true,
  url: 'https://api.githubcopilot.com/mcp/',
  headers: { 'X-MCP-Toolsets': 'repos,issues,pull_requests' },
  users: ['alice', 'bob', 'carol'],
  user_count: 3,
  shared: { account: '@agentorbit-bot', status: 'connected' },
}
const docs: Connector = { ...base, name: 'docs', display_name: 'Docs search', auth_type: 'none', url: 'https://docs.example.com/mcp', needed_by: [{ factory: 'research', required: false }] }
const sentry: Connector = { ...base, name: 'sentry', display_name: 'Sentry', auth_type: 'bearer', url: 'https://mcp.sentry.dev/mcp', users: ['alice'], user_count: 1 }

function mount(c: Connector, routes: Record<string, unknown> = {}) {
  const calls = stubApi(routes)
  const onEdit = vi.fn()
  const onShared = vi.fn()
  renderWithQuery(
    <ul>
      <CatalogRow c={c} onEdit={onEdit} onShared={onShared} />
    </ul>,
  )
  return { calls, onEdit, onShared, row: within(screen.getByTestId(`catalog-${c.name}`)) }
}

describe('CatalogRow', () => {
  it('shows a built-in server with its URL, headers, users and shared connection, and no Remove', () => {
    const { row, onEdit, onShared } = mount(github)
    const el = screen.getByTestId('catalog-github')
    expect(row.getByText("built-in · can't be removed")).toHaveClass('st', 'td')
    expect(row.getByText('https://api.githubcopilot.com/mcp/').tagName).toBe('CODE')
    expect(el.textContent).toContain('· token · headers: X-MCP-Toolsets: repos,issues,pull_requests')
    expect(el.textContent).toContain('3 users connected · shared: @agentorbit-bot')
    expect(row.queryByRole('button', { name: 'Remove' })).toBeNull()
    fireEvent.click(row.getByRole('button', { name: 'Edit' }))
    expect(onEdit).toHaveBeenCalledWith(github)
    fireEvent.click(row.getByRole('button', { name: 'Replace shared token' }))
    expect(onShared).toHaveBeenCalledWith(github)
  })

  it('needs no connection for a server without sign-in', () => {
    const { row } = mount(docs)
    const el = screen.getByTestId('catalog-docs')
    expect(el.textContent).toContain('Docs search')
    expect(el.textContent).toContain('no sign-in')
    expect(el.textContent).toContain('No connection needed')
    expect(row.queryByRole('button', { name: /shared/ })).toBeNull()
    expect(row.getByRole('button', { name: 'Remove' })).toBeTruthy()
  })

  it('offers a shared connection when there is none', () => {
    const { row, onShared } = mount(sentry)
    expect(screen.getByTestId('catalog-sentry').textContent).toContain('1 user connected · no shared connection')
    fireEvent.click(row.getByRole('button', { name: 'Add shared connection' }))
    expect(onShared).toHaveBeenCalledWith(sentry)
  })

  it('shows a failing shared connection with its error', () => {
    const failing = { ...sentry, shared: { account: '', status: 'failing' as const, last_error: 'sentry answered 401 Unauthorized' } }
    const { row } = mount(failing)
    expect(row.getByText('failing')).toHaveClass('st', 'fl')
    expect(screen.getByTestId('catalog-sentry').textContent).toContain('sentry answered 401 Unauthorized')
    expect(row.getByRole('button', { name: 'Replace shared token' })).not.toHaveClass('g')
  })

  it('confirms a removal naming who loses a connection, and removes only on confirm', async () => {
    const withShared = { ...sentry, users: ['alice', 'bob'], user_count: 2, shared: { account: '@bot', status: 'connected' as const }, needed_by: [{ factory: 'maintenance-triage', required: true }] }
    const { row, calls } = mount(withShared, { 'DELETE /api/connectors/sentry': { removed: 'sentry', users: ['alice', 'bob'], had_shared: true, factories: [] } })
    fireEvent.click(row.getByRole('button', { name: 'Remove' }))
    const confirm = row.getByRole('group', { name: 'Remove sentry?' })
    expect(confirm.textContent).toContain('This also deletes the connections of alice and bob and the shared connection.')
    expect(confirm.textContent).toContain("maintenance-triage lists it and won't be able to use it.")
    fireEvent.click(within(confirm).getByRole('button', { name: 'Keep' }))
    expect(calls).toHaveLength(0)

    fireEvent.click(row.getByRole('button', { name: 'Remove' }))
    fireEvent.click(within(row.getByRole('group')).getByRole('button', { name: 'Remove' }))
    await waitFor(() => expect(calls.find((c) => c.method === 'DELETE')?.url).toBe('/api/connectors/sentry'))
  })

  it('says nobody is affected when nobody connected', () => {
    const { row } = mount(docs)
    fireEvent.click(row.getByRole('button', { name: 'Remove' }))
    expect(row.getByRole('group').textContent).toContain('Nobody has connected it.')
  })

  it('shows why a removal failed', async () => {
    const { row } = mount(sentry, { 'DELETE /api/connectors/sentry': reply('sentry is built in and can\'t be removed', 409) })
    fireEvent.click(row.getByRole('button', { name: 'Remove' }))
    fireEvent.click(within(row.getByRole('group')).getByRole('button', { name: 'Remove' }))
    expect(await row.findByRole('alert')).toHaveTextContent("can't be removed")
  })

  it('confirms before removing the shared connection', async () => {
    const { row, calls } = mount(github, { 'DELETE /api/connectors/github/shared': { disconnected: 'github', shared: true } })
    fireEvent.click(row.getByRole('button', { name: 'Remove shared' }))
    const confirm = row.getByRole('group', { name: 'Remove the shared github connection?' })
    expect(confirm.textContent).toContain('runs with no owner')
    fireEvent.click(within(confirm).getByRole('button', { name: 'Remove' }))
    await waitFor(() => expect(calls.find((c) => c.method === 'DELETE')?.url).toBe('/api/connectors/github/shared'))
  })
})

describe('catalog helpers', () => {
  it('names sign-in types and lists names', () => {
    expect(['none', 'bearer', 'basic', 'api_key'].map((t) => signInLabel(t as Connector['auth_type']))).toEqual([
      'no sign-in',
      'token',
      'basic auth (imported)',
      'API key (imported)',
    ])
    expect(nameList([])).toBe('')
    expect(nameList(['a'])).toBe('a')
    expect(nameList(['a', 'b', 'c'])).toBe('a, b and c')
    expect(nameList(['a', 'b', 'c', 'd'])).toBe('a, b, c and 1 other')
    expect(nameList(['a', 'b', 'c', 'd', 'e'])).toBe('a, b, c and 2 others')
  })
})
