import { useState } from 'react'
import { Link, useParams, useSearchParams } from 'react-router-dom'
import { useQuery } from '@tanstack/react-query'
import { api } from '../api'
import { useMe } from '../hooks'
import type { Connector, UnknownConnector } from '../types'
import { ServerRow } from './ServerRow'
import { ConnectModal } from './ConnectModal'
import { CatalogRow } from './CatalogRow'
import { ServerFormModal } from './ServerFormModal'
import { peekWizardDraft, REOPEN_WIZARD } from './wizardReturn'

/** Which modal is open. Names, not objects: a modal follows the list as it refetches. */
type Open =
  | { kind: 'connect'; name: string }
  | { kind: 'shared'; name: string }
  | { kind: 'add' }
  | { kind: 'edit'; name: string }
  | null

/**
 * /connectors[/admin]: the MCP servers in the catalog and the signed-in user's connections to
 * them ("Your connections"), and for admins the catalog itself with its shared connections
 * ("Catalog & shared"). Matches mockup-connectors-page.html.
 */
export function ConnectorsPage() {
  const { tab } = useParams()
  const [search] = useSearchParams()
  // Came from the New-workstream wizard's Connect link: offer the way back (tabs keep it).
  const fromWizard = search.get('return') === 'wizard'
  const keep = fromWizard ? '?return=wizard' : ''
  const isAdmin = useMe().data?.is_admin === true
  const list = useQuery({ queryKey: ['connectors'], queryFn: api.connectors })
  const [open, setOpen] = useState<Open>(null)
  const close = () => setOpen(null)
  const find = (name: string) => list.data?.find((c) => c.name === name)
  // /connectors/admin for a non-admin shows their own connections.
  const pane = tab === 'admin' && isAdmin ? 'admin' : 'mine'

  const modal = (() => {
    if (!open) return null
    if (open.kind === 'add') return <ServerFormModal server={null} onClose={close} />
    const c = find(open.name)
    if (!c) return null
    if (open.kind === 'edit') return <ServerFormModal key={c.name} server={c} onClose={close} />
    return <ConnectModal key={`${open.kind}-${c.name}`} server={c} shared={open.kind === 'shared'} onClose={close} />
  })()

  const status = (
    <>
      {list.isLoading && <p className="muted">Loading...</p>}
      {list.isError && <p className="error">{(list.error as Error).message}</p>}
    </>
  )

  return (
    <main className="connectors">
      {fromWizard && (
        <Link className="back-link" to={peekWizardDraft()?.from || '/'} state={REOPEN_WIZARD}>
          ← Back to the new workstream
        </Link>
      )}
      <header className="page-head">
        <h1>Connectors</h1>
        <p className="muted">Connect the MCP servers your workstreams use. Your agents act as you on these services.</p>
      </header>
      <div className="tabs" role="tablist" aria-label="Connectors">
        <Link
          to={`/connectors${keep}`}
          role="tab"
          id="tab-mine"
          aria-selected={pane === 'mine'}
          aria-controls={pane === 'mine' ? 'pane-mine' : undefined}
        >
          Your connections
        </Link>
        {isAdmin && (
          <Link
            to={`/connectors/admin${keep}`}
            role="tab"
            id="tab-admin"
            aria-selected={pane === 'admin'}
            aria-controls={pane === 'admin' ? 'pane-admin' : undefined}
          >
            Catalog &amp; shared <span className="st td">admin</span>
          </Link>
        )}
      </div>
      {pane === 'mine' && (
        <>
          <section className="card" role="tabpanel" id="pane-mine" aria-labelledby="tab-mine">
            <h2>Servers in the catalog</h2>
            {status}
            {list.data && list.data.length === 0 && <p className="muted">The catalog is empty. An admin can add servers.</p>}
            <ul className="plain conn-list">
              {(list.data ?? []).map((c) => (
                <ServerRow key={c.name} c={c} onConnect={(s: Connector) => setOpen({ kind: 'connect', name: s.name })} />
              ))}
            </ul>
          </section>
          <p className="muted">
            Your own connection is used first. If you haven't connected a server, your workstreams use the shared connection
            when there is one.
          </p>
        </>
      )}
      {pane === 'admin' && (
        <>
          <section className="card" role="tabpanel" id="pane-admin" aria-labelledby="tab-admin">
            <h2>Catalog</h2>
            {status}
            {list.data && list.data.length === 0 && <p className="muted">The catalog is empty.</p>}
            <ul className="plain conn-list">
              {(list.data ?? []).map((c) => (
                <CatalogRow
                  key={c.name}
                  c={c}
                  onEdit={(s) => setOpen({ kind: 'edit', name: s.name })}
                  onShared={(s) => setOpen({ kind: 'shared', name: s.name })}
                />
              ))}
            </ul>
            <div className="catalog-foot">
              <button type="button" className="btn" onClick={() => setOpen({ kind: 'add' })}>
                + Add server
              </button>
            </div>
          </section>
          <UnknownServers />
          <p className="muted">
            Users connect catalog servers on their own tab. A shared connection is used by anyone without their own, and by
            runs with no owner. Removing a server deletes every connection to it.
          </p>
        </>
      )}
      {modal}
    </main>
  )
}

/** `a`, `b` and `c` as code. */
function Codes({ names }: { names: string[] }) {
  return (
    <>
      {names.map((n, i) => (
        <span key={n}>
          {i > 0 && (i === names.length - 1 ? ' and ' : ', ')}
          <code>{n}</code>
        </span>
      ))}
    </>
  )
}

/**
 * Admin tab: published factories that list servers missing from the catalog. A missing required
 * server stops the factory's workstreams from starting; a missing optional one only leaves its
 * agents without it. One note per factory.
 */
export function UnknownServers() {
  const q = useQuery({ queryKey: ['connectors', 'unknown'], queryFn: api.unknownConnectors })
  const byFactory = new Map<string, UnknownConnector[]>()
  for (const u of q.data ?? []) byFactory.set(u.factory, [...(byFactory.get(u.factory) ?? []), u])
  return (
    <section className="card" aria-labelledby="unknown-servers">
      <h2 id="unknown-servers">Factories referring to unknown servers</h2>
      {q.isLoading && <p className="muted">Loading...</p>}
      {q.isError && <p className="error">{(q.error as Error).message}</p>}
      {q.data && q.data.length === 0 && <p className="muted">Every server a published factory lists is in the catalog.</p>}
      {[...byFactory].map(([factory, list]) => {
        const required = list.filter((u) => u.required).map((u) => u.name)
        const optional = list.filter((u) => !u.required).map((u) => u.name)
        const which = (n: string[]) => (n.length === 1 ? "which isn't" : "which aren't")
        return (
          <div key={factory} className="note" role="note" data-testid={`unknown-${factory}`}>
            <Link to={`/factories/${factory}`}>
              <code>{factory}</code>
            </Link>{' '}
            {required.length > 0 && (
              <>
                needs <Codes names={required} />, {which(required)} in the catalog. Workstreams from this factory can&apos;t start.
              </>
            )}
            {required.length > 0 && optional.length > 0 && ' It also '}
            {optional.length > 0 && (
              <>
                lists <Codes names={optional} /> (optional), {which(optional)} in the catalog: its
                agents run without {optional.length === 1 ? 'it' : 'them'}.
              </>
            )}
          </div>
        )
      })}
    </section>
  )
}
