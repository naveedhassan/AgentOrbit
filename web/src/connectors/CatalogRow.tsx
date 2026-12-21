import { useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { api } from '../api'
import type { Connector, ConnectorAuthType } from '../types'

/** How a server signs in, as the catalog shows it. basic and api_key only come from imported credentials. */
export function signInLabel(t: ConnectorAuthType) {
  switch (t) {
    case 'none':
      return 'no sign-in'
    case 'basic':
      return 'basic auth (imported)'
    case 'api_key':
      return 'API key (imported)'
    default:
      return 'token'
  }
}

/** "alice", "alice and bob", "alice, bob and 3 others". */
export function nameList(names: string[], max = 3) {
  if (names.length === 0) return ''
  if (names.length === 1) return names[0]
  if (names.length <= max) return `${names.slice(0, -1).join(', ')} and ${names[names.length - 1]}`
  const rest = names.length - max
  return `${names.slice(0, max).join(', ')} and ${rest} other${rest === 1 ? '' : 's'}`
}

const plural = (n: number, one: string) => `${n} ${one}${n === 1 ? '' : 's'}`

/** What removing a server takes away, for the confirm. */
function removeWarning(c: Connector) {
  const users = c.users ?? []
  const lost: string[] = []
  if (users.length > 0) lost.push(`the connections of ${nameList(users)}`)
  if (c.shared) lost.push('the shared connection')
  const factories = c.needed_by.map((n) => n.factory)
  return (
    <>
      Remove <code>{c.name}</code> from the catalog?{' '}
      {lost.length > 0 ? `This also deletes ${lost.join(' and ')}.` : 'Nobody has connected it.'}
      {factories.length > 0 && (
        <>
          {' '}
          {nameList(factories)} list{factories.length === 1 ? 's' : ''} it and won't be able to use it.
        </>
      )}
    </>
  )
}

/**
 * One server on the admin "Catalog & shared" tab (mockup-connectors-page.html): URL, sign-in,
 * fixed headers, users connected and the shared connection, with Edit, Remove (confirmed,
 * naming who loses a connection) and Add / Replace / Remove shared connection. Built-in
 * servers (GitHub) can be edited but not removed.
 */
export function CatalogRow({
  c,
  onEdit,
  onShared,
}: {
  c: Connector
  onEdit: (c: Connector) => void
  onShared: (c: Connector) => void
}) {
  const qc = useQueryClient()
  const [confirming, setConfirming] = useState<'server' | 'shared' | null>(null)
  const [error, setError] = useState<string | null>(null)
  const refresh = () => qc.invalidateQueries({ queryKey: ['connectors'] })
  const done = () => {
    setConfirming(null)
    setError(null)
    refresh()
  }
  const fail = (e: unknown) => setError((e as Error).message)
  const remove = useMutation({ mutationFn: () => api.removeServer(c.name), onSuccess: done, onError: fail })
  const removeShared = useMutation({ mutationFn: () => api.removeShared(c.name), onSuccess: done, onError: fail })

  const headers = Object.entries(c.headers ?? {})
  const userCount = c.user_count ?? c.users?.length ?? 0
  const signIn = c.auth_type !== 'none'
  const shared = c.shared

  return (
    <li className="row conn-row" data-testid={`catalog-${c.name}`}>
      <div>
        <strong>{c.name}</strong>
        {c.display_name !== c.name && <span className="muted"> · {c.display_name}</span>}
        {c.built_in && <span className="st td">built-in · can't be removed</span>}
        <div className="meta">
          <code>{c.url}</code> · {signInLabel(c.auth_type)}
          {headers.length > 0 && (
            <>
              {' '}
              · headers:{' '}
              {headers.map(([k, v], i) => (
                <span key={k}>
                  {i > 0 && ', '}
                  <code>
                    {k}: {v}
                  </code>
                </span>
              ))}
            </>
          )}
        </div>
        <div className="meta">
          {!signIn && 'No connection needed'}
          {signIn && (
            <>
              {userCount === 0 ? 'No users connected' : `${plural(userCount, 'user')} connected`} ·{' '}
              {shared ? (
                <>
                  shared: {shared.account ? <b>{shared.account}</b> : 'connected'}
                  {shared.status === 'failing' && (
                    <>
                      {' '}
                      <span className="st fl">failing</span>
                      {shared.last_error && <> {shared.last_error}</>}
                    </>
                  )}
                </>
              ) : (
                'no shared connection'
              )}
            </>
          )}
        </div>
        {error && (
          <p className="error" role="alert">
            {error}
          </p>
        )}
        {confirming === 'server' && (
          <div className="actions" role="group" aria-label={`Remove ${c.name}?`}>
            <span className="meta">{removeWarning(c)}</span>
            <button type="button" className="btn danger" onClick={() => remove.mutate()} disabled={remove.isPending}>
              {remove.isPending ? 'Removing...' : 'Remove'}
            </button>
            <button type="button" className="btn g" onClick={() => setConfirming(null)}>
              Keep
            </button>
          </div>
        )}
        {confirming === 'shared' && (
          <div className="actions" role="group" aria-label={`Remove the shared ${c.name} connection?`}>
            <span className="meta">
              Remove the shared {c.display_name} connection? Workstreams of users without their own connection, and runs
              with no owner, won't be able to use {c.display_name}.
            </span>
            <button
              type="button"
              className="btn danger"
              onClick={() => removeShared.mutate()}
              disabled={removeShared.isPending}
            >
              {removeShared.isPending ? 'Removing...' : 'Remove'}
            </button>
            <button type="button" className="btn g" onClick={() => setConfirming(null)}>
              Keep
            </button>
          </div>
        )}
      </div>
      <div className="acts">
        {signIn && !shared && (
          <button type="button" className="btn g" onClick={() => onShared(c)}>
            Add shared connection
          </button>
        )}
        {signIn && shared && (
          <button type="button" className={shared.status === 'failing' ? 'btn' : 'btn g'} onClick={() => onShared(c)}>
            Replace shared token
          </button>
        )}
        <button type="button" className="btn g" onClick={() => onEdit(c)}>
          Edit
        </button>
        {signIn && shared && confirming === null && (
          <button type="button" className="link-btn" onClick={() => setConfirming('shared')}>
            Remove shared
          </button>
        )}
        {!c.built_in && confirming === null && (
          <button type="button" className="link-btn" onClick={() => setConfirming('server')}>
            Remove
          </button>
        )}
      </div>
    </li>
  )
}
