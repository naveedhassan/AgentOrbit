import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from '../api'
import { useAutomations } from '../hooks'
import type { Automation, AutomationTrigger } from '../types'
import { ago } from './status'

const blank = { name: '', trigger_type: 'cron' as AutomationTrigger, cron_expr: '0 9 * * 1-5', tz: 'UTC', message_template: '', filter: '' }

/** Next fire times for a cron expression, computed by the server so the preview matches the scheduler. */
function CronPreview({ wsId, cron, tz }: { wsId: string; cron: string; tz: string }) {
  const q = useQuery({
    queryKey: ['workstream', wsId, 'automations', 'preview', cron, tz],
    queryFn: () => api.cronPreview(wsId, cron, tz),
    enabled: cron.trim() !== '',
    retry: false,
  })
  if (q.isError) return <p className="error" data-testid="cron-error">{(q.error as Error).message}</p>
  if (!q.data) return null
  return (
    <p className="muted" data-testid="cron-preview">
      Next: {q.data.next.map((t) => new Date(t).toLocaleString(undefined, { timeZone: tz || 'UTC', timeZoneName: 'short' })).join(' · ')}
    </p>
  )
}

/** Shows a webhook signing secret once, with how to use it. */
function SecretNotice({ secret, onDismiss }: { secret: string; onDismiss: () => void }) {
  return (
    <div className="note" role="status" data-testid="webhook-secret">
      <p>
        <strong>Signing secret.</strong> Copy it now; it is not shown again. Sign each delivery body with HMAC-SHA256 and send
        it as <code>X-Signature-256: sha256=&lt;hex&gt;</code>.
      </p>
      <code>{secret}</code>{' '}
      <button className="btn g" onClick={onDismiss}>
        Done
      </button>
    </div>
  )
}

/** Parses "key=value, key=value" into a filter object. */
function parseFilter(s: string): Record<string, string> {
  const out: Record<string, string> = {}
  for (const part of s.split(',')) {
    const [k, ...v] = part.split('=')
    if (k.trim() && v.length) out[k.trim()] = v.join('=').trim()
  }
  return out
}

function Row({ wsId, a }: { wsId: string; a: Automation }) {
  const qc = useQueryClient()
  const [msg, setMsg] = useState('')
  const [secret, setSecret] = useState('')
  const [open, setOpen] = useState(false)
  const done = () => qc.invalidateQueries({ queryKey: ['workstream', wsId, 'automations'] })
  const approve = useMutation({ mutationFn: () => api.approveAutomation(wsId, a.id), onSuccess: done })
  const toggle = useMutation({ mutationFn: () => api.patchAutomation(wsId, a.id, { enabled: !a.enabled }), onSuccess: done })
  const remove = useMutation({ mutationFn: () => api.deleteAutomation(wsId, a.id), onSuccess: done })
  const fire = useMutation({
    mutationFn: () => api.testFireAutomation(wsId, a.id),
    onSuccess: () => setMsg('Sent to the lead'),
    onError: (e) => setMsg((e as Error).message),
  })
  const rotate = useMutation({
    mutationFn: () => api.rotateAutomationSecret(wsId, a.id),
    onSuccess: (r) => {
      setSecret(r.webhook_secret ?? '')
      done()
    },
    onError: (e) => setMsg((e as Error).message),
  })
  const when = a.trigger_type === 'cron' ? `${a.cron_expr} (${a.tz})` : `${a.trigger_type} ${JSON.stringify(a.filter)}`
  // Next run: the server's own cron preview, so it matches the scheduler.
  const next = useQuery({
    queryKey: ['workstream', wsId, 'automations', 'preview', a.cron_expr, a.tz],
    queryFn: () => api.cronPreview(wsId, a.cron_expr, a.tz),
    enabled: a.trigger_type === 'cron' && a.enabled && a.cron_expr.trim() !== '',
    retry: false,
  })
  const nextAt = next.data?.next?.[0]
  const nextIn = nextAt ? untilText(Date.parse(nextAt) - Date.now()) : ''
  const status = !a.approved ? { cls: 'st ip', text: 'needs approval' } : !a.enabled ? { cls: 'st td', text: 'disabled' } : { cls: 'ck', text: 'active' }
  return (
    <div data-testid="automation">
      <button type="button" className="row" aria-expanded={open} onClick={() => setOpen(!open)}>
        <span>
          {a.name}
          <br />
          <span className="num">
            {when}
            {a.last_fired_at ? ` · last run ${ago(a.last_fired_at)} ago` : ''}
            {nextIn ? ` · next in ${nextIn}` : ''}
          </span>
        </span>
        <span className={status.cls}>{status.text}</span>
      </button>
      {open && (
        <div className="detail">
          {!a.approved && <span className="badge">Needs approval</span>}
          {!a.enabled && <span className="badge">Disabled</span>}
          <p>{a.message_template}</p>
          <div className="actions">
            {!a.approved && (
              <button className="btn" onClick={() => approve.mutate()} disabled={approve.isPending}>
                Approve
              </button>
            )}
            <button className="btn g" onClick={() => fire.mutate()} disabled={!a.approved || fire.isPending}>
              Test fire
            </button>
            {a.trigger_type === 'webhook' && (
              <button className="btn g" onClick={() => rotate.mutate()} disabled={rotate.isPending}>
                Rotate secret
              </button>
            )}
            <button className="btn g" onClick={() => toggle.mutate()} disabled={toggle.isPending}>
              {a.enabled ? 'Disable' : 'Enable'}
            </button>
            <button className="btn g" onClick={() => remove.mutate()} disabled={remove.isPending}>
              Delete
            </button>
            {msg && <span className="muted" role="status">{msg}</span>}
          </div>
        </div>
      )}
      {secret && <SecretNotice secret={secret} onDismiss={() => setSecret('')} />}
    </div>
  )
}

function untilText(ms: number): string {
  if (ms <= 0) return 'now'
  const m = Math.round(ms / 60000)
  if (m < 60) return `${Math.max(m, 1)}m`
  if (m < 1440) return `${Math.round(m / 60)}h`
  return `${Math.round(m / 1440)}d`
}

/** Workstream automations: list, approve, test-fire, and create with a cron preview. */
export function AutomationsPanel({ wsId }: { wsId: string }) {
  const qc = useQueryClient()
  const { data, isError } = useAutomations(wsId)
  const [f, setF] = useState(blank)
  const [error, setError] = useState('')
  const [newSecret, setNewSecret] = useState('')
  const create = useMutation({
    mutationFn: () =>
      api.createAutomation(wsId, {
        name: f.name,
        trigger_type: f.trigger_type,
        cron_expr: f.trigger_type === 'cron' ? f.cron_expr : '',
        tz: f.tz,
        filter: parseFilter(f.filter),
        message_template: f.message_template,
      }),
    onSuccess: (a) => {
      setNewSecret(a.webhook_secret ?? '')
      setF(blank)
      setError('')
      qc.invalidateQueries({ queryKey: ['workstream', wsId, 'automations'] })
    },
    onError: (e) => setError((e as Error).message),
  })
  const set = (k: keyof typeof blank) => (e: { target: { value: string } }) => setF({ ...f, [k]: e.target.value })
  return (
    <div>
      {isError && <p className="error">Could not load automations.</p>}
      {data && data.length === 0 && <p className="muted">No automations yet.</p>}
      {newSecret && <SecretNotice secret={newSecret} onDismiss={() => setNewSecret('')} />}
      {(data ?? []).map((a) => <Row key={a.id} wsId={wsId} a={a} />)}
      <details style={{ marginTop: 12 }}>
      <summary>New automation</summary>
      <form
        onSubmit={(e) => {
          e.preventDefault()
          create.mutate()
        }}
      >
        <label>
          Name <input value={f.name} onChange={set('name')} />
        </label>
        <label>
          Trigger{' '}
          <select value={f.trigger_type} onChange={set('trigger_type')}>
            <option value="cron">Schedule (cron)</option>
            <option value="github">GitHub PR change</option>
            <option value="webhook">Webhook</option>
          </select>
        </label>
        {f.trigger_type === 'cron' ? (
          <>
            <label>
              Cron <input value={f.cron_expr} onChange={set('cron_expr')} />
            </label>
            <label>
              Time zone <input value={f.tz} onChange={set('tz')} />
            </label>
            <CronPreview wsId={wsId} cron={f.cron_expr} tz={f.tz} />
          </>
        ) : (
          <label>
            Filter (key=value, comma separated){' '}
            <input
              value={f.filter}
              onChange={set('filter')}
              placeholder={f.trigger_type === 'github' ? 'checks=failure' : 'source=deploys, event=finished'}
            />
          </label>
        )}
        <label>
          Message to the lead <textarea value={f.message_template} onChange={set('message_template')} />
        </label>
        {error && <p className="error" role="alert">{error}</p>}
        <button className="btn" type="submit" disabled={create.isPending || !f.name || !f.message_template}>
          Create
        </button>
      </form>
      </details>
    </div>
  )
}
