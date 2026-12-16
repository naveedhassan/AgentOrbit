import type { FileContent, FileEntry, Task, Waiting, Workstream } from './types'

export class ApiError extends Error {
  constructor(public status: number, message: string) {
    super(message)
  }
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const res = await fetch(path, { credentials: 'same-origin', ...init })
  if (!res.ok) {
    let msg = res.statusText
    try {
      const body = await res.json()
      msg = body.error ?? msg
    } catch {
      /* not json */
    }
    throw new ApiError(res.status, msg)
  }
  // The server wraps every success body as {ok: true, data: ...}.
  const body = await res.json()
  return (body !== null && typeof body === 'object' && 'data' in body ? body.data : body) as T
}

const json = (body: unknown): RequestInit => ({
  method: 'POST',
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify(body),
})

export const api = {
  // The server's login handler takes a form and replies with a redirect to
  // the dashboard; the cookie is set on that response.
  async login(username: string, password: string): Promise<void> {
    const res = await fetch('/login', {
      method: 'POST',
      credentials: 'same-origin',
      headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
      body: new URLSearchParams({ username, password }),
    })
    if (!res.ok) throw new ApiError(res.status, res.status === 401 ? 'Invalid username or password' : 'Login failed')
  },
  async logout(): Promise<void> {
    await fetch('/logout', { method: 'POST', credentials: 'same-origin' })
  },
  workstreams: () => request<Workstream[]>('/api/workstreams'),
  workstream: (id: string) => request<Workstream>(`/api/workstreams/${id}`),
  createWorkstream: (b: { title: string; repo_url: string; goal: string }) =>
    request<Workstream>('/api/workstreams', json(b)),
  tasks: (id: string) => request<Task[]>(`/api/workstreams/${id}/tasks`),
  files: (id: string) => request<FileEntry[]>(`/api/workstreams/${id}/files`),
  file: (id: string, path: string) =>
    request<FileContent>(`/api/workstreams/${id}/files/${path.split('/').map(encodeURIComponent).join('/')}`),
  waiting: (id: string) => request<Waiting>(`/api/workstreams/${id}/waiting`),
  answer: (execId: string, answer: string, approved = true) =>
    request<{ execution_id: string }>(`/api/executions/${execId}/answer`, json({ answer, approved })),
}
