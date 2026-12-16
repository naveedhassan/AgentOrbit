import { afterEach, describe, expect, it, vi } from 'vitest'
import { screen, within } from '@testing-library/react'
import { BoardPanel, sortColumn } from './BoardPanel'
import { renderWithQuery, stubApi } from './testutil'
import type { Task } from '../types'

afterEach(() => vi.unstubAllGlobals())

const task = (id: string, status: string, updated: string, extra = {}): Task =>
  ({ id, workstream_id: 'ws-1', title: `title ${id}`, notes: '', status, created_at: updated, updated_at: updated, ...extra }) as Task

const tasks = [
  task('TASK-1', 'todo', '2026-01-02T00:00:00Z'),
  task('TASK-2', 'todo', '2026-01-01T00:00:00Z', { depends_on: ['TASK-3'] }),
  task('TASK-3', 'in_progress', '2026-01-03T00:00:00Z'),
  task('TASK-4', 'done', '2026-01-01T00:00:00Z'),
  task('TASK-5', 'done', '2026-01-05T00:00:00Z'),
]

describe('BoardPanel', () => {
  it('puts the task waiting longest first in open columns and newest first in done', () => {
    expect(sortColumn(tasks, 'todo').map((t) => t.id)).toEqual(['TASK-2', 'TASK-1'])
    expect(sortColumn(tasks, 'done').map((t) => t.id)).toEqual(['TASK-5', 'TASK-4'])
  })

  it('renders columns by status and marks a task blocked by an unfinished dependency', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/tasks': tasks })
    renderWithQuery(<BoardPanel wsId="ws-1" />)
    const todo = await screen.findByRole('group', { name: 'To do' })
    const ids = (await within(todo).findAllByText(/^TASK-/)).map((e) => e.textContent)
    expect(ids).toEqual(['TASK-2', 'TASK-1'])
    expect(within(todo).getByText('Blocked by TASK-3')).toBeTruthy()
    expect(within(screen.getByRole('group', { name: 'In progress' })).getByText('TASK-3')).toBeTruthy()
    expect(within(screen.getByRole('group', { name: 'Done' })).queryByText(/Blocked/)).toBeNull()
  })

  it('shows an empty state', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/tasks': [] })
    renderWithQuery(<BoardPanel wsId="ws-1" />)
    expect(await screen.findByText('No tasks yet.')).toBeTruthy()
  })
})
