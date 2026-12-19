import { Link, useSearchParams } from 'react-router-dom'
import { useTasks, useWaiting } from '../hooks'
import type { Task } from '../types'
import { WaitingList } from '../WaitingList'
import { BoardPanel, blockedBy } from './BoardPanel'
import { statusText, stClass } from './status'

/**
 * Funnel stage counts, computed from task statuses (there is no stage field on tasks):
 *   Signals  = waiting approvals: agent questions and tool gates that need the human
 *   Triage   = tasks in "todo" (queued or blocked, not started)
 *   Build    = tasks "in_progress"
 *   Validate = tasks "in_review" (a PR is open and waiting)
 *   Deploy   = tasks "done" that shipped a PR (merged work)
 * Canceled tasks are in no stage.
 */
export function funnel(tasks: Task[], signals: number) {
  return [
    { label: 'Signals', n: signals },
    { label: 'Triage', n: tasks.filter((t) => t.status === 'todo').length },
    { label: 'Build', n: tasks.filter((t) => t.status === 'in_progress').length },
    { label: 'Validate', n: tasks.filter((t) => t.status === 'in_review').length },
    { label: 'Deploy', n: tasks.filter((t) => t.status === 'done' && !!t.pr_url).length },
  ]
}

/** Dock "Tasks": waiting items, the funnel and the task rows, with a List/Board switch. */
export function TasksPanel({ wsId }: { wsId: string }) {
  const [search] = useSearchParams()
  const tasks = useTasks(wsId)
  const waiting = useWaiting(wsId)
  const board = search.get('view') === 'board'
  const all = tasks.data ?? []
  const stages = funnel(all, waiting.data?.approvals.length ?? 0)
  const hasWaiting = !!waiting.data && (waiting.data.approvals.length > 0 || waiting.data.in_review.length > 0)
  return (
    <div>
      <div className="fun" aria-label="Task funnel">
        {stages.map((s) => (
          <div key={s.label}>
            <b>{s.n}</b>
            {s.label}
          </div>
        ))}
      </div>
      <div className="seg" aria-label="Task view">
        <Link to={`/workstreams/${wsId}/tasks`} aria-current={!board}>
          List
        </Link>
        <Link to={`/workstreams/${wsId}/tasks?view=board`} aria-current={board}>
          Board
        </Link>
      </div>
      {board ? (
        <BoardPanel wsId={wsId} />
      ) : (
        <>
          {tasks.isLoading && <p className="muted">Loading...</p>}
          {!tasks.isLoading && all.length === 0 && <p className="muted">No tasks yet.</p>}
          {all.map((t) => {
            const blocked = t.status === 'todo' ? blockedBy(t, all) : []
            return (
              <div key={t.id} className="row" data-testid="task-row">
                <span>
                  <span className="num">{t.id}</span> {t.title}
                  {t.stage && (
                    <>
                      {' '}
                      <span className="chip" title="Blueprint stage">
                        {t.stage}
                      </span>
                    </>
                  )}
                  {blocked.length > 0 && (
                    <>
                      <br />
                      <span className="num">Blocked by {blocked.join(', ')}</span>
                    </>
                  )}
                  {t.pr_url && (
                    <>
                      {' '}
                      <a href={t.pr_url} target="_blank" rel="noreferrer">
                        PR
                      </a>
                    </>
                  )}
                </span>
                <span className={`st ${stClass(t.status)}`}>{statusText(t.status)}</span>
              </div>
            )
          })}
        </>
      )}
      {hasWaiting && (
        <div className="section-gap" id="waiting-on-you">
          <h2>Waiting on you</h2>
          <WaitingList wsId={wsId} />
        </div>
      )}
    </div>
  )
}
