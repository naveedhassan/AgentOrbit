import { useEffect, useState, type FormEvent } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { api } from '../api'
import type { Connector, ConnectorAuthType, ProbeResult, ServerInput, UpdateServerResult } from '../types'

/** Parses "Name: value" lines. Blank lines are skipped; a line without a colon is an error. */
export function parseHeaders(text: string): { headers: Record<string, string>; error: string | null } {
  const headers: Record<string, string> = {}
  const lines = text.split('\n')
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i].trim()
    if (!line) continue
    const at = line.indexOf(':')
    const name = at > 0 ? line.slice(0, at).trim() : ''
    if (!name) return { headers, error: `Fixed headers, line ${i + 1}: write it as Name: value` }
    headers[name] = line.slice(at + 1).trim()
  }
  return { headers, error: null }
}

export const formatHeaders = (h: Record<string, string> | undefined) =>
  Object.entries(h ?? {})
    .map(([k, v]) => `${k}: ${v}`)
    .join('\n')

/** "repo, read:org" → ["repo", "read:org"]. */
export const parseScopes = (text: string) =>
  text
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean)

/** Whether two URLs share scheme, host and port (the server's own rule for keeping tokens). */
export function sameOrigin(a: string, b: string): boolean {
  try {
    return new URL(a.trim()).origin === new URL(b.trim()).origin
  } catch {
    return false
  }
}

/** "alice", "alice and bob", "alice, bob and carol". */
const listNames = (names: string[]) =>
  names.length <= 1 ? names.join('') : `${names.slice(0, -1).join(', ')} and ${names[names.length - 1]}`

/** Who a move to another host disconnects, as one phrase, or null for nobody. */
function whoLoses(users: string[], shared: boolean): string | null {
  const parts = [...users]
  if (shared) parts.push('the shared connection')
  return parts.length ? listNames(parts) : null
}

const NAME_RULE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/

type Probe = { key: string } & ({ ok: true; result: ProbeResult } | { ok: false; error: string })

const toolCount = (n: number) => `${n} tool${n === 1 ? '' : 's'}`

function probeLine(p: ProbeResult) {
  if (p.needs_token) return "✓ Server answered and asks for a token. Users' tokens are tested when they connect."
  return `✓ Server answered · ${toolCount(p.tools.length)}${p.account ? ` · as ${p.account}` : ''}`
}

/**
 * Add a server to the catalog, or edit one (admins; PRD "Add server form"). Probe calls the
 * server once and shows how many tools it offers; Save probes first when the URL, sign-in,
 * headers or token changed since the last probe, and asks to "Save anyway" when the server
 * didn't answer. The name is fixed after creation, since factories refer to it. A shared token
 * given here is tested by the server before it is stored.
 */
export function ServerFormModal({ server, onClose }: { server: Connector | null; onClose: () => void }) {
  const qc = useQueryClient()
  const editing = server !== null
  const [name, setName] = useState(server?.name ?? '')
  const [displayName, setDisplayName] = useState(server?.display_name ?? '')
  const [url, setUrl] = useState(server?.url ?? 'https://')
  const [authType, setAuthType] = useState<ConnectorAuthType>(server?.auth_type ?? 'bearer')
  const [helpUrl, setHelpUrl] = useState(server?.token_help.url ?? '')
  const [scopes, setScopes] = useState((server?.token_help.scopes ?? []).join(', '))
  const [headersText, setHeadersText] = useState(formatHeaders(server?.headers))
  const [sharedToken, setSharedToken] = useState('')
  const [probe, setProbe] = useState<Probe | null>(null)
  const [formError, setFormError] = useState<string | null>(null)
  const [saved, setSaved] = useState<{
    sharedError: string | null
    probe: ProbeResult | null
    disconnected: UpdateServerResult['disconnected'] | null
  } | null>(null)

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onClose()
    }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [onClose])

  const { headers, error: headersError } = parseHeaders(headersText)
  const signIn = authType !== 'none'
  const token = signIn && !editing ? sharedToken.trim() : ''
  // A probe answers for these values; change any and it is stale.
  const probeKey = JSON.stringify([url.trim(), authType, headers, token])
  const current = probe?.key === probeKey ? probe : null
  // Moving an entry to another host deletes its connections (their tokens were made for the
  // old server). Say who loses theirs before the admin saves.
  const movedHost = editing && !!server.url && !!url.trim() && !sameOrigin(server.url, url)
  const losing = movedHost ? whoLoses(server.users ?? [], server.shared !== null) : null

  const input = (): ServerInput => ({
    name: name.trim(),
    display_name: displayName.trim(),
    url: url.trim(),
    auth_type: authType,
    headers,
    token_help: { url: helpUrl.trim() || undefined, scopes: signIn ? parseScopes(scopes) : [] },
  })

  const runProbe = async (): Promise<Probe> => {
    const key = probeKey
    try {
      const result = await api.probeServer({
        name: NAME_RULE.test(name.trim()) ? name.trim() : undefined,
        url: url.trim(),
        auth_type: authType,
        headers,
        token: token || undefined,
      })
      const p: Probe = { key, ok: true, result }
      setProbe(p)
      return p
    } catch (e) {
      const p: Probe = { key, ok: false, error: (e as Error).message }
      setProbe(p)
      return p
    }
  }
  const probeNow = useMutation({ mutationFn: runProbe })

  const save = useMutation({
    mutationFn: async (): Promise<'saved' | 'probe-failed'> => {
      // Probe first unless these exact values were probed already (a failed probe that the
      // admin has seen is the "Save anyway" case).
      let used = current
      if (!used) {
        used = await runProbe()
        if (!used.ok) return 'probe-failed'
      }
      const body = input()
      let disconnected: UpdateServerResult['disconnected'] | null = null
      if (editing) disconnected = (await api.updateServer(server.name, body)).disconnected
      else await api.addServer(body)
      let sharedError: string | null = null
      if (token) {
        try {
          await api.setShared(body.name, token)
        } catch (e) {
          sharedError = (e as Error).message
        }
      }
      setSharedToken('')
      setSaved({ sharedError, probe: used.ok ? used.result : null, disconnected })
      return 'saved'
    },
    onSuccess: (r) => {
      if (r === 'saved') qc.invalidateQueries({ queryKey: ['connectors'] })
    },
  })

  const submit = (e: FormEvent) => {
    e.preventDefault()
    if (save.isPending) return
    if (!editing && !NAME_RULE.test(name.trim())) {
      setFormError("Name: 1-64 letters, digits, '.', '_' or '-', starting with a letter or digit.")
      return
    }
    if (headersError) {
      setFormError(headersError)
      return
    }
    setFormError(null)
    save.mutate()
  }

  const title = editing ? `Edit ${server.name}` : 'Add server'
  const busy = save.isPending || probeNow.isPending
  const saveLabel = current && !current.ok ? 'Save anyway' : editing ? 'Save' : 'Add server'

  return (
    <div
      className="modal-bg"
      onMouseDown={(e) => {
        if (e.target === e.currentTarget) onClose()
      }}
    >
      <form
        className="modal connect-modal server-form"
        role="dialog"
        aria-modal="true"
        aria-labelledby="server-form-title"
        onSubmit={submit}
      >
        <h3 id="server-form-title">{title}</h3>
        {saved ? (
          <>
            <p className="ok-line" role="status">
              ✓ {editing ? 'Saved' : 'Added'} {name.trim()}
              {saved.probe && ` · ${saved.probe.needs_token ? 'the server asks for a token' : toolCount(saved.probe.tools.length)}`}
            </p>
            {saved.disconnected && whoLoses(saved.disconnected.users, saved.disconnected.shared) && (
              <p className="move-warn" role="status">
                Disconnected {whoLoses(saved.disconnected.users, saved.disconnected.shared)}: the server moved to
                another host, so their tokens were deleted. They need to connect again.
              </p>
            )}
            {saved.sharedError && (
              <p className="error" role="alert">
                The shared token was not stored: {saved.sharedError} Add it from the server's row.
              </p>
            )}
          </>
        ) : (
          <>
            <label>
              Name
              <input
                value={name}
                onChange={(e) => setName(e.target.value)}
                readOnly={editing}
                aria-readonly={editing}
                autoComplete="off"
                spellCheck={false}
                required
                autoFocus={!editing}
                placeholder="sentry"
              />
            </label>
            <p className="hint">Factories refer to this name. It can't be changed later.</p>
            <label>
              Display name
              <input
                value={displayName}
                onChange={(e) => setDisplayName(e.target.value)}
                placeholder={name.trim() || 'Sentry'}
                autoFocus={editing}
              />
            </label>
            <label>
              URL
              <input
                type="url"
                value={url}
                onChange={(e) => setUrl(e.target.value)}
                autoComplete="off"
                spellCheck={false}
                required
                placeholder="https://mcp.example.com/mcp"
              />
            </label>
            <p className="hint">https only. Agents can reach only the servers in this catalog.</p>
            {losing && (
              <p className="move-warn" role="alert">
                This moves {server?.name} to another host. Saving disconnects {losing}: stored tokens are
                never sent to a new host, so they need to connect again.
              </p>
            )}
            <label>
              Sign-in
              <select value={authType} onChange={(e) => setAuthType(e.target.value as ConnectorAuthType)}>
                <option value="bearer">Token</option>
                <option value="none">None</option>
                {server?.auth_type === 'basic' && <option value="basic">Basic auth (imported)</option>}
                {server?.auth_type === 'api_key' && <option value="api_key">API key (imported)</option>}
              </select>
            </label>
            {signIn && (
              <>
                <label>
                  Token help link
                  <input
                    type="url"
                    value={helpUrl}
                    onChange={(e) => setHelpUrl(e.target.value)}
                    placeholder="Where users create a token"
                  />
                </label>
                <label>
                  Scopes to ask for
                  <input value={scopes} onChange={(e) => setScopes(e.target.value)} placeholder="project:read, event:read" />
                </label>
              </>
            )}
            <label>
              Fixed headers (one per line, no secrets)
              <textarea
                rows={2}
                value={headersText}
                onChange={(e) => setHeadersText(e.target.value)}
                spellCheck={false}
                placeholder="X-Header: value"
              />
            </label>
            <p className="hint">Sent on every call for every user, and shown to admins.</p>
            {signIn && !editing && (
              <>
                <label>
                  Shared connection token (optional)
                  <input
                    type="password"
                    value={sharedToken}
                    onChange={(e) => setSharedToken(e.target.value)}
                    autoComplete="off"
                    spellCheck={false}
                    placeholder="Used by anyone without their own connection"
                  />
                </label>
                <p className="hint">Tested before it is stored, then stored encrypted.</p>
              </>
            )}
            {busy && (
              <p className="hint" role="status">
                Calling the server...
              </p>
            )}
            {!busy && current?.ok && (
              <p className="ok-line" role="status">
                {probeLine(current.result)}
              </p>
            )}
            {!busy && current && !current.ok && (
              <p className="error" role="alert">
                {current.error}
              </p>
            )}
            {(formError || save.isError) && (
              <p className="error" role="alert">
                {formError ?? (save.error as Error).message}
              </p>
            )}
          </>
        )}
        <div className="foot">
          {saved ? (
            <button type="button" className="btn" onClick={onClose} autoFocus>
              Done
            </button>
          ) : (
            <>
              <button
                type="button"
                className="btn g"
                onClick={() => probeNow.mutate()}
                disabled={busy || !url.trim() || headersError !== null}
              >
                Probe
              </button>
              <button type="button" className="btn g" onClick={onClose}>
                Cancel
              </button>
              <button type="submit" className="btn" disabled={busy}>
                {save.isPending ? 'Saving...' : saveLabel}
              </button>
            </>
          )}
        </div>
      </form>
    </div>
  )
}
