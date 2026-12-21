import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen, waitFor } from '@testing-library/react'
import { ConnectModal } from './ConnectModal'
import { renderWithQuery, reply, stubApi } from '../workspace/testutil'
import type { Connector } from '../types'

afterEach(() => vi.unstubAllGlobals())

const github: Connector = {
  name: 'github',
  display_name: 'GitHub',
  auth_type: 'bearer',
  built_in: true,
  token_help: { url: 'https://github.com/settings/personal-access-tokens/new', scopes: ['repo', 'read:org'] },
  mine: null,
  shared: null,
  needed_by: [],
}

const tokenInput = () => screen.getByLabelText('Personal access token') as HTMLInputElement

describe('ConnectModal', () => {
  it('links to the token page with the scopes and takes the token in a password field', () => {
    stubApi({})
    renderWithQuery(<ConnectModal server={github} onClose={() => {}} />)
    expect(screen.getByRole('dialog', { name: 'Connect GitHub' })).toBeTruthy()
    const link = screen.getByRole('link', { name: /Create a token on GitHub/ })
    expect(link).toHaveAttribute('href', github.token_help.url)
    expect(link).toHaveAttribute('target', '_blank')
    expect(screen.getByText('repo').tagName).toBe('CODE')
    expect(screen.getByText('read:org').tagName).toBe('CODE')
    expect(tokenInput().type).toBe('password')
    expect(tokenInput().autocomplete).toBe('off')
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled()
  })

  it('saves the token, shows who it connects as and clears the field', async () => {
    const calls = stubApi({ 'PUT /api/connectors/github/connection': { account: '@naveed', status: 'connected', error: '' } })
    const onClose = vi.fn()
    renderWithQuery(<ConnectModal server={github} onClose={onClose} />)
    fireEvent.change(tokenInput(), { target: { value: ' github_pat_123 ' } })
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect(await screen.findByText('✓ Connected as @naveed')).toBeTruthy()
    const put = calls.find((c) => c.method === 'PUT')!
    expect(put.url).toBe('/api/connectors/github/connection')
    expect(put.body).toEqual({ token: 'github_pat_123' })
    // The token is gone from the page once saved.
    expect(screen.queryByLabelText('Personal access token')).toBeNull()
    expect(document.body.innerHTML).not.toContain('github_pat_123')
    fireEvent.click(screen.getByRole('button', { name: 'Done' }))
    expect(onClose).toHaveBeenCalled()
  })

  it('shows the server error for a token that fails and keeps the form', async () => {
    stubApi({
      'PUT /api/connectors/github/connection': reply("The token didn't work, so it was not saved. github: GET /user answered 401 Unauthorized: Bad credentials", 422),
    })
    renderWithQuery(<ConnectModal server={github} onClose={() => {}} />)
    fireEvent.change(tokenInput(), { target: { value: 'bad' } })
    fireEvent.submit(tokenInput().closest('form')!)
    expect(await screen.findByRole('alert')).toHaveTextContent('401 Unauthorized: Bad credentials')
    expect(tokenInput().value).toBe('bad')
    expect(screen.getByRole('button', { name: 'Save' })).toBeEnabled()
    // Editing the token clears the old error.
    fireEvent.change(tokenInput(), { target: { value: 'better' } })
    await waitFor(() => expect(screen.queryByRole('alert')).toBeNull())
  })

  it('titles a replacement and words other servers generically', () => {
    stubApi({})
    const sentry: Connector = {
      ...github,
      name: 'sentry',
      display_name: 'Sentry',
      built_in: false,
      token_help: { scopes: [] },
      mine: { account: '', status: 'failing', last_error: 'x', last_used_at: '', created_at: '' },
    }
    renderWithQuery(<ConnectModal server={sentry} onClose={() => {}} />)
    expect(screen.getByRole('dialog', { name: 'Replace Sentry token' })).toBeTruthy()
    expect(screen.getByLabelText('Token')).toBeTruthy()
    expect(screen.queryByRole('link')).toBeNull()
  })

  it('sets the shared connection in shared mode', async () => {
    const calls = stubApi({ 'PUT /api/connectors/github/shared': { account: '@bot', status: 'connected', error: '' } })
    renderWithQuery(<ConnectModal server={github} shared onClose={() => {}} />)
    expect(screen.getByRole('dialog', { name: 'Add shared GitHub connection' })).toBeTruthy()
    expect(screen.getByText(/runs with no owner/)).toBeTruthy()
    fireEvent.change(tokenInput(), { target: { value: 'ghp_bot' } })
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect(await screen.findByText('✓ Connected as @bot')).toBeTruthy()
    expect(calls.map((c) => `${c.method} ${c.url}`)).toEqual(['PUT /api/connectors/github/shared'])
    expect(calls[0].body).toEqual({ token: 'ghp_bot' })
  })

  it('titles a shared replacement and copes with a missing scopes list', () => {
    stubApi({})
    const old = { ...github, token_help: {} as Connector['token_help'], shared: { account: '@bot', status: 'connected' as const } }
    renderWithQuery(<ConnectModal server={old} shared onClose={() => {}} />)
    expect(screen.getByRole('dialog', { name: 'Replace shared GitHub token' })).toBeTruthy()
  })

  it('closes on Escape and on a click outside', () => {
    stubApi({})
    const onClose = vi.fn()
    const { container } = renderWithQuery(<ConnectModal server={github} onClose={onClose} />)
    fireEvent.keyDown(document, { key: 'Escape' })
    fireEvent.mouseDown(container.querySelector('.modal-bg')!)
    expect(onClose).toHaveBeenCalledTimes(2)
  })
})
