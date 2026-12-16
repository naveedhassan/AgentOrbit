import { useState } from 'react'
import { useNavigate } from 'react-router-dom'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from './api'
import type { WorkstreamSettings } from './types'

type Autonomy = WorkstreamSettings['autonomy']

export const STEPS = ['Compute', 'Starter', 'Goal', 'Involvement'] as const

// Compute options are shaped as hosts so remote hosts can be listed later.
export const COMPUTE_OPTIONS = [{ id: 'local', label: 'Local Docker', description: 'Agents run in containers on this machine.' }]

// Involvement maps to the autonomy setting.
export const INVOLVEMENT: { autonomy: Autonomy; label: string; hint: string }[] = [
  { autonomy: 'low', label: 'Hands-on', hint: 'You approve merges and automations; agents ask you questions.' },
  { autonomy: 'medium', label: 'Balanced', hint: 'The lead answers routine questions; you decide the rest.' },
  { autonomy: 'high', label: 'Hands-off', hint: 'The lead decides most things; small approved green PRs can auto-merge.' },
]

/**
 * Creation wizard: compute, starter, goal (with prompt hints), involvement.
 * Finishing creates the workstream and opens its chat, where the goal is
 * confirmed with the lead (there is no draft state).
 */
export function SetupWizard({ onCancel }: { onCancel: () => void }) {
  const nav = useNavigate()
  const qc = useQueryClient()
  const starters = useQuery({ queryKey: ['starters'], queryFn: api.starters })
  const [step, setStep] = useState(0)
  const [compute, setCompute] = useState(COMPUTE_OPTIONS[0].id)
  const [starterId, setStarterId] = useState('')
  const [title, setTitle] = useState('')
  const [repo, setRepo] = useState('')
  const [goal, setGoal] = useState('')
  const [autonomy, setAutonomy] = useState<Autonomy | ''>('')
  const starter = starters.data?.find((s) => s.id === starterId)
  const effective: Autonomy = autonomy || starter?.settings.autonomy || 'low'

  const create = useMutation({
    mutationFn: () => api.createWorkstream({ title, repo_url: repo, goal, starter: starterId || undefined, autonomy: effective }),
    onSuccess: (ws) => {
      qc.invalidateQueries({ queryKey: ['workstreams'] })
      nav(`/workstreams/${ws.id}`)
    },
  })
  const canNext = step === 0 ? !!compute : step === 1 ? !!starterId : step === 2 ? !!title.trim() : true

  return (
    <div className="wizard">
      <ol className="muted" aria-label="Steps">
        {STEPS.map((s, i) => (
          <li key={s} aria-current={i === step ? 'step' : undefined} style={{ display: 'inline', marginRight: 12, fontWeight: i === step ? 600 : 400 }}>
            {i + 1}. {s}
          </li>
        ))}
      </ol>
      {step === 0 && (
        <fieldset>
          <legend>Compute</legend>
          {COMPUTE_OPTIONS.map((c) => (
            <label key={c.id}>
              <input type="radio" name="compute" checked={compute === c.id} onChange={() => setCompute(c.id)} /> {c.label}
              <span className="muted"> {c.description}</span>
            </label>
          ))}
        </fieldset>
      )}
      {step === 1 && (
        <fieldset>
          <legend>Starter</legend>
          {starters.isLoading && <p className="muted">Loading...</p>}
          {starters.isError && <p className="error">Could not load starters.</p>}
          {starters.data?.map((s) => (
            <label key={s.id}>
              <input type="radio" name="starter" checked={starterId === s.id} onChange={() => setStarterId(s.id)} /> {s.title}
              <span className="muted"> {s.description}</span>
            </label>
          ))}
        </fieldset>
      )}
      {step === 2 && (
        <div>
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
            <textarea value={goal} onChange={(e) => setGoal(e.target.value)} rows={4} placeholder={starter?.goal_prompt} />
          </label>
          {starter && (
            <ul className="muted" data-testid="goal-hints">
              {starter.goal_hints.map((h) => (
                <li key={h}>{h}</li>
              ))}
            </ul>
          )}
        </div>
      )}
      {step === 3 && (
        <fieldset>
          <legend>How involved do you want to be?</legend>
          {INVOLVEMENT.map((o) => (
            <label key={o.autonomy}>
              <input type="radio" name="involvement" checked={effective === o.autonomy} onChange={() => setAutonomy(o.autonomy)} /> {o.label}
              <span className="muted"> {o.hint}</span>
            </label>
          ))}
          <p className="muted">After creating, you will chat with the lead to confirm the goal.</p>
        </fieldset>
      )}
      <p>
        <button type="button" className="btn" onClick={step === 0 ? onCancel : () => setStep(step - 1)}>
          {step === 0 ? 'Cancel' : 'Back'}
        </button>{' '}
        {step < STEPS.length - 1 ? (
          <button type="button" className="btn" disabled={!canNext} onClick={() => setStep(step + 1)}>
            Next
          </button>
        ) : (
          <button type="button" className="btn" disabled={create.isPending || !title.trim()} onClick={() => create.mutate()}>
            Create and chat with the lead
          </button>
        )}
      </p>
      {create.isError && <p className="error">{(create.error as Error).message}</p>}
    </div>
  )
}
