import { useEffect } from 'react'
import { useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query'
import { api, ApiError } from './api'
import type { WorkstreamChange } from './types'

/** Who is signed in. Admin-only links and tabs show only when is_admin; an error counts as not admin. */
export const useMe = () =>
  useQuery({
    queryKey: ['me'],
    queryFn: api.me,
    staleTime: 5 * 60_000,
    // A 4xx (signed out) won't change by retrying.
    retry: (n, e) => !(e instanceof ApiError && e.status < 500) && n < 2,
  })
export const useWorkstreams = () => useQuery({ queryKey: ['workstreams'], queryFn: api.workstreams })
export const useWorkstream = (id: string) =>
  useQuery({ queryKey: ['workstream', id, 'workstream'], queryFn: () => api.workstream(id) })
export const useTasks = (id: string) =>
  useQuery({ queryKey: ['workstream', id, 'tasks'], queryFn: () => api.tasks(id) })
/** Newest-first activity rows (the server order); panels reverse as needed. */
export const useAgents = (id: string) =>
  useQuery({ queryKey: ['workstream', id, 'agents'], queryFn: () => api.agents(id) })
export const useActivity = (id: string) =>
  useQuery({ queryKey: ['workstream', id, 'activity'], queryFn: () => api.activity(id) })
export const usePRs = (id: string) =>
  useQuery({ queryKey: ['workstream', id, 'prs'], queryFn: () => api.prs(id) })
export const usePR = (id: string, n: number) =>
  useQuery({ queryKey: ['workstream', id, 'prs', n], queryFn: () => api.pr(id, n) })
export const useNotifications = (id: string) =>
  useQuery({ queryKey: ['workstream', id, 'notifications'], queryFn: () => api.notifications(id) })
export const useAutomations = (id: string) =>
  useQuery({ queryKey: ['workstream', id, 'automations'], queryFn: () => api.automations(id) })
export const useWaiting = (id: string) =>
  useQuery({ queryKey: ['workstream', id, 'waiting'], queryFn: () => api.waiting(id) })

export interface Draft {
  id: string
  text: string
}

/** The lead's message while it is still being written (not stored; the feed gets it when it ends). */
export const useDraft = (id: string) =>
  useQuery<Draft | null>({
    queryKey: ['workstream', id, 'draft'],
    queryFn: () => null,
    enabled: false,
    initialData: null,
    staleTime: Infinity,
  })

/** Maps a server change notification to the query keys it makes stale. */
export function invalidateForChange(qc: QueryClient, wsId: string, change: WorkstreamChange) {
  if (change.kind === 'draft') {
    // Kept in the cache, not refetched: the server only pushes it.
    qc.setQueryData<Draft | null>(['workstream', wsId, 'draft'], change.text ? { id: change.id ?? '', text: change.text } : null)
    return
  }
  const keys: string[] = [change.kind]
  // kind "activity" maps to the ['workstream', id, 'activity'] key directly.
  // Task status drives "waiting" (in_review) and the derived agents/PR views.
  if (change.kind === 'tasks') keys.push('waiting')
  // Token usage moves with agent turns, which always write activity rows.
  if (change.kind === 'activity') keys.push('usage')
  // An execution's state change (a lead turn ending) arrives as "waiting"; the agent list carries the state.
  if (change.kind === 'waiting') keys.push('agents')
  // File content views are keyed 'file', next to the 'files' listing.
  if (change.kind === 'files') keys.push('file')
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
        qc.setQueryData(['workstream', id, 'draft'], null) // a draft sent while away is gone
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
