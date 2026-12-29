import type { Activity, CatalogServer, Preflight, Connector, ConnectionResult, Me, ProbeResult, RemoveServerResult, ServerInput, UpdateServerResult, UnknownConnector, Host, HostInput, HostQueue, HostStatus, AgentInfo, Automation, AutomationInput, AppNotification, FileContent, FileEntry, MergeMethod, PRFull, PRSummary, ReviewEvent, FactorySummary, FactoryListItem, FactoryProblem, FactoryVersion, BlueprintGraph, Task, Waiting, Workstream, WorkstreamSettings, WorkstreamUsage } from './types'

export class ApiError extends Error {
  /** `data` is the error body's data, when it has one (a 409 from creating a workstream carries its preflight). */
  constructor(public status: number, message: string, public data?: unknown) {
    super(message)
  }
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const res = await fetch(path, { credentials: 'same-origin', ...init })
  if (!res.ok) {
    let msg = res.statusText
    let data: unknown
    try {
      const body = await res.json()
      msg = body.error ?? msg
      data = body.data
    } catch {
      /* not json */
    }
    throw new ApiError(res.status, msg, data)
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

const encodePath = (p: string) => p.split('/').map(encodeURIComponent).join('/')

const patch = (body: unknown): RequestInit => ({ ...json(body), method: 'PATCH' })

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
  /** A 409 means the workstream can't start yet: the ApiError's data is the Preflight. */
  createWorkstream: (b: { title: string; repo_url: string; goal: string; factory?: string; autonomy?: string }) =>
    request<Workstream>('/api/workstreams', json(b)),
  /** The wizard's check: the factory's connectors for the signed-in user, and the repository. */
  preflight: (b: { factory?: string; repo_url: string }) => request<Preflight>('/api/workstreams/preflight', json(b)),
  factories: () => request<FactorySummary[]>('/api/factories'),
  // Factory editor. `which` is a version number, 'draft', 'published' or
  // 'current' (the draft if any, else the published version).
  factoryList: () => request<FactoryListItem[]>('/api/factories?all=1'),
  createFactory: (name: string, from?: string) =>
    request<{ factory: FactoryListItem; version: FactoryVersion }>('/api/factories', json(from ? { name, from } : { name })),
  factoryVersion: (id: string, which: string) => request<FactoryVersion>(`/api/factories/${id}/versions/${which}`),
  /** etag null creates the file (If-None-Match: *). A stale etag fails with 409. */
  saveFactoryFile: (id: string, path: string, content: string, etag: string | null) =>
    request<{ path: string; etag: string; version: FactoryVersion }>(`/api/factories/${id}/draft/files/${encodePath(path)}`, {
      method: 'PUT',
      headers: etag === null ? { 'If-None-Match': '*' } : { 'If-Match': etag },
      body: content,
    }),
  deleteFactoryFile: (id: string, path: string, etag?: string) =>
    request<{ version: FactoryVersion }>(`/api/factories/${id}/draft/files/${encodePath(path)}`, {
      method: 'DELETE',
      headers: etag ? { 'If-Match': etag } : {},
    }),
  validateFactory: (id: string) =>
    request<{ problems: FactoryProblem[]; graph: BlueprintGraph | null }>(`/api/factories/${id}/draft/validate`, { method: 'POST' }),
  publishFactory: (id: string) => request<FactoryVersion>(`/api/factories/${id}/draft/publish`, { method: 'POST' }),
  importFactory: (file: File, name?: string) => {
    const form = new FormData()
    form.append('file', file)
    if (name) form.append('name', name)
    return request<{ factory: FactoryListItem; version: FactoryVersion }>('/api/factories/import', { method: 'POST', body: form })
  },
  factoryExportUrl: (id: string, which: string) => `/api/factories/${id}/versions/${which}/export`,
  patchWorkstream: (id: string, b: { title?: string; pinned?: boolean; settings?: Partial<WorkstreamSettings> }) =>
    request<Workstream>(`/api/workstreams/${id}`, patch(b)),
  setState: (id: string, state: 'active' | 'paused' | 'archived') =>
    request<Workstream>(`/api/workstreams/${id}/state`, json({ state })),
  /** Starts a new lead for a failed workstream, optionally re-pinned to a newer published factory version. */
  retryLead: (id: string, factoryVersionId?: string) =>
    request<Workstream>(
      `/api/workstreams/${id}/retry`,
      json(factoryVersionId ? { factory_version_id: factoryVersionId } : {}),
    ),
  sendMessage: (id: string, text: string) =>
    request<{ queued: boolean; answered?: boolean }>(`/api/workstreams/${id}/messages`, json({ text, queue: true })),
  activity: (id: string, limit = 100) => request<Activity[]>(`/api/workstreams/${id}/activity?limit=${limit}`),
  interrupt: (id: string, execId: string) =>
    request<{ interrupted: string }>(`/api/workstreams/${id}/agents/${encodeURIComponent(execId)}/interrupt`, {
      method: 'POST',
    }),
  usage: (id: string) => request<WorkstreamUsage>(`/api/workstreams/${id}/usage`),
  agents: (id: string) => request<AgentInfo[]>(`/api/workstreams/${id}/agents`),
  tasks: (id: string) => request<Task[]>(`/api/workstreams/${id}/tasks`),
  files: (id: string) => request<FileEntry[]>(`/api/workstreams/${id}/files`),
  file: (id: string, path: string) =>
    request<FileContent>(`/api/workstreams/${id}/files/${path.split('/').map(encodeURIComponent).join('/')}`),
  /** Saves a file. Pass the etag it was read with, or null to create it (If-None-Match: *). */
  saveFile: (id: string, path: string, content: string, etag: string | null) =>
    request<{ path: string; etag: string }>(`/api/workstreams/${id}/files/${encodePath(path)}`, {
      method: 'PUT',
      headers: etag === null ? { 'If-None-Match': '*' } : { 'If-Match': etag },
      body: content,
    }),
  commentFile: (id: string, path: string, text: string) =>
    request<{ queued: boolean }>(`/api/workstreams/${id}/files/${encodePath(path)}/comments`, json({ text })),
  rawFileUrl: (id: string, path: string) => `/api/workstreams/${id}/files/${encodePath(path)}?raw=1`,
  notifications: (id: string) => request<AppNotification[]>(`/api/workstreams/${id}/notifications?unacked=1`),
  ackNotifications: (id: string, nid?: number) =>
    request<{ acked: number }>(`/api/workstreams/${id}/notifications/ack${nid ? `/${nid}` : ''}`, { method: 'POST' }),
  prs: (id: string) => request<PRSummary[]>(`/api/workstreams/${id}/prs`),
  pr: (id: string, n: number) => request<PRFull>(`/api/workstreams/${id}/prs/${n}`),
  /** The diff route answers text/plain, not the JSON envelope. */
  async prDiff(id: string, n: number): Promise<string> {
    const res = await fetch(`/api/workstreams/${id}/prs/${n}/diff`, { credentials: 'same-origin' })
    if (!res.ok) throw new ApiError(res.status, res.statusText)
    return res.text()
  },
  mergePR: (id: string, n: number, method: MergeMethod) =>
    request<{ merged: number }>(`/api/workstreams/${id}/prs/${n}/merge`, json({ method })),
  reviewPR: (id: string, n: number, event: ReviewEvent, body: string) =>
    /** note: set when GitHub refused the event and the review was posted another way (a change request as a comment). */
    request<{ reviewed: number; event: ReviewEvent; note?: string }>(`/api/workstreams/${id}/prs/${n}/review`, json({ event, body })),
  automations: (id: string) => request<Automation[]>(`/api/workstreams/${id}/automations`),
  createAutomation: (id: string, a: AutomationInput) =>
    request<Automation>(`/api/workstreams/${id}/automations`, json(a)),
  patchAutomation: (id: string, aid: string, a: AutomationInput) =>
    request<Automation>(`/api/workstreams/${id}/automations/${aid}`, { ...json(a), method: 'PATCH' }),
  deleteAutomation: (id: string, aid: string) =>
    request<{ deleted: string }>(`/api/workstreams/${id}/automations/${aid}`, { method: 'DELETE' }),
  approveAutomation: (id: string, aid: string) =>
    request<Automation>(`/api/workstreams/${id}/automations/${aid}/approve`, { method: 'POST' }),
  rotateAutomationSecret: (id: string, aid: string) =>
    request<Automation>(`/api/workstreams/${id}/automations/${aid}/secret`, { method: 'POST' }),
  testFireAutomation: (id: string, aid: string) =>
    request<{ fired: string }>(`/api/workstreams/${id}/automations/${aid}/test-fire`, { method: 'POST' }),
  cronPreview: (id: string, cron: string, tz: string) =>
    request<{ next: string[] }>(
      `/api/workstreams/${id}/automations/preview?cron_expr=${encodeURIComponent(cron)}&tz=${encodeURIComponent(tz)}&n=3`,
    ),
  prInbox: () => request<PRSummary[]>('/api/pr-inbox'),
  hosts: () => request<Host[]>('/api/hosts'),
  createHost: (h: HostInput) => request<Host>('/api/hosts', json(h)),
  patchHost: (id: string, b: { name?: string; capacity?: number; status?: HostStatus; labels?: Record<string, string> }) =>
    request<Host>(`/api/hosts/${encodeURIComponent(id)}`, patch(b)),
  deleteHost: (id: string) => request<{ ok: boolean }>(`/api/hosts/${encodeURIComponent(id)}`, { method: 'DELETE' }),
  testHost: (id: string) => request<{ ok: boolean; error?: string }>(`/api/hosts/${encodeURIComponent(id)}/test`, { method: 'POST' }),
  hostQueue: () => request<HostQueue>('/api/hosts/queue'),
  setGlobalLimit: (n: number) =>
    request<{ global_limit: number }>('/api/hosts/limits', { ...json({ global_limit: n }), method: 'PUT' }),
  me: () => request<Me>('/api/me'),
  connectors: () => request<Connector[]>('/api/connectors'),
  /** Tests the token and stores it only if it works; a failing token rejects with the server's reason. */
  connect: (name: string, token: string) =>
    request<ConnectionResult>(`/api/connectors/${encodeURIComponent(name)}/connection`, { ...json({ token }), method: 'PUT' }),
  disconnect: (name: string) =>
    request<{ disconnected: string }>(`/api/connectors/${encodeURIComponent(name)}/connection`, { method: 'DELETE' }),
  testConnection: (name: string) =>
    request<ConnectionResult>(`/api/connectors/${encodeURIComponent(name)}/connection/test`, { method: 'POST' }),
  // Admins: the catalog and shared connections.
  addServer: (input: ServerInput) => request<CatalogServer>('/api/connectors', json(input)),
  /** The name is fixed. Users' tokens stay, unless the URL moves to another host: then every connection is deleted. */
  updateServer: (name: string, input: ServerInput) =>
    request<UpdateServerResult>(`/api/connectors/${encodeURIComponent(name)}`, { ...json(input), method: 'PUT' }),
  /** Deletes every connection to the server too. Built-in servers answer 409. */
  removeServer: (name: string) =>
    request<RemoveServerResult>(`/api/connectors/${encodeURIComponent(name)}`, { method: 'DELETE' }),
  /** Tests the token and stores it as the shared connection only if it works. */
  setShared: (name: string, token: string) =>
    request<ConnectionResult>(`/api/connectors/${encodeURIComponent(name)}/shared`, { ...json({ token }), method: 'PUT' }),
  removeShared: (name: string) =>
    request<{ disconnected: string }>(`/api/connectors/${encodeURIComponent(name)}/shared`, { method: 'DELETE' }),
  /** Calls the server once and lists its tools; nothing is stored. Rejects when it didn't answer as an MCP server. */
  probeServer: (input: { name?: string; url: string; auth_type: string; headers: Record<string, string>; token?: string }) =>
    request<ProbeResult>('/api/connectors/probe', json(input)),
  /** Published factories naming servers that are not in the catalog. */
  unknownConnectors: () => request<UnknownConnector[]>('/api/connectors/unknown'),
  waiting: (id: string) => request<Waiting>(`/api/workstreams/${id}/waiting`),
  answer: (execId: string, answer: string, approved = true) =>
    request<{ execution_id: string }>(`/api/executions/${execId}/answer`, json({ answer, approved })),
}
