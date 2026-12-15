import { useEffect } from 'react'
import { useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query'
import { api } from './api'
import type { WorkstreamChange } from './types'

export const useWorkstreams = () => useQuery({ queryKey: ['workstreams'], queryFn: api.workstreams })
export const useWorkstream = (id: string) =>
  useQuery({ queryKey: ['workstream', id, 'workstream'], queryFn: () => api.workstream(id) })
export const useTasks = (id: string) =>
  useQuery({ queryKey: ['workstream', id, 'tasks'], queryFn: () => api.tasks(id) })
export const useWaiting = (id: string) =>
  useQuery({ queryKey: ['workstream', id, 'waiting'], queryFn: () => api.waiting(id) })

/** Maps a server change notification to the query keys it makes stale. */
export function invalidateForChange(qc: QueryClient, wsId: string, change: WorkstreamChange) {
  const keys: string[] = [change.kind]
  // Task status drives "waiting" (in_review) and the derived agents/PR views.
  if (change.kind === 'tasks') keys.push('waiting')
  for (const k of keys) qc.invalidateQueries({ queryKey: ['workstream', wsId, k] })
  if (change.kind === 'workstream') qc.invalidateQueries({ queryKey: ['workstreams'] })
}

export type EventSourceFactory = (url: string) => EventSource

/**
 * Subscribes to the workstream SSE stream and invalidates the matching
 * queries. After a dropped connection everything is refetched, since events
 * may have been missed.
 */
export function useWorkstreamEvents(
  id: string,
  makeSource: EventSourceFactory = (u) => new EventSource(u, { withCredentials: true }),
) {
  const qc = useQueryClient()
  useEffect(() => {
    const es = makeSource(`/api/workstreams/${id}/events`)
    let dropped = false
    es.addEventListener('change', (ev) => {
      try {
        invalidateForChange(qc, id, JSON.parse((ev as MessageEvent).data) as WorkstreamChange)
      } catch {
        qc.invalidateQueries({ queryKey: ['workstream', id] })
      }
    })
    es.addEventListener('ready', () => {
      if (dropped) {
        dropped = false
        qc.invalidateQueries({ queryKey: ['workstream', id] })
      }
    })
    es.onerror = () => {
      dropped = true
    }
    return () => es.close()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [id, qc])
}
