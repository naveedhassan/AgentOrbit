import { vi } from 'vitest'
import { render } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { ReactElement } from 'react'

// The server wraps every success body as {ok, data}.
export const reply = (data: unknown, status = 200) =>
  new Response(JSON.stringify(status < 400 ? { ok: true, data } : { ok: false, error: data }), { status })

export type Call = { url: string; method: string; body?: unknown; headers?: Record<string, string> }

/** Stubs fetch with `routes` keyed by "METHOD url"; returns the recorded calls. */
export function stubApi(routes: Record<string, unknown | ((body: unknown) => unknown)>) {
  const calls: Call[] = []
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init?: RequestInit) => {
      const method = init?.method ?? 'GET'
      // JSON bodies are parsed; anything else (text, FormData) is kept as is.
      let body: unknown = init?.body
      if (typeof init?.body === 'string') {
        try {
          body = JSON.parse(init.body)
        } catch {
          /* raw text */
        }
      }
      calls.push({ url, method, body, headers: init?.headers as Record<string, string> | undefined })
      const r = routes[`${method} ${url}`]
      if (r === undefined) return reply('not found', 404)
      const out = typeof r === 'function' ? (r as (b: unknown) => unknown)(body) : r
      // A route may answer with a ready Response (an error status, say).
      return out instanceof Response ? out : reply(out)
    }),
  )
  return calls
}

export function renderWithQuery(ui: ReactElement) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return { qc, ...render(<QueryClientProvider client={qc}>{ui}</QueryClientProvider>) }
}
