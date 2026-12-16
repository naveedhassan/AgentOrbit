import { useState, type FormEvent } from 'react'
import { useMutation } from '@tanstack/react-query'
import { api } from './api'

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

/** The "/" page: workstreams live in the sidebar, so this only points at them. */
export function EmptyState({ onNew }: { onNew: () => void }) {
  return (
    <div className="card empty" data-testid="empty-state">
      <h1>No workstream open</h1>
      <p>Pick a workstream from the sidebar, or start a new one.</p>
      <button type="button" className="btn" onClick={onNew}>
        + New workstream
      </button>
    </div>
  )
}
