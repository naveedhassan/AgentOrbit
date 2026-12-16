import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api, ApiError } from '../api'
import type { Host, HostInput, HostQueue } from '../types'

const blankForm = { name: '', kind: 'docker-ssh' as HostInput['kind'], endpoint: '', capacity: '2', labels: '', proxy_url: '', bind_ip: '', allow_workstreams: false, ssh_private_key: '', ssh_host_key: '', tls_ca: '', tls_cert: '', tls_key: '' }

/** Parses "key=value, key" into a label map. */
function parseLabels(s: string): Record<string, string> {
  const out: Record<string, string> = {}
  for (const part of s.split(',')) {
    const [k, ...v] = part.split('=')
    if (k.trim()) out[k.trim()] = v.join('=').trim()
  }
  return out
}

function fmtLabels(l: Record<string, string>) {
  return Object.entries(l)
    .map(([k, v]) => (v ? `${k}=${v}` : k))
    .join(', ')
}

function HostRow({ h }: { h: Host }) {
  const qc = useQueryClient()
  const [cap, setCap] = useState(String(h.capacity))
  const [msg, setMsg] = useState('')
  const refresh = () => qc.invalidateQueries({ queryKey: ['hosts'] })
  const fail = (e: unknown) => setMsg((e as Error).message)
  const patch = useMutation({ mutationFn: (b: Parameters<typeof api.patchHost>[1]) => api.patchHost(h.id, b), onSuccess: () => { setMsg(''); refresh() }, onError: fail })
  const remove = useMutation({ mutationFn: () => api.deleteHost(h.id), onSuccess: refresh, onError: fail })
  const test = useMutation({
    mutationFn: () => api.testHost(h.id),
    onSuccess: (r) => setMsg(r.ok ? 'Reachable' : (r.error ?? 'Not reachable')),
    onError: fail,
  })
  const isLocal = h.kind === 'local'
  return (
    <li className="card" data-testid="host">
      <strong>{h.name}</strong> <span className="badge">{h.kind}</span> <span className="badge">{h.status}</span>{' '}
      {!isLocal && <code>{h.endpoint}</code>}
      <p className="muted">
        {h.used} in use of {h.capacity === 0 ? 'unlimited' : h.capacity}
        {h.free !== null && ` (${h.free} free)`}
        {Object.keys(h.labels).length > 0 && ` · labels: ${fmtLabels(h.labels)}`}
        {!isLocal && (h.has_credential ? ' · credential stored' : ' · no credential')}
      </p>
      <div className="actions">
        <label>
          Capacity
          <input aria-label={`Capacity of ${h.name}`} type="number" min={isLocal ? 0 : 1} value={cap} onChange={(e) => setCap(e.target.value)} />
        </label>
        <button className="btn" disabled={patch.isPending || cap === String(h.capacity)} onClick={() => patch.mutate({ capacity: Number(cap) })}>
          Save capacity
        </button>
        {!isLocal && h.status !== 'draining' && <button className="btn" onClick={() => patch.mutate({ status: 'draining' })}>Drain</button>}
        {!isLocal && h.status === 'disabled' && <button className="btn" onClick={() => patch.mutate({ status: 'active' })}>Enable</button>}
        {!isLocal && h.status !== 'disabled' && <button className="btn" onClick={() => patch.mutate({ status: 'disabled' })}>Disable</button>}
        {!isLocal && (h.status === 'draining' || h.status === 'offline') && <button className="btn" onClick={() => patch.mutate({ status: 'active' })}>Activate</button>}
        {!isLocal && <button className="btn" onClick={() => test.mutate()} disabled={test.isPending}>Test connection</button>}
        {!isLocal && <button className="btn danger" onClick={() => remove.mutate()} disabled={remove.isPending}>Delete</button>}
      </div>
      {msg && <p className="error" role="status">{msg}</p>}
    </li>
  )
}

function AddHost() {
  const qc = useQueryClient()
  const [f, setF] = useState(blankForm)
  const [error, setError] = useState('')
  const set = (k: keyof typeof blankForm) => (e: { target: { value: string } }) => setF({ ...f, [k]: e.target.value })
  const create = useMutation({
    mutationFn: () => {
      const credential = f.kind === 'docker-ssh'
        ? { ssh_private_key: f.ssh_private_key, ssh_host_key: f.ssh_host_key }
        : { tls_ca: f.tls_ca, tls_cert: f.tls_cert, tls_key: f.tls_key }
      return api.createHost({
        name: f.name, kind: f.kind, endpoint: f.endpoint, capacity: Number(f.capacity),
        labels: parseLabels(f.labels), options: {
          ...(f.proxy_url ? { proxy_url: f.proxy_url } : {}),
          bind_ip: f.bind_ip.trim(),
          ...(f.allow_workstreams ? { allow_workstreams: true } : {}),
        },
        credential,
      })
    },
    onSuccess: () => {
      setF(blankForm) // the secrets leave the page state as soon as they are sent
      setError('')
      qc.invalidateQueries({ queryKey: ['hosts'] })
    },
    onError: (e) => setError((e as Error).message),
  })
  return (
    <form
      className="card"
      onSubmit={(e) => {
        e.preventDefault()
        create.mutate()
      }}
    >
      <h3>Add a remote Docker host</h3>
      <label>Name<input value={f.name} onChange={set('name')} required /></label>
      <label>
        Connection
        <select value={f.kind} onChange={set('kind')}>
          <option value="docker-ssh">Docker over SSH</option>
          <option value="docker-tls">Docker over TLS</option>
        </select>
      </label>
      <label>
        Endpoint
        <input value={f.endpoint} onChange={set('endpoint')} required placeholder={f.kind === 'docker-ssh' ? 'ssh://user@host:22' : 'tcp://host:2376'} />
      </label>
      <label>Capacity (concurrent sandboxes)<input type="number" min={1} value={f.capacity} onChange={set('capacity')} required /></label>
      <label>Labels (key=value, comma separated)<input value={f.labels} onChange={set('labels')} placeholder="region=eu, gpu" /></label>
      <label>Orchestrator URL reachable from the host<input value={f.proxy_url} onChange={set('proxy_url')} placeholder="https://orchestrator.example.net" /></label>
      <label>
        Agent port bind address (required)
        <input value={f.bind_ip} onChange={set('bind_ip')} required placeholder="10.0.0.5" />
      </label>
      <p className="muted">Use a private or VPN address of that machine: the agent port carries the agent password in plain HTTP.</p>
      <label>
        <input type="checkbox" checked={f.allow_workstreams} onChange={(e) => setF({ ...f, allow_workstreams: e.target.checked })} />
        Allow workstream agents on this host
      </label>
      <p className="muted">A remote host has no shared folder, so workstream agents there work without one. Leave this off unless you accept that.</p>
      {f.kind === 'docker-ssh' ? (
        <>
          <label>SSH private key (write only)<textarea value={f.ssh_private_key} onChange={set('ssh_private_key')} rows={4} autoComplete="off" required /></label>
          <label>Server host key to pin (authorized_keys format)<textarea value={f.ssh_host_key} onChange={set('ssh_host_key')} rows={2} required /></label>
        </>
      ) : (
        <>
          <label>CA certificate (PEM)<textarea value={f.tls_ca} onChange={set('tls_ca')} rows={3} required /></label>
          <label>Client certificate (PEM)<textarea value={f.tls_cert} onChange={set('tls_cert')} rows={3} required /></label>
          <label>Client key (PEM, write only)<textarea value={f.tls_key} onChange={set('tls_key')} rows={3} autoComplete="off" required /></label>
        </>
      )}
      <p className="muted">Credentials are stored encrypted and never shown again.</p>
      {error && <p className="error">{error}</p>}
      <button className="btn" type="submit" disabled={create.isPending}>Add host</button>
    </form>
  )
}

/** Global limit and the executions waiting for a host. */
export function HostQueueView({ queue }: { queue: HostQueue }) {
  const qc = useQueryClient()
  const [limit, setLimit] = useState(String(queue.global_limit))
  const save = useMutation({
    mutationFn: () => api.setGlobalLimit(Number(limit)),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['hosts'] }),
  })
  return (
    <section className="card" data-testid="host-queue">
      <h2>Queue</h2>
      <p className="muted">
        {queue.in_use} sandboxes in use{queue.global_limit > 0 ? ` of a global limit of ${queue.global_limit}` : ' (no global limit)'}.
      </p>
      <div className="actions">
        <label>
          Global limit (0 = unlimited)
          <input aria-label="Global limit" type="number" min={0} value={limit} onChange={(e) => setLimit(e.target.value)} />
        </label>
        <button className="btn" onClick={() => save.mutate()} disabled={save.isPending || limit === String(queue.global_limit)}>
          Save limit
        </button>
      </div>
      {queue.items.length === 0 ? (
        <p className="muted">Nothing is waiting for a host.</p>
      ) : (
        <ul className="plain">
          {queue.items.map((it) => (
            <li key={it.execution_id} data-testid="queue-item">
              {it.workstream_title ? `${it.workstream_title}: ` : ''}
              <code>{it.execution_id.slice(0, 8)}</code> ({it.template_id}) <span className="muted">{it.reason}</span>
            </li>
          ))}
        </ul>
      )}
    </section>
  )
}

/** Admin page: hosts that run sandboxes, their load, and the global queue. */
export function HostsPage() {
  const hosts = useQuery({ queryKey: ['hosts'], queryFn: api.hosts, refetchInterval: 15_000 })
  const queue = useQuery({ queryKey: ['hosts', 'queue'], queryFn: api.hostQueue, refetchInterval: 5_000 })
  if (hosts.error instanceof ApiError && hosts.error.status === 403) {
    return (
      <main>
        <section className="card">
          <p className="error">Hosts are managed by administrators.</p>
        </section>
      </main>
    )
  }
  return (
    <main>
      <section className="card">
        <h2>Hosts</h2>
        {hosts.isLoading && <p className="muted">Loading...</p>}
        {hosts.isError && <p className="error">{(hosts.error as Error).message}</p>}
        <ul className="plain">{(hosts.data ?? []).map((h) => <HostRow key={`${h.id}:${h.capacity}:${h.status}`} h={h} />)}</ul>
      </section>
      {queue.data && <HostQueueView key={queue.data.global_limit} queue={queue.data} />}
      <AddHost />
    </main>
  )
}
