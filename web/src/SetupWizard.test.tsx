import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { SetupWizard } from './SetupWizard'
import { renderWithQuery, stubApi } from './workspace/testutil'

afterEach(() => vi.unstubAllGlobals())

const starters = [
  { id: 'feature-work', title: 'Feature work', description: 'Build features.', goal_prompt: 'Describe it', goal_hints: ['Name the files.'], templates: ['lead'], role_group: 'e', settings: { autonomy: 'medium', worker_cap: 4 } },
  { id: 'research', title: 'Research', description: 'Answer questions.', goal_prompt: 'Q', goal_hints: ['State the decision.'], templates: ['lead'], role_group: 'r', settings: { autonomy: 'high' } },
]
const mount = (onCancel = () => {}) => renderWithQuery(<MemoryRouter><SetupWizard onCancel={onCancel} /></MemoryRouter>)

describe('SetupWizard (create modal)', () => {
  it('is a dialog with the starter heading, option cards and the three field blocks', async () => {
    stubApi({ 'GET /api/starters': starters })
    mount()
    const dialog = screen.getByRole('dialog')
    expect(dialog).toHaveClass('modal')
    expect(screen.getByRole('heading', { name: 'Start with a starter' }).querySelector('u')?.textContent).toBe('starter')
    const cards = await screen.findAllByRole('radio', { name: /Feature work|Research/ })
    expect(cards).toHaveLength(2)
    expect(cards[0]).toHaveClass('opt')
    expect(cards[0].textContent).toContain('Build features.')
    expect(screen.getByLabelText(/Where it runs/)).toBeTruthy()
    expect(screen.getByLabelText('Repository')).toBeTruthy()
    expect(screen.getByText(/Advanced · models and autonomy/)).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Start workstream' })).toBeDisabled()
  })

  it('creates with starter, title, goal, repo and chosen autonomy, in one screen', async () => {
    const calls = stubApi({
      'GET /api/starters': starters,
      'POST /api/workstreams': { id: 'ws-9', title: 'T' },
    })
    mount()
    fireEvent.click(await screen.findByRole('radio', { name: /Feature work/ }))
    expect(screen.getByRole('radio', { name: /Feature work/ })).toHaveClass('sel')
    expect(screen.getByTestId('goal-hints').textContent).toContain('Name the files.')
    // Autonomy defaults to the starter's.
    expect(screen.getByLabelText('Medium')).toBeChecked()
    fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'T' } })
    fireEvent.change(screen.getByLabelText('Goal'), { target: { value: 'ship' } })
    fireEvent.change(screen.getByLabelText('Repository'), { target: { value: 'https://github.com/o/r' } })
    fireEvent.click(screen.getByLabelText('High'))
    fireEvent.click(screen.getByRole('button', { name: 'Start workstream' }))
    await vi.waitFor(() => expect(calls.some((c) => c.method === 'POST')).toBe(true))
    expect(calls.find((c) => c.method === 'POST')?.body).toEqual({
      title: 'T', repo_url: 'https://github.com/o/r', goal: 'ship', starter: 'feature-work', autonomy: 'high',
    })
  })

  it('closes with Cancel, Escape and a backdrop click, but not on a click inside', async () => {
    stubApi({ 'GET /api/starters': starters })
    const onCancel = vi.fn()
    mount(onCancel)
    fireEvent.mouseDown(screen.getByRole('dialog'))
    expect(onCancel).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(onCancel).toHaveBeenCalledTimes(1)
    fireEvent.keyDown(document, { key: 'Escape' })
    expect(onCancel).toHaveBeenCalledTimes(2)
    fireEvent.mouseDown(screen.getByTestId('modal-backdrop'))
    expect(onCancel).toHaveBeenCalledTimes(3)
  })

  it('shows the create error', async () => {
    stubApi({ 'GET /api/starters': starters })
    mount()
    fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'T' } })
    fireEvent.click(screen.getByRole('button', { name: 'Start workstream' }))
    expect(await screen.findByText('not found')).toBeTruthy()
  })
})
