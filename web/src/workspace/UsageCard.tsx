import { useEffect, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from '../api'
import type { UsageTotals, WorkstreamSettings } from '../types'

const usd = (v: number | null) => (v === null ? 'unpriced' : `$${v.toFixed(4)}`)
const n = (v: number) => Math.round(v).toLocaleString('en-US')

function Totals({ label, t }: { label: string; t: UsageTotals }) {
  return (
    <tr>
      <td>{label}</td>
      <td>{n(t.prompt_tokens)}</td>
      <td>{n(t.completion_tokens)}</td>
      <td>{usd(t.usd)}</td>
    </tr>
  )
}

/** Token and cost roll-up with the price table and budget for one workstream. */
export function UsageCard({ wsId, settings }: { wsId: string; settings?: WorkstreamSettings }) {
  const qc = useQueryClient()
  const { data: u } = useQuery({ queryKey: ['workstream', wsId, 'usage'], queryFn: () => api.usage(wsId) })
  const [model, setModel] = useState('')
  const [inP, setInP] = useState('')
  const [outP, setOutP] = useState('')
  const [budget, setBudget] = useState('')
  useEffect(() => {
    const m = settings?.price_model ?? ''
    setModel(m)
    setInP(String(settings?.prices?.[m]?.in ?? ''))
    setOutP(String(settings?.prices?.[m]?.out ?? ''))
    setBudget(settings?.budget_usd ? String(settings.budget_usd) : '')
  }, [settings])
  const save = useMutation({
    mutationFn: () => {
      const name = model.trim()
      const prices = { ...(settings?.prices ?? {}) }
      if (name) prices[name] = { in: Number(inP) || 0, out: Number(outP) || 0 }
      return api.patchWorkstream(wsId, {
        settings: { price_model: name, prices, budget_usd: Number(budget) || 0 },
      })
    },
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['workstream', wsId] })
    },
  })
  const valid = [inP, outP, budget].every((v) => v === '' || Number(v) >= 0)
  return (
    <div className="usage-card">
      <h3>Usage</h3>
      {!u ? (
        <p className="muted">Loading...</p>
      ) : (
        <>
          <table>
            <thead>
              <tr>
                <th>Role</th>
                <th>Prompt</th>
                <th>Completion</th>
                <th>USD</th>
              </tr>
            </thead>
            <tbody>
              {Object.entries(u.roles).map(([role, t]) => (
                <Totals key={role} label={role} t={t} />
              ))}
              <Totals label="Total" t={u.total} />
            </tbody>
          </table>
          {!u.priced && <p className="muted">Set a price model below to see USD.</p>}
          {u.over_budget && <p className="error">Budget reached: new workers are blocked.</p>}
          {u.executions.some((e) => e.price_assumed) && (
            <p className="muted" data-testid="price-assumed">
              Some agents run a model with no price of its own; the default price was used for them.
            </p>
          )}
          {u.executions.some((e) => e.estimated) && <p className="muted">Some counts are estimated.</p>}
        </>
      )}
      <form
        onSubmit={(e) => {
          e.preventDefault()
          save.mutate()
        }}
      >
        <label>
          Model (its price is also the default for models with none)
          <input value={model} onChange={(e) => setModel(e.target.value)} />
        </label>
        <label>
          USD per 1M input
          <input type="number" min={0} step="any" value={inP} onChange={(e) => setInP(e.target.value)} />
        </label>
        <label>
          USD per 1M output
          <input type="number" min={0} step="any" value={outP} onChange={(e) => setOutP(e.target.value)} />
        </label>
        <label>
          Budget (USD, 0 for none)
          <input type="number" min={0} step="any" value={budget} onChange={(e) => setBudget(e.target.value)} />
        </label>
        <button className="btn" disabled={save.isPending || !valid}>
          Save pricing
        </button>
      </form>
      {save.isError && <p className="error">{(save.error as Error).message}</p>}
    </div>
  )
}
