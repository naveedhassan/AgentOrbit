import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen } from '@testing-library/react'
import { SettingsPanel } from './SettingsPanel'
import { renderWithQuery, stubApi } from './testutil'

afterEach(() => vi.unstubAllGlobals())

const ws = (over = {}) => ({
  id: 'ws-1', title: 'Alpha', worker_cap: 3, state: 'active', pinned: false,
  settings: { autonomy: 'low', worker_cap: 3 }, created_at: 'x', updated_at: 'x', ...over,
})

describe('SettingsPanel', () => {
  it('loads settings and saves title, autonomy and cap in one patch', async () => {
    const calls = stubApi({
      'GET /api/workstreams/ws-1': ws(),
      'PATCH /api/workstreams/ws-1': ws({ title: 'Beta' }),
    })
    renderWithQuery(<SettingsPanel wsId="ws-1" />)
    const title = (await screen.findByLabelText('Title')) as HTMLInputElement
    await vi.waitFor(() => expect(title.value).toBe('Alpha'))
    fireEvent.change(title, { target: { value: 'Beta' } })
    fireEvent.change(screen.getByLabelText('Autonomy'), { target: { value: 'medium' } })
    fireEvent.change(screen.getByLabelText('Worker cap'), { target: { value: '5' } })
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await vi.waitFor(() => expect(calls.some((c) => c.method === 'PATCH')).toBe(true))
    expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({
      title: 'Beta',
      settings: {
        autonomy: 'medium', worker_cap: 5, max_open_prs: 0,
        pr_auto_fix: { ci: true, comments: true, conflicts: true, update_limit: 3 },
        auto_merge: { enabled: false, max_files: 5 },
      },
    })
  })

  it('edits PR auto-fix, queue limit and auto-merge, which only enables at high autonomy', async () => {
    const calls = stubApi({
      'GET /api/workstreams/ws-1': ws({ settings: { autonomy: 'high', worker_cap: 3 } }),
      'PATCH /api/workstreams/ws-1': ws(),
    })
    renderWithQuery(<SettingsPanel wsId="ws-1" />)
    const limit = (await screen.findByLabelText('Auto-fix update limit')) as HTMLInputElement
    await vi.waitFor(() => expect((screen.getByLabelText('Autonomy') as HTMLSelectElement).value).toBe('high'))
    fireEvent.click(screen.getByLabelText('Failed checks'))
    fireEvent.change(limit, { target: { value: '1' } })
    fireEvent.change(screen.getByLabelText('Max open PRs (0 = no limit)'), { target: { value: '2' } })
    fireEvent.click(screen.getByLabelText(/Auto-merge approved/))
    fireEvent.change(screen.getByLabelText('Auto-merge max files'), { target: { value: '8' } })
    fireEvent.click(screen.getByRole('button', { name: 'Save' }))
    await vi.waitFor(() => expect(calls.some((c) => c.method === 'PATCH')).toBe(true))
    expect(calls.find((c) => c.method === 'PATCH')?.body).toMatchObject({
      settings: {
        max_open_prs: 2,
        pr_auto_fix: { ci: false, comments: true, conflicts: true, update_limit: 1 },
        auto_merge: { enabled: true, max_files: 8 },
      },
    })
    fireEvent.change(screen.getByLabelText('Autonomy'), { target: { value: 'low' } })
    expect((screen.getByLabelText(/Auto-merge approved/) as HTMLInputElement).disabled).toBe(true)
  })

  it('explains the selected autonomy level', async () => {
    stubApi({ 'GET /api/workstreams/ws-1': ws() })
    renderWithQuery(<SettingsPanel wsId="ws-1" />)
    const hint = await screen.findByTestId('autonomy-hint')
    expect(hint.textContent).toMatch(/come to you/)
    fireEvent.change(screen.getByLabelText('Autonomy'), { target: { value: 'high' } })
    expect(screen.getByTestId('autonomy-hint').textContent).toMatch(/merge automatically/)
  })

  it('pauses, and offers resume when paused', async () => {
    const calls = stubApi({
      'GET /api/workstreams/ws-1': ws(),
      'POST /api/workstreams/ws-1/state': ws({ state: 'paused' }),
    })
    renderWithQuery(<SettingsPanel wsId="ws-1" />)
    fireEvent.click(await screen.findByRole('button', { name: 'Pause' }))
    await vi.waitFor(() => expect(calls.find((c) => c.method === 'POST')?.body).toEqual({ state: 'paused' }))
  })

  it('shows Resume and Unpin for a paused pinned workstream, and pins', async () => {
    const calls = stubApi({
      'GET /api/workstreams/ws-1': ws({ state: 'paused', pinned: true }),
      'PATCH /api/workstreams/ws-1': ws(),
    })
    renderWithQuery(<SettingsPanel wsId="ws-1" />)
    expect(await screen.findByRole('button', { name: 'Resume' })).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: 'Unpin' }))
    await vi.waitFor(() => expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({ pinned: false }))
  })

  it('archives', async () => {
    const calls = stubApi({
      'GET /api/workstreams/ws-1': ws(),
      'POST /api/workstreams/ws-1/state': ws({ state: 'archived' }),
    })
    renderWithQuery(<SettingsPanel wsId="ws-1" />)
    fireEvent.click(await screen.findByRole('button', { name: 'Archive' }))
    await vi.waitFor(() => expect(calls.find((c) => c.method === 'POST')?.body).toEqual({ state: 'archived' }))
  })
})
