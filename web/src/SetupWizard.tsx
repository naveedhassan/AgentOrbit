import { useEffect, useState } from 'react'
import { useLocation, useNavigate } from 'react-router-dom'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api, ApiError } from './api'
import type { Preflight, WorkstreamSettings } from './types'
import { ConnectorChecklist, preflightKey, usePreflight } from './connectors/ConnectorChecklist'
import { peekWizardDraft, saveWizardDraft, takeWizardDraft } from './connectors/wizardReturn'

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
 *
 * Under the chosen factory a checklist shows whether the user has each connector it needs and
 * whether GitHub can reach the repository (checked on factory pick and when the repository field
 * loses focus); Start is off while it says the workstream can't start. A Connect link saves what
 * was typed and goes to the Connectors page, whose Back link reopens this wizard with it.
 */
export function SetupWizard({ onCancel }: { onCancel: () => void }) {
  const nav = useNavigate()
  const { pathname } = useLocation()
  const qc = useQueryClient()
  const factories = useQuery({ queryKey: ['factories'], queryFn: api.factories })
  // A draft saved by a Connect link fills the wizard reopened from the Connectors page.
  const [draft] = useState(peekWizardDraft)
  useEffect(() => {
    takeWizardDraft()
  }, [])
  const [compute, setCompute] = useState(COMPUTE_OPTIONS[0].id)
  const [factoryName, setFactoryName] = useState(draft?.factory ?? '')
  const [title, setTitle] = useState(draft?.title ?? '')
  const [repo, setRepo] = useState(draft?.repo ?? '')
  // The repository as last checked: updated when the field loses focus.
  const [checkedRepo, setCheckedRepo] = useState(draft?.repo ?? '')
  const [goal, setGoal] = useState(draft?.goal ?? '')
  const [autonomy, setAutonomy] = useState<Autonomy | ''>((draft?.autonomy as Autonomy | '') ?? '')
  // A create refused with 409 shows the check even when no factory was picked (the default one).
  const [refused, setRefused] = useState(false)
  const factory = factories.data?.find((f) => f.name === factoryName)
  const effective: Autonomy = autonomy || factory?.settings.autonomy || 'low'
  const checking = factoryName !== '' || refused
  const pre = usePreflight(factoryName, checkedRepo, checking)
  const blocked = checking && pre.data !== undefined && !pre.data.can_start

  const leaveForConnectors = () => {
    saveWizardDraft({ factory: factoryName, title, goal, repo, autonomy, from: pathname })
    onCancel()
  }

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
    onError: (e) => {
      // 409: the server's check failed (it changed since, or was never run). Show it.
      if (e instanceof ApiError && e.status === 409 && e.data) {
        qc.setQueryData(preflightKey(factoryName, repo), e.data as Preflight)
        setCheckedRepo(repo)
        setRefused(true)
      }
    },
  })
  const refusedByCheck = create.error instanceof ApiError && create.error.status === 409 && create.error.data !== undefined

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
        <ConnectorChecklist factory={factoryName} repo={checkedRepo} enabled={checking} onLeave={leaveForConnectors} />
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
            <input
              value={repo}
              onChange={(e) => setRepo(e.target.value)}
              onBlur={() => setCheckedRepo(repo)}
              placeholder="https://github.com/org/repo (optional)"
            />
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
        {create.isError && !refusedByCheck && <p className="error">{(create.error as Error).message}</p>}
        {refusedByCheck && blocked && <p className="error">This workstream can&apos;t start yet: see Connectors above.</p>}
        <div className="foot">
          <button type="button" className="btn g" onClick={onCancel}>
            Cancel
          </button>
          <button
            type="button"
            className="btn"
            disabled={create.isPending || !title.trim() || blocked}
            title={blocked ? 'Connect the servers marked ✗ first' : undefined}
            onClick={() => create.mutate()}
          >
            Start workstream
          </button>
        </div>
      </div>
    </div>
  )
}
