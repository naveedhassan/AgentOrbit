import { useTasks } from '../hooks'
import type { Task, TaskStatus } from '../types'

export const BOARD_COLUMNS: { status: TaskStatus; label: string }[] = [
  { status: 'todo', label: 'To do' },
  { status: 'in_progress', label: 'In progress' },
  { status: 'in_review', label: 'In review' },
  { status: 'done', label: 'Done' },
  { status: 'canceled', label: 'Canceled' },
]

/** Open columns list the task that has waited longest (oldest update) first; closed ones newest first. */
export function sortColumn(tasks: Task[], status: TaskStatus): Task[] {
  const open = status !== 'done' && status !== 'canceled'
  return tasks
    .filter((t) => t.status === status)
    .sort((a, b) => {
      const d = Date.parse(a.updated_at) - Date.parse(b.updated_at)
      return open ? d : -d
    })
}

/** Dependencies of t that are not done yet. */
export function blockedBy(t: Task, all: Task[]): string[] {
  return (t.depends_on ?? []).filter((d) => all.find((x) => x.id === d)?.status !== 'done')
}

export function BoardPanel({ wsId }: { wsId: string }) {
  const tasks = useTasks(wsId)
  const all = tasks.data ?? []
  return (
    <section className="card board-card">
      <h2>Board</h2>
      {tasks.isLoading && <p className="muted">Loading...</p>}
      {!tasks.isLoading && all.length === 0 && <p className="muted">No tasks yet.</p>}
      <div className="board">
        {BOARD_COLUMNS.map((col) => {
          const items = sortColumn(all, col.status)
          return (
            <div key={col.status} className="board-col" role="group" aria-label={col.label}>
              <h3>
                {col.label} <span className="muted">{items.length}</span>
              </h3>
              <ul className="plain">
                {items.map((t) => {
                  const blocked = col.status === 'todo' ? blockedBy(t, all) : []
                  return (
                    <li key={t.id} className="board-task">
                      <strong>{t.id}</strong> {t.title}
                      {blocked.length > 0 && (
                        <div>
                          <span className="badge s-paused">Blocked by {blocked.join(', ')}</span>
                        </div>
                      )}
                      {t.pr_url && (
                        <div>
                          <a href={t.pr_url} target="_blank" rel="noreferrer">
                            PR
                          </a>
                        </div>
                      )}
                    </li>
                  )
                })}
              </ul>
            </div>
          )
        })}
      </div>
    </section>
  )
}
