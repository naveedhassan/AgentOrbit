import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen, waitFor } from '@testing-library/react'
import { AutomationsPanel } from './AutomationsPanel'
import { renderWithQuery, stubApi } from './testutil'

afterEach(() => vi.unstubAllGlobals())

const A = '/api/workstreams/ws-1/automations'
const auto = (over = {}) => ({
  id: 'a1', workstream_id: 'ws-1', name: 'standup', trigger_type: 'cron', cron_expr: '0 9 * * 1-5', tz: 'UTC',
  filter: {}, target: 'lead', message_template: 'status?', enabled: true, approved: true, last_fired_at: '', ...over,
})
const preview = `${A}/preview?cron_expr=${encodeURIComponent('0 9 * * 1-5')}&tz=UTC&n=3`

describe('AutomationsPanel', () => {
  it('lists automations, flags the unapproved and approves', async () => {
    const calls = stubApi({
      [`GET ${A}`]: [auto(), auto({ id: 'a2', name: 'proposed', approved: false })],
      [`POST ${A}/a2/approve`]: auto({ id: 'a2' }),
      [`GET ${preview}`]: { next: ['2030-01-01T09:00:00Z'] },
    })
    renderWithQuery(<AutomationsPanel wsId="ws-1" />)
    expect((await screen.findAllByTestId('automation')).length).toBe(2)
    // Rows show name, schedule and status; actions open from the row.
    expect(screen.getByText('needs approval')).toBeTruthy()
    expect(screen.getByText('active')).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: /standup/ }))
    fireEvent.click(screen.getByRole('button', { name: /proposed/ }))
    const test = screen.getAllByText('Test fire')
    expect((test[1] as HTMLButtonElement).disabled).toBe(true)
    fireEvent.click(screen.getByText('Approve'))
    await waitFor(() => expect(calls.some((c) => c.method === 'POST' && c.url.endsWith('/a2/approve'))).toBe(true))
  })

  it('test-fires an approved automation', async () => {
    const calls = stubApi({
      [`GET ${A}`]: [auto()],
      [`POST ${A}/a1/test-fire`]: { fired: 'a1' },
      [`GET ${preview}`]: { next: [] },
    })
    renderWithQuery(<AutomationsPanel wsId="ws-1" />)
    await screen.findByTestId('automation')
    fireEvent.click(screen.getByRole('button', { name: /standup/ }))
    fireEvent.click(screen.getByText('Test fire'))
    expect(await screen.findByText('Sent to the lead')).toBeTruthy()
    expect(calls.some((c) => c.url.endsWith('/a1/test-fire'))).toBe(true)
  })

  it('previews the cron schedule and creates an automation', async () => {
    const calls = stubApi({
      [`GET ${A}`]: [],
      [`GET ${preview}`]: { next: ['2030-01-01T09:00:00Z', '2030-01-02T09:00:00Z', '2030-01-03T09:00:00Z'] },
      [`POST ${A}`]: auto(),
    })
    renderWithQuery(<AutomationsPanel wsId="ws-1" />)
    expect((await screen.findByTestId('cron-preview')).textContent).toContain('Next:')
    fireEvent.change(screen.getByLabelText(/Name/), { target: { value: 'standup' } })
    fireEvent.change(screen.getByLabelText(/Message to the lead/), { target: { value: 'status?' } })
    fireEvent.click(screen.getByText('Create'))
    await waitFor(() => expect(calls.some((c) => c.method === 'POST' && c.url === A)).toBe(true))
    const body = calls.find((c) => c.method === 'POST' && c.url === A)!.body as Record<string, unknown>
    expect(body).toMatchObject({ name: 'standup', trigger_type: 'cron', cron_expr: '0 9 * * 1-5', tz: 'UTC' })
  })

  it('shows a webhook secret once when it is rotated', async () => {
    stubApi({
      [`GET ${A}`]: [auto({ id: 'w1', name: 'deploys', trigger_type: 'webhook', cron_expr: '', filter: { source: 'deploys' }, webhook_secret_set: true })],
      [`POST ${A}/w1/secret`]: auto({ id: 'w1', trigger_type: 'webhook', webhook_secret: 'abc123secret', webhook_secret_set: true }),
      [`GET ${preview}`]: { next: [] },
    })
    renderWithQuery(<AutomationsPanel wsId="ws-1" />)
    await screen.findByTestId('automation')
    fireEvent.click(screen.getByRole('button', { name: /deploys/ }))
    expect(screen.queryByTestId('webhook-secret')).toBeNull()
    fireEvent.click(screen.getByText('Rotate secret'))
    expect((await screen.findByTestId('webhook-secret')).textContent).toContain('abc123secret')
    fireEvent.click(screen.getByText('Done'))
    expect(screen.queryByTestId('webhook-secret')).toBeNull()
  })

  it('shows last and next run on the row', async () => {
    const soon = new Date(Date.now() + 48 * 60_000).toISOString()
    stubApi({
      [`GET ${A}`]: [auto({ last_fired_at: new Date(Date.now() - 12 * 60_000).toISOString() })],
      [`GET ${preview}`]: { next: [soon] },
    })
    renderWithQuery(<AutomationsPanel wsId="ws-1" />)
    expect((await screen.findByRole('button', { name: /standup/ })).textContent).toMatch(/last run 12m ago/)
    expect(await screen.findByText(/next in 4\dm/)).toBeTruthy()
  })

  it('shows the server message for an invalid cron', async () => {
    stubApi({ [`GET ${A}`]: [] })
    renderWithQuery(<AutomationsPanel wsId="ws-1" />)
    expect((await screen.findByTestId('cron-error')).textContent).toBeTruthy()
  })
})
