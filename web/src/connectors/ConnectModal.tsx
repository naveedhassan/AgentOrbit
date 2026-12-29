import { useEffect, useState, type FormEvent } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { api } from '../api'
import type { Connector } from '../types'

/**
 * Connect (or replace the token of) one catalog server: a link to the service's token page
 * and the scopes to pick, a password field, and Save. The server tests the token before
 * storing it, so Save shows "Connected as @user" or the server's error. The token leaves the
 * page state as soon as it is saved.
 *
 * With `shared` (admins, "Catalog & shared" tab) it sets the server's shared connection
 * instead: the one used by anyone without their own, and by runs with no owner.
 */
export function ConnectModal({ server, onClose, shared = false }: { server: Connector; onClose: () => void; shared?: boolean }) {
  const qc = useQueryClient()
  const [token, setToken] = useState('')
  const save = useMutation({
    mutationFn: () => (shared ? api.setShared(server.name, token.trim()) : api.connect(server.name, token.trim())),
    onSuccess: () => {
      setToken('')
      qc.invalidateQueries({ queryKey: ['connectors'] })
    },
  })

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onClose()
    }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [onClose])

  const name = server.display_name
  const isGitHub = server.name === 'github'
  // Fixed when the modal opens: the list refetches after a save.
  const [replacing] = useState(shared ? server.shared !== null : server.mine !== null)
  const title = shared
    ? replacing
      ? `Replace shared ${name} token`
      : `Add shared ${name} connection`
    : replacing
      ? `Replace ${name} token`
      : `Connect ${name}`
  const help = server.token_help
  const scopes = help.scopes ?? [] // older servers left it out when empty
  const done = save.isSuccess
  const submit = (e: FormEvent) => {
    e.preventDefault()
    if (token.trim() && !save.isPending) save.mutate()
  }

  return (
    <div
      className="modal-bg"
      onMouseDown={(e) => {
        if (e.target === e.currentTarget) onClose()
      }}
    >
      <form className="modal connect-modal" role="dialog" aria-modal="true" aria-labelledby="connect-title" onSubmit={submit}>
        <h3 id="connect-title">{title}</h3>
        <p className="muted">
          {shared
            ? `Anyone without their own ${name} connection uses this token, and so do runs with no owner (triggers and webhooks). Use a token for a shared or bot account.`
            : isGitHub
              ? 'Create a token on GitHub, then paste it here. Your workstreams will push, open pull requests and use GitHub tools as you.'
              : `Create a token for ${name}, then paste it here. Your workstreams will use ${name} tools as you.`}
        </p>
        {(help.url || scopes.length > 0) && (
          <p className="hint">
            {help.url && (
              <a href={help.url} target="_blank" rel="noreferrer">
                Create a token on {name} ↗
              </a>
            )}
            {help.url && scopes.length > 0 && ' · '}
            {scopes.length > 0 && (
              <>
                scopes:{' '}
                {scopes.map((s, i) => (
                  <span key={s}>
                    {i > 0 && ', '}
                    <code>{s}</code>
                  </span>
                ))}
              </>
            )}
          </p>
        )}
        {!done && (
          <>
            <label>
              {isGitHub ? 'Personal access token' : 'Token'}
              <input
                type="password"
                value={token}
                onChange={(e) => {
                  setToken(e.target.value)
                  if (save.isError) save.reset()
                }}
                autoComplete="off"
                spellCheck={false}
                autoFocus
                required
              />
            </label>
            <p className="hint">Stored encrypted. You won't see it again; replace it when it expires.</p>
          </>
        )}
        {save.isPending && (
          <p className="hint" role="status">
            Testing the token with {name}...
          </p>
        )}
        {done && (
          <p className="ok-line" role="status">
            ✓ Connected{save.data.account ? ` as ${save.data.account}` : ''}
          </p>
        )}
        {save.isError && (
          <p className="error" role="alert">
            {(save.error as Error).message}
          </p>
        )}
        <div className="foot">
          {done ? (
            <button type="button" className="btn" onClick={onClose} autoFocus>
              Done
            </button>
          ) : (
            <>
              <button type="button" className="btn g" onClick={onClose}>
                Cancel
              </button>
              <button type="submit" className="btn" disabled={!token.trim() || save.isPending}>
                {save.isPending ? 'Testing...' : 'Save'}
              </button>
            </>
          )}
        </div>
      </form>
    </div>
  )
}
