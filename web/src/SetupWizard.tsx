import { useEffect, useState } from 'react'
import { useNavigate } from 'react-router-dom'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from './api'
import type { WorkstreamSettings } from './types'

type Autonomy = WorkstreamSettings['autonomy']

// Compute options are shaped as hosts so remote hosts can be listed later.
export const COMPUTE_OPTIONS = [{ id: 'local', label: 'Local Docker', description: 'Agents run in containers on this machine.' }]

// Involvement maps to the autonomy setting.
export const INVOLVEMENT: { autonomy: Autonomy; label: string; hint: string }[] = [
  { autonomy: 'low', label: 'Low', hint: 'Hands-on: you approve merges and automations; agents ask you questions.' },
  { autonomy: 'medium', label: 'Medium', hint: 'Balanced: the lead answers routine questions; you decide the rest.' },
  { autonomy: 'high', label: 'High', hint: 'Hands-off: the lead decides most things; small approved green PRs can auto-merge.' },
]

/**
 * Create-workstream modal (mockup screen 2), opened from the sidebar and the empty state.
 * Starters are option cards; below them: where it runs, repository and advanced (autonomy).
 * Deviation from the mockup: a Name input and a Goal box are added because the create API
 * needs a title and the lead starts from the goal. There is no model picker: the API and the
 * settings expose no model for creation, so models come from the starter's templates.
 * Finishing creates the workstream and opens its chat (there is no draft state).
 */
export function SetupWizard({ onCancel }: { onCancel: () => void }) {
  const nav = useNavigate()
  const qc = useQueryClient()
  const starters = useQuery({ queryKey: ['starters'], queryFn: api.starters })
  const [compute, setCompute] = useState(COMPUTE_OPTIONS[0].id)
  const [starterId, setStarterId] = useState('')
  const [title, setTitle] = useState('')
  const [repo, setRepo] = useState('')
  const [goal, setGoal] = useState('')
  const [autonomy, setAutonomy] = useState<Autonomy | ''>('')
  const starter = starters.data?.find((s) => s.id === starterId)
  const effective: Autonomy = autonomy || starter?.settings.autonomy || 'low'

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onCancel()
    }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [onCancel])

  const create = useMutation({
    mutationFn: () => api.createWorkstream({ title, repo_url: repo, goal, starter: starterId || undefined, autonomy: effective }),
    onSuccess: (ws) => {
      qc.invalidateQueries({ queryKey: ['workstreams'] })
      nav(`/workstreams/${ws.id}`)
      onCancel()
    },
  })

  return (
    <div
      className="modal-bg"
      data-testid="modal-backdrop"
      onMouseDown={(e) => {
        if (e.target === e.currentTarget) onCancel()
      }}
    >
      <div className="modal" role="dialog" aria-modal="true" aria-labelledby="new-ws-title">
        <div className="mono muted">New workstream</div>
        <h3 id="new-ws-title">
          Start with a <u>starter</u>
        </h3>
        {starters.isLoading && <p className="muted">Loading...</p>}
        {starters.isError && <p className="error">Could not load starters.</p>}
        <div role="radiogroup" aria-label="Starter">
          {starters.data?.map((s) => (
            <button
              key={s.id}
              type="button"
              role="radio"
              aria-checked={starterId === s.id}
              className={starterId === s.id ? 'opt sel' : 'opt'}
              onClick={() => setStarterId(s.id)}
            >
              <b>{s.title}</b>
              <span>{s.description}</span>
            </button>
          ))}
        </div>
        <hr />
        <div className="field">
          <label>
            Name
            <input value={title} onChange={(e) => setTitle(e.target.value)} autoFocus />
          </label>
        </div>
        <div className="field">
          <label>
            Goal
            <textarea value={goal} onChange={(e) => setGoal(e.target.value)} rows={3} placeholder={starter?.goal_prompt} />
          </label>
          {starter && (
            <ul className="muted" data-testid="goal-hints">
              {starter.goal_hints.map((h) => (
                <li key={h}>{h}</li>
              ))}
            </ul>
          )}
        </div>
        <div className="field">
          <label>
            Where it runs
            <select value={compute} onChange={(e) => setCompute(e.target.value)}>
              {COMPUTE_OPTIONS.map((c) => (
                <option key={c.id} value={c.id}>
                  {c.label}: {c.description}
                </option>
              ))}
            </select>
          </label>
        </div>
        <div className="field">
          <label>
            Repository
            <input value={repo} onChange={(e) => setRepo(e.target.value)} placeholder="https://github.com/org/repo (optional)" />
          </label>
        </div>
        <div className="field" role="radiogroup" aria-label="Advanced: models and autonomy">
          <span className="lab">Advanced · models and autonomy</span>
          <div className="seg">
            {INVOLVEMENT.map((o) => (
              <label key={o.autonomy} className={effective === o.autonomy ? 'sel' : undefined} title={o.hint}>
                <input type="radio" name="autonomy" checked={effective === o.autonomy} onChange={() => setAutonomy(o.autonomy)} />
                {o.label}
              </label>
            ))}
          </div>
          <p className="muted" data-testid="autonomy-hint">
            {INVOLVEMENT.find((o) => o.autonomy === effective)?.hint} Models follow the starter's agent templates.
          </p>
        </div>
        {create.isError && <p className="error">{(create.error as Error).message}</p>}
        <div className="foot">
          <button type="button" className="btn g" onClick={onCancel}>
            Cancel
          </button>
          <button type="button" className="btn" disabled={create.isPending || !title.trim()} onClick={() => create.mutate()}>
            Start workstream
          </button>
        </div>
      </div>
    </div>
  )
}
