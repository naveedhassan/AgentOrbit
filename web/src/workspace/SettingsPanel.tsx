import { useEffect, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from '../api'
import { useAgents, useWorkstream } from '../hooks'
import type { AutoMergeSettings, PRAutoFix, WorkstreamSettings } from '../types'
import { UsageCard } from './UsageCard'

const AUTONOMY_HINT: Record<WorkstreamSettings['autonomy'], string> = {
  low: 'Worker questions and merges come to you.',
  medium: 'The lead answers routine worker questions; you decide the real choices and approve merges.',
  high: 'As medium, and small approved green PRs may merge automatically.',
}

const cap1 = (s: string) => s[0].toUpperCase() + s.slice(1)

const DEFAULT_FIX: PRAutoFix = { ci: true, comments: true, conflicts: true, update_limit: 3 }
const DEFAULT_MERGE: AutoMergeSettings = { enabled: false, max_files: 5 }

export function SettingsPanel({ wsId }: { wsId: string }) {
  const qc = useQueryClient()
  const { data: ws } = useWorkstream(wsId)
  const agents = useAgents(wsId)
  const usage = useQuery({ queryKey: ['workstream', wsId, 'usage'], queryFn: () => api.usage(wsId) })
  const [title, setTitle] = useState('')
  const [autonomy, setAutonomy] = useState<WorkstreamSettings['autonomy']>('low')
  const [cap, setCap] = useState(1)
  const [fix, setFix] = useState<PRAutoFix>(DEFAULT_FIX)
  const [maxPRs, setMaxPRs] = useState(0)
  const [merge, setMerge] = useState<AutoMergeSettings>(DEFAULT_MERGE)
  useEffect(() => {
    if (!ws) return
    setTitle(ws.title)
    setAutonomy(ws.settings?.autonomy ?? 'low')
    setCap(ws.settings?.worker_cap ?? ws.worker_cap)
    setFix(ws.settings?.pr_auto_fix ?? DEFAULT_FIX)
    setMaxPRs(ws.settings?.max_open_prs ?? 0)
    setMerge(ws.settings?.auto_merge ?? DEFAULT_MERGE)
  }, [ws])
  const done = () => qc.invalidateQueries({ queryKey: ['workstream', wsId] })
  const save = useMutation({
    mutationFn: () => api.patchWorkstream(wsId, { title, settings: { autonomy, worker_cap: cap, pr_auto_fix: fix, max_open_prs: maxPRs, auto_merge: merge } }),
    onSuccess: done,
  })
  const pin = useMutation({ mutationFn: () => api.patchWorkstream(wsId, { pinned: !ws?.pinned }), onSuccess: done })
  const state = useMutation({
    mutationFn: (s: 'active' | 'paused' | 'archived') => api.setState(wsId, s),
    onSuccess: () => {
      done()
      qc.invalidateQueries({ queryKey: ['workstreams'] })
    },
  })
  if (!ws) return <p className="muted">Loading...</p>
  const err = [save, pin, state].find((m) => m.isError)?.error as Error | undefined
  const lead = agents.data?.find((a) => a.role === 'lead')?.model
  const worker = agents.data?.find((a) => a.role !== 'lead')?.model
  const fixSet = ws.settings?.pr_auto_fix
  const fixKinds = fixSet ? ([fixSet.ci && 'CI', fixSet.comments && 'comments', fixSet.conflicts && 'conflicts'].filter(Boolean) as string[]) : []
  return (
    <div>
      {/* Summary rows (mockup). Environment is fixed to Local Docker: it is the only compute option and the API stores none. */}
      <div data-testid="settings-summary">
        <div className="kv"><span>Environment</span><span>Local Docker</span></div>
        <div className="kv"><span>Orchestrator model</span><span>{lead ?? 'unknown'}</span></div>
        <div className="kv"><span>Agent model</span><span>{worker ?? (lead ? 'same' : 'unknown')}</span></div>
        <div className="kv"><span>Autonomy</span><span>{cap1(ws.settings?.autonomy ?? 'low')}</span></div>
        <div className="kv"><span>Worker cap</span><span>{ws.settings?.worker_cap ?? ws.worker_cap}</span></div>
        <div className="kv"><span>PR auto-fix</span><span>{fixKinds.length ? `On · ${fixKinds.join(', ')}` : 'Off'}</span></div>
        <div className="kv"><span>Usage</span><span>{usage.data ? `${usage.data.executions.length} agents · ${usage.data.total.requests} requests` : '...'}</span></div>
      </div>
      <h2>Edit</h2>
      <form
        onSubmit={(e) => {
          e.preventDefault()
          save.mutate()
        }}
      >
        <label>
          Title
          <input value={title} onChange={(e) => setTitle(e.target.value)} />
        </label>
        <label>
          Autonomy
          <select value={autonomy} onChange={(e) => setAutonomy(e.target.value as WorkstreamSettings['autonomy'])}>
            <option value="low">Low</option>
            <option value="medium">Medium</option>
            <option value="high">High</option>
          </select>
        </label>
        <p className="muted" data-testid="autonomy-hint">{AUTONOMY_HINT[autonomy]}</p>
        <label>
          Worker cap
          <input type="number" min={1} value={cap} onChange={(e) => setCap(Number(e.target.value))} />
        </label>
        <fieldset>
          <legend>Pull requests</legend>
          <p className="muted">Send these problems back to the PR's worker automatically:</p>
          {(['ci', 'comments', 'conflicts'] as const).map((k) => (
            <label key={k}>
              <input type="checkbox" checked={fix[k]} onChange={(e) => setFix({ ...fix, [k]: e.target.checked })} />
              {{ ci: 'Failed checks', comments: 'Review comments', conflicts: 'Merge conflicts' }[k]}
            </label>
          ))}
          <label>
            Auto-fix update limit
            <input type="number" min={0} value={fix.update_limit}
              onChange={(e) => setFix({ ...fix, update_limit: Number(e.target.value) })} />
          </label>
          <label>
            Max open PRs (0 = no limit)
            <input type="number" min={0} value={maxPRs} onChange={(e) => setMaxPRs(Number(e.target.value))} />
          </label>
          <p className="muted">Extra PRs open as drafts and are promoted when one merges.</p>
          <label>
            <input type="checkbox" checked={merge.enabled} disabled={autonomy !== 'high'}
              onChange={(e) => setMerge({ ...merge, enabled: e.target.checked })} />
            Auto-merge approved, green PRs (high autonomy only)
          </label>
          <label>
            Auto-merge max files
            <input type="number" min={1} value={merge.max_files}
              onChange={(e) => setMerge({ ...merge, max_files: Number(e.target.value) })} />
          </label>
        </fieldset>
        <button className="btn" disabled={save.isPending || !title.trim() || cap < 1 || fix.update_limit < 0 || maxPRs < 0 || merge.max_files < 1}>
          Save
        </button>
      </form>
      <div className="actions">
        <span className={`badge s-${ws.state}`}>{ws.state}</span>
        {ws.state === 'paused' ? (
          <button className="btn g" onClick={() => state.mutate('active')}>
            Resume
          </button>
        ) : (
          <button className="btn g" disabled={ws.state === 'archived'} onClick={() => state.mutate('paused')}>
            Pause
          </button>
        )}
        {ws.state === 'archived' ? (
          <button className="btn g" onClick={() => state.mutate('active')}>
            Unarchive
          </button>
        ) : (
          <button className="btn g" onClick={() => state.mutate('archived')}>
            Archive
          </button>
        )}
        <button className="btn g" onClick={() => pin.mutate()}>
          {ws.pinned ? 'Unpin' : 'Pin'}
        </button>
      </div>
      {err && <p className="error">{err.message}</p>}
      <UsageCard wsId={wsId} settings={ws.settings} />
    </div>
  )
}
