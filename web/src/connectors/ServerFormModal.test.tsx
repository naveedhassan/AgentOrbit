import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen } from '@testing-library/react'
import { ServerFormModal, formatHeaders, parseHeaders, parseScopes, sameOrigin } from './ServerFormModal'
import { renderWithQuery, reply, stubApi } from '../workspace/testutil'
import type { Connector } from '../types'

afterEach(() => vi.unstubAllGlobals())

const field = (label: string) => screen.getByLabelText(label) as HTMLInputElement
const type = (label: string, value: string) => fireEvent.change(field(label), { target: { value } })
const tools = (n: number) => ({ tools: Array.from({ length: n }, (_, i) => `t${i}`), account: '', needs_token: false, message: '' })

function fillSentry() {
  type('Name', 'sentry')
  type('Display name', 'Sentry')
  type('URL', 'https://mcp.sentry.dev/mcp')
  type('Token help link', 'https://sentry.io/settings/account/api/auth-tokens/')
  type('Scopes to ask for', 'project:read, event:read')
  type('Fixed headers (one per line, no secrets)', 'X-Org: acme\n\nX-Region:  eu ')
}

const github: Connector = {
  name: 'github',
  display_name: 'GitHub',
  auth_type: 'bearer',
  built_in: true,
  token_help: { url: 'https://github.com/settings/personal-access-tokens/new', scopes: ['repo', 'read:org'] },
  mine: null,
  shared: { account: '@bot', status: 'connected' },
  needed_by: [],
  url: 'https://api.githubcopilot.com/mcp/',
  headers: { 'X-MCP-Toolsets': 'repos,issues' },
  users: [],
  user_count: 0,
}

describe('ServerFormModal', () => {
  it('probes the server and shows how many tools it has, before anything is saved', async () => {
    const calls = stubApi({ 'POST /api/connectors/probe': tools(14) })
    renderWithQuery(<ServerFormModal server={null} onClose={() => {}} />)
    expect(screen.getByRole('dialog', { name: 'Add server' })).toBeTruthy()
    fillSentry()
    type('Shared connection token (optional)', 'sntrys_secret')
    fireEvent.click(screen.getByRole('button', { name: 'Probe' }))
    expect(await screen.findByText('✓ Server answered · 14 tools')).toBeTruthy()
    expect(calls).toHaveLength(1)
    expect(calls[0].body).toEqual({
      name: 'sentry',
      url: 'https://mcp.sentry.dev/mcp',
      auth_type: 'bearer',
      headers: { 'X-Org': 'acme', 'X-Region': 'eu' },
      token: 'sntrys_secret',
    })
    // Changing the URL makes the result stale.
    type('URL', 'https://mcp.sentry.dev/mcp2')
    expect(screen.queryByText('✓ Server answered · 14 tools')).toBeNull()
  })

  it('adds the server, then stores the shared token, and reports both', async () => {
    const calls = stubApi({
      'POST /api/connectors/probe': tools(14),
      'POST /api/connectors': { name: 'sentry' },
      'PUT /api/connectors/sentry/shared': { account: '', status: 'connected', error: '' },
    })
    const onClose = vi.fn()
    renderWithQuery(<ServerFormModal server={null} onClose={onClose} />)
    fillSentry()
    type('Shared connection token (optional)', 'sntrys_secret')
    fireEvent.click(screen.getByRole('button', { name: 'Add server' }))
    expect(await screen.findByText('✓ Added sentry · 14 tools')).toBeTruthy()
    // Save probed first, then added, then set the shared token.
    expect(calls.map((c) => `${c.method} ${c.url}`)).toEqual([
      'POST /api/connectors/probe',
      'POST /api/connectors',
      'PUT /api/connectors/sentry/shared',
    ])
    expect(calls[1].body).toEqual({
      name: 'sentry',
      display_name: 'Sentry',
      url: 'https://mcp.sentry.dev/mcp',
      auth_type: 'bearer',
      headers: { 'X-Org': 'acme', 'X-Region': 'eu' },
      token_help: { url: 'https://sentry.io/settings/account/api/auth-tokens/', scopes: ['project:read', 'event:read'] },
    })
    expect(calls[2].body).toEqual({ token: 'sntrys_secret' })
    expect(document.body.innerHTML).not.toContain('sntrys_secret')
    fireEvent.click(screen.getByRole('button', { name: 'Done' }))
    expect(onClose).toHaveBeenCalled()
  })

  it('does not probe again when the values were just probed', async () => {
    const calls = stubApi({ 'POST /api/connectors/probe': tools(2), 'POST /api/connectors': { name: 'docs' } })
    renderWithQuery(<ServerFormModal server={null} onClose={() => {}} />)
    type('Name', 'docs')
    type('URL', 'https://docs.example.com/mcp')
    fireEvent.change(screen.getByLabelText('Sign-in'), { target: { value: 'none' } })
    expect(screen.queryByLabelText('Shared connection token (optional)')).toBeNull()
    expect(screen.queryByLabelText('Token help link')).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: 'Probe' }))
    await screen.findByText('✓ Server answered · 2 tools')
    fireEvent.click(screen.getByRole('button', { name: 'Add server' }))
    await screen.findByText('✓ Added docs · 2 tools')
    expect(calls.filter((c) => c.url === '/api/connectors/probe')).toHaveLength(1)
    expect((calls.find((c) => c.url === '/api/connectors')!.body as { auth_type: string; token_help: unknown }).token_help).toEqual({ scopes: [] })
  })

  it('accepts a server that answers it needs a token', async () => {
    stubApi({
      'POST /api/connectors/probe': { tools: [], account: '', needs_token: true, message: 'server answered 401 Unauthorized' },
      'POST /api/connectors': { name: 'linear' },
    })
    renderWithQuery(<ServerFormModal server={null} onClose={() => {}} />)
    type('Name', 'linear')
    type('URL', 'https://mcp.linear.app/mcp')
    fireEvent.click(screen.getByRole('button', { name: 'Add server' }))
    expect(await screen.findByText('✓ Added linear · the server asks for a token')).toBeTruthy()
  })

  it('stops on a failed probe and saves only when asked to save anyway', async () => {
    const calls = stubApi({
      'POST /api/connectors/probe': reply("The server didn't answer as an MCP server: sentry: could not reach the server", 422),
      'POST /api/connectors': { name: 'sentry' },
    })
    renderWithQuery(<ServerFormModal server={null} onClose={() => {}} />)
    fillSentry()
    fireEvent.click(screen.getByRole('button', { name: 'Add server' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('could not reach the server')
    expect(calls.some((c) => c.url === '/api/connectors')).toBe(false)
    fireEvent.click(screen.getByRole('button', { name: 'Save anyway' }))
    expect(await screen.findByText('✓ Added sentry')).toBeTruthy()
    expect(calls.filter((c) => c.url === '/api/connectors/probe')).toHaveLength(1)
  })

  it('keeps the server and says so when the shared token fails', async () => {
    stubApi({
      'POST /api/connectors/probe': tools(1),
      'POST /api/connectors': { name: 'sentry' },
      'PUT /api/connectors/sentry/shared': reply("The token didn't work, so it was not saved. sentry answered 401 Unauthorized", 422),
    })
    renderWithQuery(<ServerFormModal server={null} onClose={() => {}} />)
    fillSentry()
    type('Shared connection token (optional)', 'stale')
    fireEvent.click(screen.getByRole('button', { name: 'Add server' }))
    expect(await screen.findByText('✓ Added sentry · 1 tool')).toBeTruthy()
    expect(screen.getByRole('alert')).toHaveTextContent('The shared token was not stored')
  })

  it('shows the server error for an invalid entry', async () => {
    stubApi({
      'POST /api/connectors/probe': reply('url must start with https://', 400),
    })
    renderWithQuery(<ServerFormModal server={null} onClose={() => {}} />)
    type('Name', 'plain')
    type('URL', 'http://x.example/mcp')
    fireEvent.click(screen.getByRole('button', { name: 'Add server' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('url must start with https://')
  })

  it('checks the name and header lines before calling the server', () => {
    const calls = stubApi({})
    renderWithQuery(<ServerFormModal server={null} onClose={() => {}} />)
    type('Name', 'no spaces')
    type('URL', 'https://x.example/mcp')
    fireEvent.submit(field('Name').closest('form')!)
    expect(screen.getByRole('alert')).toHaveTextContent('Name: 1-64 letters')
    type('Name', 'ok')
    type('Fixed headers (one per line, no secrets)', 'X-Good: 1\nnot a header')
    fireEvent.submit(field('Name').closest('form')!)
    expect(screen.getByRole('alert')).toHaveTextContent('Fixed headers, line 2: write it as Name: value')
    expect(screen.getByRole('button', { name: 'Probe' })).toBeDisabled()
    expect(calls).toHaveLength(0)
  })

  it('edits a server with its name fixed and no shared token field', async () => {
    const calls = stubApi({
      'POST /api/connectors/probe': tools(30),
      'PUT /api/connectors/github': { name: 'github', disconnected: { users: ['alice'], shared: true } },
    })
    renderWithQuery(<ServerFormModal server={{ ...github, users: ['alice'], user_count: 1 }} onClose={() => {}} />)
    expect(screen.getByRole('dialog', { name: 'Edit github' })).toBeTruthy()
    expect(field('Name').value).toBe('github')
    expect(field('Name').readOnly).toBe(true)
    expect(field('URL').value).toBe('https://api.githubcopilot.com/mcp/')
    expect(field('Scopes to ask for').value).toBe('repo, read:org')
    expect(field('Fixed headers (one per line, no secrets)').value).toBe('X-MCP-Toolsets: repos,issues')
    expect(screen.queryByLabelText('Shared connection token (optional)')).toBeNull()
    // A path on the same host keeps everyone's connection: no warning.
    type('URL', 'https://api.githubcopilot.com/mcp/v2')
    expect(screen.queryByText(/Saving disconnects/)).toBeNull()
    // Another host: say who loses their connection before saving.
    type('URL', 'https://copilot-api.acme.ghe.com/mcp')
    expect(screen.getByRole('alert').textContent).toContain('Saving disconnects alice and the shared connection')
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect(await screen.findByText('✓ Saved github · 30 tools')).toBeTruthy()
    expect(screen.getByText(/Disconnected alice and the shared connection/)).toBeTruthy()
    const put = calls.find((c) => c.method === 'PUT')!
    expect(put.url).toBe('/api/connectors/github')
    expect(put.body).toMatchObject({ name: 'github', url: 'https://copilot-api.acme.ghe.com/mcp', auth_type: 'bearer' })
    expect((calls[0].body as { name: string }).name).toBe('github')
  })

  it('keeps an imported sign-in type selectable when editing', () => {
    stubApi({})
    renderWithQuery(<ServerFormModal server={{ ...github, name: 'legacy', built_in: false, auth_type: 'api_key' }} onClose={() => {}} />)
    expect((screen.getByLabelText('Sign-in') as HTMLSelectElement).value).toBe('api_key')
    expect(screen.getByRole('option', { name: 'API key (imported)' })).toBeTruthy()
  })

  it('closes on Escape and on a click outside', () => {
    stubApi({})
    const onClose = vi.fn()
    const { container } = renderWithQuery(<ServerFormModal server={null} onClose={onClose} />)
    fireEvent.keyDown(document, { key: 'Escape' })
    fireEvent.mouseDown(container.querySelector('.modal-bg')!)
    expect(onClose).toHaveBeenCalledTimes(2)
  })
})

describe('server form helpers', () => {
  it('parses and formats headers and scopes', () => {
    expect(parseHeaders('A: 1\n\n B :  two words \n')).toEqual({ headers: { A: '1', B: 'two words' }, error: null })
    expect(parseHeaders(': x').error).toContain('line 1')
    expect(parseHeaders('url: https://x').headers).toEqual({ url: 'https://x' })
    expect(formatHeaders({ A: '1', B: '2' })).toBe('A: 1\nB: 2')
    expect(formatHeaders(undefined)).toBe('')
    expect(parseScopes(' repo, , read:org ')).toEqual(['repo', 'read:org'])
  })

  it('compares origins the way the server does', () => {
    expect(sameOrigin('https://a.example/mcp', 'https://A.example:443/other')).toBe(true)
    expect(sameOrigin('https://a.example/mcp', 'https://b.example/mcp')).toBe(false)
    expect(sameOrigin('https://a.example/mcp', 'https://a.example:8443/mcp')).toBe(false)
    expect(sameOrigin('https://a.example/mcp', 'http://a.example/mcp')).toBe(false)
    expect(sameOrigin('https://a.example/mcp', 'https://')).toBe(false)
  })
})

