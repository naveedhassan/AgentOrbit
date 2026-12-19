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
 * Published factories are option cards; below them: where it runs, repository and advanced
 * (autonomy). Deviation from the mockup: a Name input and a Goal box are added because the
 * create API needs a title and the lead starts from the goal. There is no model picker: models
 * come from the factory's workers. The goal prompt and hints come from the factory's
 * x-agentorbit block. With no factory chosen the server uses its default factory.
 * Finishing creates the workstream and opens its chat (there is no draft state).
 */
export function SetupWizard({ onCancel }: { onCancel: () => void }) {
  const nav = useNavigate()
  const qc = useQueryClient()
  const factories = useQuery({ queryKey: ['factories'], queryFn: api.factories })
  const [compute, setCompute] = useState(COMPUTE_OPTIONS[0].id)
  const [factoryName, setFactoryName] = useState('')
  const [title, setTitle] = useState('')
  const [repo, setRepo] = useState('')
  const [goal, setGoal] = useState('')
  const [autonomy, setAutonomy] = useState<Autonomy | ''>('')
  const factory = factories.data?.find((f) => f.name === factoryName)
  const effective: Autonomy = autonomy || factory?.settings.autonomy || 'low'

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onCancel()
    }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [onCancel])

  const create = useMutation({
    mutationFn: () => api.createWorkstream({ title, repo_url: repo, goal, factory: factoryName || undefined, autonomy: effective }),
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
          Start from a <u>factory</u>
        </h3>
        {factories.isLoading && <p className="muted">Loading...</p>}
        {factories.isError && <p className="error">Could not load factories.</p>}
        <div className="opts" role="radiogroup" aria-label="Factory">
          {factories.data?.map((f) => (
            <button
              key={f.id}
              type="button"
              role="radio"
              aria-checked={factoryName === f.name}
              className={factoryName === f.name ? 'opt sel' : 'opt'}
              onClick={() => setFactoryName(f.name)}
            >
              <b>{f.title}</b>
              <span>{f.description}</span>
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
            <textarea value={goal} onChange={(e) => setGoal(e.target.value)} rows={3} placeholder={factory?.goal_prompt} />
          </label>
          {factory && (
            <ul className="muted" data-testid="goal-hints">
              {factory.goal_hints.map((h) => (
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
            {INVOLVEMENT.find((o) => o.autonomy === effective)?.hint} Models follow the factory's workers.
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
