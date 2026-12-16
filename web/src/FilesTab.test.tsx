import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { FilesTab } from './FilesTab'

// The server wraps every success body as {ok, data}.
const reply = (data: unknown) => new Response(JSON.stringify({ ok: true, data }), { status: 200 })

function setup(routes: Record<string, unknown>) {
  const calls: string[] = []
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string) => {
      calls.push(url)
      return url in routes ? reply(routes[url]) : new Response('{"ok":false,"error":"File not found"}', { status: 404 })
    }),
  )
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <FilesTab wsId="ws-1" />
    </QueryClientProvider>,
  )
  return calls
}

afterEach(() => vi.unstubAllGlobals())

describe('FilesTab', () => {
  it('lists files and shows the one picked', async () => {
    const calls = setup({
      '/api/workstreams/ws-1/files': [
        { path: 'notes', dir: true, size: 0 },
        { path: 'notes/plan v1.md', dir: false, size: 7 },
      ],
      '/api/workstreams/ws-1/files/notes/plan%20v1.md': {
        path: 'notes/plan v1.md', size: 7, content: '# plan\n', truncated: false, binary: false,
      },
    })
    fireEvent.click(await screen.findByText('plan v1.md'))
    expect(await screen.findByText(/# plan/)).toBeTruthy()
    expect(calls).toContain('/api/workstreams/ws-1/files/notes/plan%20v1.md')
  })

  it('says so when a file is binary or the folder is empty', async () => {
    setup({
      '/api/workstreams/ws-1/files': [{ path: 'a.bin', dir: false, size: 5 }],
      '/api/workstreams/ws-1/files/a.bin': { path: 'a.bin', size: 5, content: '', truncated: false, binary: true },
    })
    fireEvent.click(await screen.findByText('a.bin'))
    expect(await screen.findByText(/Binary file/)).toBeTruthy()
  })

  it('shows an empty state', async () => {
    setup({ '/api/workstreams/ws-1/files': [{ path: 'tasks', dir: true, size: 0 }] })
    expect(await screen.findByText('No files yet.')).toBeTruthy()
  })
})
