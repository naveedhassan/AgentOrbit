import { afterEach, describe, expect, it, vi } from 'vitest'
import { screen, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { TasksPanel, funnel } from './TasksPanel'
import { renderWithQuery, stubApi } from './testutil'
import type { Task } from '../types'

afterEach(() => vi.unstubAllGlobals())

const task = (id: string, status: string, extra = {}): Task =>
  ({ id, workstream_id: 'ws-1', title: `title ${id}`, notes: '', status, created_at: 'x', updated_at: '2026-01-01T00:00:00Z', ...extra }) as Task

const tasks = [
  task('TASK-1', 'in_review', { pr_url: 'https://github.com/o/r/pull/1' }),
  task('TASK-2', 'in_progress'),
  task('TASK-3', 'in_progress'),
  task('TASK-4', 'todo', { depends_on: ['TASK-2'] }),
  task('TASK-5', 'done', { pr_url: 'https://github.com/o/r/pull/5' }),
  task('TASK-6', 'done'),
  task('TASK-7', 'canceled'),
]
const waiting = { approvals: [{ execution_id: 'e1', role: 'worker', kind: 'question', question: 'Which branch?', gated_at: 'x' }], in_review: [] }
const mount = (at = '/workstreams/ws-1/tasks') =>
  renderWithQuery(
    <MemoryRouter initialEntries={[at]}>
      <TasksPanel wsId="ws-1" />
    </MemoryRouter>,
  )

describe('funnel', () => {
  it('computes the five stages from task status and waiting approvals', () => {
    expect(funnel(tasks, 1)).toEqual([
      { label: 'Signals', n: 1 },
      { label: 'Triage', n: 1 },
      { label: 'Build', n: 2 },
      { label: 'Validate', n: 1 },
      { label: 'Deploy', n: 1 },
    ])
  })
})

describe('TasksPanel', () => {
  it('shows the funnel, rows with id and status pill, and the blocked-by note', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/tasks': tasks, 'GET /api/workstreams/ws-1/waiting': waiting })
    mount()
    const fun = await screen.findByLabelText('Task funnel')
    await vi.waitFor(() => expect(within(fun).getByText('Signals').querySelector('b')?.textContent).toBe('1'))
    expect(Array.from(fun.children).map((c) => c.textContent)).toEqual(['1Signals', '1Triage', '2Build', '1Validate', '1Deploy'])
    const rows = await screen.findAllByTestId('task-row')
    expect(rows).toHaveLength(7)
    expect(within(rows[0]).getByText('TASK-1')).toHaveClass('num')
    expect(within(rows[0]).getByText('in review')).toHaveClass('st', 'rv')
    expect(within(rows[1]).getByText('in progress')).toHaveClass('st', 'ip')
    expect(within(rows[3]).getByText('Blocked by TASK-2')).toBeTruthy()
    expect(within(rows[3]).getByText('todo')).toHaveClass('st', 'td')
    expect(within(rows[4]).getByText('done')).toHaveClass('st', 'dn')
    // Waiting items stay reachable from the Tasks tab.
    expect(await screen.findByText('Which branch?')).toBeTruthy()
  })

  it('has a List/Board toggle that reuses the board, and no Insights', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/tasks': tasks, 'GET /api/workstreams/ws-1/waiting': { approvals: [], in_review: [] } })
    mount('/workstreams/ws-1/tasks?view=board')
    expect(await screen.findByRole('group', { name: 'To do' })).toBeTruthy()
    expect(screen.queryByTestId('task-row')).toBeNull()
    expect(screen.getByRole('link', { name: 'Board' })).toHaveAttribute('aria-current', 'true')
    expect(screen.getByRole('link', { name: 'List' }).getAttribute('href')).toBe('/workstreams/ws-1/tasks')
    expect(screen.queryByText('Insights')).toBeNull()
  })

  it('shows an empty state', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/tasks': [], 'GET /api/workstreams/ws-1/waiting': { approvals: [], in_review: [] } })
    mount()
    expect(await screen.findByText('No tasks yet.')).toBeTruthy()
  })
})
