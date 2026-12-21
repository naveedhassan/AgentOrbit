import { useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { api } from '../api'
import type { Connector } from '../types'

/** The status pill of a server for the signed-in user, on the existing .st colours. */
export function connectionPill(c: Connector): { label: string; cls: string } {
  if (c.mine?.status === 'failing') return { label: 'failing', cls: 'st fl' }
  if (c.mine) return { label: 'connected', cls: 'st dn' }
  if (c.auth_type === 'none') return { label: 'no sign-in', cls: 'st' }
  if (c.shared) return { label: 'shared', cls: 'st' }
  return { label: 'not connected', cls: 'st td' }
}

/** "21 Dec". */
function day(iso: string) {
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? '' : d.toLocaleDateString('en-GB', { day: 'numeric', month: 'short' })
}

/** "just now", "2 min ago", "3 h ago", else the day. */
export function ago(iso: string, now = Date.now()) {
  const t = new Date(iso).getTime()
  if (Number.isNaN(t)) return ''
  const s = Math.max(0, Math.round((now - t) / 1000))
  if (s < 60) return 'just now'
  if (s < 3600) return `${Math.floor(s / 60)} min ago`
  if (s < 86400) return `${Math.floor(s / 3600)} h ago`
  return day(iso)
}

function Codes({ names }: { names: string[] }) {
  return (
    <>
      {names.map((n, i) => (
        <span key={n}>
          {i > 0 && ', '}
          <code>{n}</code>
        </span>
      ))}
    </>
  )
}

/** Which factories list the server (filled in once factories declare connectors). */
function NeededBy({ c }: { c: Connector }) {
  const required = c.needed_by.filter((n) => n.required).map((n) => n.factory)
  const optional = c.needed_by.filter((n) => !n.required).map((n) => n.factory)
  if (required.length === 0 && optional.length === 0) return null
  return (
    <>
      {required.length > 0 && (
        <>
          {' '}Needed by <Codes names={required} />.
        </>
      )}
      {optional.length > 0 && (
        <>
          {' '}Optional for <Codes names={optional} />.
        </>
      )}
    </>
  )
}

/**
 * One catalog server on the "Your connections" tab: status pill, who it connects as, and
 * Connect | Test | Replace token | Disconnect. Tokens are never shown; only the account.
 */
export function ServerRow({ c, onConnect }: { c: Connector; onConnect: (c: Connector) => void }) {
  const qc = useQueryClient()
  const [msg, setMsg] = useState<{ ok: boolean; text: string } | null>(null)
  const [confirming, setConfirming] = useState(false)
  const refresh = () => qc.invalidateQueries({ queryKey: ['connectors'] })
  const test = useMutation({
    mutationFn: () => api.testConnection(c.name),
    onSuccess: (r) => {
      setMsg(
        r.status === 'connected'
          ? { ok: true, text: `✓ Connected${r.account ? ` as ${r.account}` : ''}` }
          : { ok: false, text: r.error || 'The token did not work.' },
      )
      refresh()
    },
    onError: (e) => setMsg({ ok: false, text: (e as Error).message }),
  })
  const disconnect = useMutation({
    mutationFn: () => api.disconnect(c.name),
    onSuccess: () => {
      setConfirming(false)
      setMsg(null)
      refresh()
    },
    onError: (e) => setMsg({ ok: false, text: (e as Error).message }),
  })
  const pill = connectionPill(c)
  const mine = c.mine
  const sharedAs = c.shared?.account ? ` as ${c.shared.account}` : ''
  const isGitHub = c.name === 'github'

  return (
    <li className="row conn-row" data-testid={`connector-${c.name}`}>
      <div>
        <strong>{c.display_name}</strong>
        <span className={pill.cls}>{pill.label}</span>
        {mine && mine.status === 'failing' && (
          <div className="meta">
            {mine.account ? (
              <>
                As <b>{mine.account}</b> ·{' '}
              </>
            ) : null}
            last check: {mine.last_error || 'the server refused the token'}
          </div>
        )}
        {mine && mine.status !== 'failing' && (
          <div className="meta">
            {mine.account ? (
              <>
                As <b>{mine.account}</b>
              </>
            ) : (
              'Connected'
            )}
            {mine.created_at && ` · added ${day(mine.created_at)}`}
            {mine.last_used_at ? ` · last used ${ago(mine.last_used_at)}` : ' · not used yet'}
          </div>
        )}
        {!mine && c.auth_type === 'none' && <div className="meta">Available to every workstream. Nothing to connect.</div>}
        {!mine && c.auth_type !== 'none' && c.shared && (
          <div className="meta">
            Your workstreams use the shared connection{sharedAs}
            {c.shared.status === 'failing' ? ', which is failing' : ''}. Connect your own to act as you.
          </div>
        )}
        {!mine && c.auth_type !== 'none' && !c.shared && (
          <div className="meta">Not connected: your workstreams can't use {c.display_name} until you connect it.</div>
        )}
        {(isGitHub || c.needed_by.length > 0) && (
          <div className="meta">
            {isGitHub && 'Used for MCP tools, branch pushes and pull requests.'}
            <NeededBy c={c} />
          </div>
        )}
        {msg && (
          <p className={msg.ok ? 'ok-line' : 'error'} role="status">
            {msg.text}
          </p>
        )}
        {confirming && (
          <div className="actions" role="group" aria-label={`Disconnect ${c.display_name}?`}>
            <span className="meta">
              Disconnect {c.display_name}?{' '}
              {c.shared ? 'Your workstreams will use the shared connection.' : "Your workstreams won't be able to use it."}
            </span>
            <button type="button" className="btn danger" onClick={() => disconnect.mutate()} disabled={disconnect.isPending}>
              Disconnect
            </button>
            <button type="button" className="btn g" onClick={() => setConfirming(false)}>
              Keep
            </button>
          </div>
        )}
      </div>
      <div className="acts">
        {mine && mine.status !== 'failing' && (
          <>
            <button type="button" className="btn g" onClick={() => test.mutate()} disabled={test.isPending}>
              {test.isPending ? 'Testing...' : 'Test'}
            </button>
            <button type="button" className="btn g" onClick={() => onConnect(c)}>
              Replace token
            </button>
          </>
        )}
        {mine && mine.status === 'failing' && (
          <button type="button" className="btn" onClick={() => onConnect(c)}>
            Replace token
          </button>
        )}
        {mine && !confirming && (
          <button type="button" className="link-btn" onClick={() => setConfirming(true)}>
            Disconnect
          </button>
        )}
        {!mine && c.auth_type !== 'none' && (
          <button type="button" className="btn" onClick={() => onConnect(c)}>
            Connect
          </button>
        )}
      </div>
    </li>
  )
}
