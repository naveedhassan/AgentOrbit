import { Link } from 'react-router-dom'
import { useQuery } from '@tanstack/react-query'
import { api } from '../api'
import type { Preflight, PreflightConnector, RepoCheck } from '../types'
import { CONNECT_FROM_WIZARD } from './wizardReturn'

/**
 * The wizard's check for a factory and repository (POST /api/workstreams/preflight). Keyed by
 * both, so picking a factory or leaving the repository field asks again; it always refetches on
 * mount so a wizard reopened after connecting sees the new connection. `factory` '' is the
 * server's default factory.
 */
export const preflightKey = (factory: string, repo: string) => ['preflight', factory, repo.trim()]

export const usePreflight = (factory: string, repo: string, enabled: boolean) =>
  useQuery({
    queryKey: preflightKey(factory, repo),
    queryFn: () => api.preflight({ factory: factory || undefined, repo_url: repo.trim() }),
    enabled,
    refetchOnMount: 'always',
  })

type Mark = { sym: '✓' | '✗' | '!'; cls: string }
const OK: Mark = { sym: '✓', cls: 'ok' }
const BAD: Mark = { sym: '✗', cls: 'bad' }
const WARN: Mark = { sym: '!', cls: 'warn' }

/** The mark, the words after the server name, and whether to offer Connect. */
function describe(c: PreflightConnector): { mark: Mark; text: string; connect: boolean } {
  const as = c.account ? ` as ${c.account}` : ''
  switch (c.source) {
    case 'yours':
      return { mark: OK, text: `yours${as}`, connect: false }
    case 'shared':
      return { mark: OK, text: `shared${as}`, connect: false }
    case 'no_auth':
      return { mark: OK, text: 'no sign-in needed', connect: false }
    case 'none':
      return c.required
        ? { mark: BAD, text: 'not connected', connect: true }
        : { mark: WARN, text: 'optional, not connected: agents run without it', connect: true }
    default:
      return c.required
        ? { mark: BAD, text: "not in the connectors catalog: an admin can add it", connect: false }
        : { mark: WARN, text: "optional, not in the connectors catalog: agents run without it", connect: false }
  }
}

function repoLine(r: RepoCheck): { mark: Mark; text: string; connect: boolean } {
  if (!r.ok) return { mark: BAD, text: r.error, connect: r.checked_with === 'none' }
  const who = r.account || (r.checked_with === 'shared' ? 'the shared GitHub connection' : 'your GitHub connection')
  return { mark: OK, text: `${r.repo} reachable as ${who}`, connect: false }
}

function Row({ mark, children }: { mark: Mark; children: React.ReactNode }) {
  return (
    <li className={`check ${mark.cls}`}>
      <span className="mark" aria-hidden="true">
        {mark.sym}
      </span>
      <span>{children}</span>
    </li>
  )
}

/** Connect leaves the wizard for the Connectors page; onLeave saves the draft and closes it. */
function ConnectLink({ onLeave }: { onLeave: () => void }) {
  return (
    <>
      {' '}
      <Link to={CONNECT_FROM_WIZARD} onClick={onLeave}>
        Connect
      </Link>
    </>
  )
}

/** What the check found, one row per server the factory lists, then the repository. */
export function ChecklistRows({ data, onLeave }: { data: Preflight; onLeave: () => void }) {
  const repo = data.repo ? repoLine(data.repo) : null
  return (
    <>
      <ul className="plain checklist">
        {data.connectors.map((c) => {
          const d = describe(c)
          return (
            <Row key={c.name} mark={d.mark}>
              <code>{c.name}</code>
              {' · '}
              {d.text}
              {d.connect && <ConnectLink onLeave={onLeave} />}
            </Row>
          )
        })}
        {repo && (
          <Row mark={repo.mark}>
            Repo: {repo.text}
            {repo.connect && <ConnectLink onLeave={onLeave} />}
          </Row>
        )}
      </ul>
      {!data.can_start && <p className="muted hint">Start is off until everything marked ✗ is fixed.</p>}
    </>
  )
}

/**
 * Under the chosen factory in the New-workstream wizard: whether the signed-in user has each
 * server the factory lists (their own connection, a shared one, or none needed) and whether the
 * GitHub connection can reach the repository. A missing required server or an unreachable
 * repository turns Start off; a missing optional one is a warning.
 */
export function ConnectorChecklist({
  factory,
  repo,
  enabled = true,
  onLeave,
}: {
  factory: string
  repo: string
  enabled?: boolean
  onLeave: () => void
}) {
  const q = usePreflight(factory, repo, enabled)
  if (!enabled) return null
  const empty = q.data && q.data.connectors.length === 0 && !q.data.repo
  return (
    <section className="field connector-check" aria-label="Connectors check" data-testid="connector-checklist">
      <span className="lab">Connectors</span>
      {q.isPending && q.fetchStatus !== 'idle' && <p className="muted">Checking connectors...</p>}
      {q.isError && <p className="error">Could not check connectors: {(q.error as Error).message}</p>}
      {empty && <p className="muted">This factory needs no connectors.</p>}
      {q.data && !empty && <ChecklistRows data={q.data} onLeave={onLeave} />}
    </section>
  )
}
