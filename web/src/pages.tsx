import { useState, type FormEvent } from 'react'
import { Link, Navigate, useNavigate, useParams } from 'react-router-dom'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { api } from './api'
import { useTasks, useWorkstream, useWorkstreams } from './hooks'
import { FilesTab } from './FilesTab'
import { WaitingList } from './WaitingList'
import { SetupWizard } from './SetupWizard'

export function LoginPage({ onLoggedIn }: { onLoggedIn: () => void }) {
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const login = useMutation({
    mutationFn: () => api.login(username, password),
    onSuccess: onLoggedIn,
  })
  const submit = (e: FormEvent) => {
    e.preventDefault()
    login.mutate()
  }
  return (
    <div className="login card">
      <h1 className="brand">AgentOrbit</h1>
      <form onSubmit={submit}>
        <label>
          Username
          <input value={username} onChange={(e) => setUsername(e.target.value)} autoFocus />
        </label>
        <label>
          Password
          <input type="password" value={password} onChange={(e) => setPassword(e.target.value)} />
        </label>
        <button className="btn" disabled={login.isPending}>
          Sign in
        </button>
        {login.isError && <p className="error">{(login.error as Error).message}</p>}
      </form>
    </div>
  )
}

export function WorkstreamListPage() {
  const { data, isLoading } = useWorkstreams()
  const qc = useQueryClient()
  const nav = useNavigate()
  const [title, setTitle] = useState('')
  const [repo, setRepo] = useState('')
  const [goal, setGoal] = useState('')
  const [wizard, setWizard] = useState(false)
  const create = useMutation({
    mutationFn: () => api.createWorkstream({ title, repo_url: repo, goal }),
    onSuccess: (ws) => {
      qc.invalidateQueries({ queryKey: ['workstreams'] })
      nav(`/workstreams/${ws.id}`)
    },
  })
  return (
    <main>
      <section className="card">
        <h2>Workstreams</h2>
        {isLoading ? (
          <p className="muted">Loading...</p>
        ) : !data || data.length === 0 ? (
          <p className="muted">No workstreams yet.</p>
        ) : (
          <table>
            <tbody>
              {data.map((w) => (
                <tr key={w.id}>
                  <td>
                    <Link to={`/workstreams/${w.id}`}>{w.title}</Link>
                  </td>
                  <td className="muted">{w.repo_url}</td>
                  <td>
                    <span className={`badge s-${w.state}`}>{w.state}</span>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </section>
      <section className="card">
        <h2>New workstream</h2>
        {wizard ? (
          <SetupWizard onCancel={() => setWizard(false)} />
        ) : (
          <p>
            <button type="button" className="btn" onClick={() => setWizard(true)}>
              Set up with wizard
            </button>
          </p>
        )}
        {!wizard && <form
          onSubmit={(e) => {
            e.preventDefault()
            create.mutate()
          }}
        >
          <label>
            Title
            <input value={title} onChange={(e) => setTitle(e.target.value)} />
          </label>
          <label>
            Repository URL (optional)
            <input value={repo} onChange={(e) => setRepo(e.target.value)} placeholder="https://github.com/org/repo" />
          </label>
          <label>
            Goal
            <textarea value={goal} onChange={(e) => setGoal(e.target.value)} rows={4} />
          </label>
          <button className="btn" disabled={create.isPending || !title.trim()}>
            Start
          </button>
          {create.isError && <p className="error">{(create.error as Error).message}</p>}
        </form>}
      </section>
    </main>
  )
}

const TABS = ['Agents', 'Tasks', 'PRs', 'Files'] as const

export function WorkstreamPage() {
  const { id = '' } = useParams()
  const ws = useWorkstream(id)
  const tasks = useTasks(id)
  const [tab, setTab] = useState<(typeof TABS)[number]>('Tasks')
  if (ws.isError) return <Navigate to="/" replace />
  const list = tasks.data ?? []
  const agents = list.filter((t) => t.owner_execution_id)
  return (
    <main>
      <div>
        <section className="card">
          <h2>{ws.data?.title ?? 'Workstream'}</h2>
          {ws.data && (
            <p className="muted">
              <span className={`badge s-${ws.data.state}`}>{ws.data.state}</span> {ws.data.repo_url} (up to {ws.data.worker_cap} workers)
            </p>
          )}
          {ws.data?.goal && <p>{ws.data.goal}</p>}
        </section>
        <section className="card">
          <div className="tabs" role="tablist">
            {TABS.map((t) => (
              <button key={t} role="tab" aria-selected={tab === t} className={tab === t ? 'tab active' : 'tab'} onClick={() => setTab(t)}>
                {t}
              </button>
            ))}
          </div>
          {tab === 'Tasks' && (
            <table>
              <tbody>
                {list.map((t) => (
                  <tr key={t.id}>
                    <td className="muted">{t.id}</td>
                    <td>{t.title}</td>
                    <td>
                      <span className={`badge s-${t.status}`}>{t.status}</span>
                    </td>
                  </tr>
                ))}
                {list.length === 0 && (
                  <tr>
                    <td className="muted">No tasks yet.</td>
                  </tr>
                )}
              </tbody>
            </table>
          )}
          {tab === 'Agents' && (
            <ul className="plain">
              {ws.data?.lead_execution_id && (
                <li>
                  <span className="badge">lead</span> <a href={`/chat/${ws.data.lead_execution_id}`}>{ws.data.lead_execution_id}</a>
                </li>
              )}
              {agents.map((t) => (
                <li key={t.id}>
                  <span className="badge">worker</span> <a href={`/chat/${t.owner_execution_id}`}>{t.owner_execution_id}</a>{' '}
                  <span className="muted">{t.id}</span>
                </li>
              ))}
            </ul>
          )}
          {tab === 'PRs' && (
            <ul className="plain">
              {list
                .filter((t) => t.pr_url)
                .map((t) => (
                  <li key={t.id}>
                    <span className="muted">{t.id}</span>{' '}
                    <a href={t.pr_url} target="_blank" rel="noreferrer">
                      {t.pr_url}
                    </a>
                  </li>
                ))}
              {!list.some((t) => t.pr_url) && <li className="muted">No pull requests yet.</li>}
            </ul>
          )}
          {tab === 'Files' && <FilesTab wsId={id} />}
        </section>
      </div>
      <aside className="card">
        <h2>Waiting on you</h2>
        <WaitingList wsId={id} />
      </aside>
    </main>
  )
}
