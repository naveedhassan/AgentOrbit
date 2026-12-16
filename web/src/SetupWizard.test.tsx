import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { SetupWizard } from './SetupWizard'
import { renderWithQuery, stubApi } from './workspace/testutil'

afterEach(() => vi.unstubAllGlobals())

const starters = [
  { id: 'feature-work', title: 'Feature work', description: 'd', goal_prompt: 'Describe it', goal_hints: ['Name the files.'], templates: ['lead'], role_group: 'e', settings: { autonomy: 'medium', worker_cap: 4 } },
  { id: 'research', title: 'Research', description: 'd', goal_prompt: 'Q', goal_hints: ['State the decision.'], templates: ['lead'], role_group: 'r', settings: { autonomy: 'high' } },
]
const next = () => fireEvent.click(screen.getByRole('button', { name: 'Next' }))

describe('SetupWizard', () => {
  it('walks compute, starter, goal and involvement then creates with starter and autonomy', async () => {
    const calls = stubApi({
      'GET /api/starters': starters,
      'POST /api/workstreams': { id: 'ws-9', title: 'T' },
    })
    renderWithQuery(<MemoryRouter><SetupWizard onCancel={() => {}} /></MemoryRouter>)
    expect(screen.getByLabelText(/Local Docker/)).toBeChecked()
    next()
    expect(screen.getByRole('button', { name: 'Next' })).toBeDisabled()
    fireEvent.click(await screen.findByLabelText(/Feature work/))
    next()
    expect(screen.getByTestId('goal-hints').textContent).toContain('Name the files.')
    expect(screen.getByRole('button', { name: 'Next' })).toBeDisabled()
    fireEvent.change(screen.getByLabelText('Title'), { target: { value: 'T' } })
    fireEvent.change(screen.getByLabelText('Goal'), { target: { value: 'ship' } })
    next()
    // Involvement defaults to the starter's autonomy.
    expect(screen.getByLabelText(/Balanced/)).toBeChecked()
    fireEvent.click(screen.getByLabelText(/Hands-off/))
    fireEvent.click(screen.getByRole('button', { name: /Create and chat/ }))
    await vi.waitFor(() => expect(calls.some((c) => c.method === 'POST')).toBe(true))
    expect(calls.find((c) => c.method === 'POST')?.body).toEqual({
      title: 'T', repo_url: '', goal: 'ship', starter: 'feature-work', autonomy: 'high',
    })
  })

  it('goes back and cancels from the first step', () => {
    stubApi({ 'GET /api/starters': starters })
    const onCancel = vi.fn()
    renderWithQuery(<MemoryRouter><SetupWizard onCancel={onCancel} /></MemoryRouter>)
    next()
    fireEvent.click(screen.getByRole('button', { name: 'Back' }))
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(onCancel).toHaveBeenCalled()
  })
})
