import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen } from '@testing-library/react'
import { UsageCard } from './UsageCard'
import { renderWithQuery, stubApi } from './testutil'

afterEach(() => vi.unstubAllGlobals())

const t = (p: number, c: number, usd: number | null) => ({ prompt_tokens: p, completion_tokens: c, requests: 1, usd })
const usage = (over = {}) => ({
  executions: [{ execution_id: 'e1', role: 'lead', prompt_tokens: 1000, completion_tokens: 10, requests: 1, estimated: true, usd: 0.5 }],
  roles: { lead: t(1000, 10, 0.5), worker: t(2000, 20, 1) },
  total: t(3000, 30, 1.5),
  price_model: 'm1', priced: true, budget_usd: 0, over_budget: false, ...over,
})
const settings = { autonomy: 'low' as const, worker_cap: 3, price_model: 'm1', prices: { m1: { in: 3, out: 15 } }, budget_usd: 10 }

describe('UsageCard', () => {
  it('shows per-role and total tokens with computed USD', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/usage': usage() })
    renderWithQuery(<UsageCard wsId="ws-1" settings={settings} />)
    expect(await screen.findByText('$1.5000')).toBeTruthy()
    expect(screen.getByText('lead')).toBeTruthy()
    expect(screen.getByText('worker')).toBeTruthy()
    expect(screen.getByText('3,000')).toBeTruthy()
    expect(screen.getByText('Some counts are estimated.')).toBeTruthy()
  })

  it('notes when an agent was priced with the default because its model has no price', async () => {
    stubApi({
      'GET /api/workstreams/ws-1/usage': usage({
        executions: [
          { execution_id: 'e1', role: 'worker', model: 'cheap', prompt_tokens: 1, completion_tokens: 1, requests: 1, estimated: false, usd: 0.1 },
          { execution_id: 'e2', role: 'worker', model: 'unlisted', price_assumed: true, prompt_tokens: 1, completion_tokens: 1, requests: 1, estimated: false, usd: 1 },
        ],
      }),
    })
    renderWithQuery(<UsageCard wsId="ws-1" settings={settings} />)
    expect(await screen.findByTestId('price-assumed')).toBeTruthy()
  })

  it('says unpriced and warns when over budget', async () => {
    stubApi({
      'GET /api/workstreams/ws-1/usage': usage({
        priced: false, over_budget: true, roles: { lead: t(5, 5, null) }, total: t(5, 5, null), executions: [],
      }),
    })
    renderWithQuery(<UsageCard wsId="ws-1" />)
    expect((await screen.findAllByText('unpriced')).length).toBe(2)
    expect(screen.getByText(/Budget reached/)).toBeTruthy()
    expect(screen.getByText(/Set a price model/)).toBeTruthy()
  })

  it('saves the price table and budget in one patch, keeping other models', async () => {
    const calls = stubApi({
      'GET /api/workstreams/ws-1/usage': usage(),
      'PATCH /api/workstreams/ws-1': { id: 'ws-1' },
    })
    const s = { ...settings, prices: { m1: { in: 3, out: 15 }, old: { in: 1, out: 2 } } }
    renderWithQuery(<UsageCard wsId="ws-1" settings={s} />)
    const budget = (await screen.findByLabelText('Budget (USD, 0 for none)')) as HTMLInputElement
    await vi.waitFor(() => expect(budget.value).toBe('10'))
    fireEvent.change(screen.getByLabelText('USD per 1M input'), { target: { value: '4' } })
    fireEvent.change(budget, { target: { value: '25' } })
    fireEvent.click(screen.getByRole('button', { name: 'Save pricing' }))
    await vi.waitFor(() => expect(calls.some((c) => c.method === 'PATCH')).toBe(true))
    expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({
      settings: {
        price_model: 'm1', budget_usd: 25,
        prices: { m1: { in: 4, out: 15 }, old: { in: 1, out: 2 } },
      },
    })
  })
})
