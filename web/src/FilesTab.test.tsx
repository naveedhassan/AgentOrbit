import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { FileList, FilesTab } from './FilesTab'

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
    expect(await screen.findByRole('heading', { name: 'plan' })).toBeTruthy() // markdown is rendered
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

  const mdRoutes = (content: string) => ({
    '/api/workstreams/ws-1/files': [{ path: 'a.md', dir: false, size: 9 }],
    '/api/workstreams/ws-1/files/a.md': {
      path: 'a.md', size: 9, content, truncated: false, binary: false, etag: '"e1"',
    },
  })

  it('renders markdown without injecting html or unsafe links', async () => {
    setup(mdRoutes('# Title\n\n<img src=x onerror=alert(1)> **bold** [bad](javascript:alert(1)) [ok](https://x.dev)'))
    fireEvent.click(await screen.findByText('a.md'))
    expect(await screen.findByRole('heading', { name: 'Title' })).toBeTruthy()
    expect(document.querySelector('.markdown img')).toBeNull()
    expect(document.querySelector('.markdown strong')?.textContent).toBe('bold')
    expect(document.querySelector('a[href^="javascript"]')).toBeNull()
    expect(document.querySelector('a[href="https://x.dev"]')).toBeTruthy()
    expect(screen.getByText(/<img src=x/)).toBeTruthy()
  })

  it('renders an image through the raw url', async () => {
    setup({
      '/api/workstreams/ws-1/files': [{ path: 'p.png', dir: false, size: 4 }],
      '/api/workstreams/ws-1/files/p.png': { path: 'p.png', size: 4, content: '', truncated: false, binary: true, etag: '"i"' },
    })
    fireEvent.click(await screen.findByText('p.png'))
    const img = (await screen.findByAltText('p.png')) as HTMLImageElement
    expect(img.getAttribute('src')).toBe('/api/workstreams/ws-1/files/p.png?raw=1')
  })

  it('saves with If-Match and shows a conflict on 412', async () => {
    const puts: RequestInit[] = []
    let status = 200
    const routes = mdRoutes('old')
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (init?.method === 'PUT') {
          puts.push(init)
          return status === 200
            ? reply({ path: 'a.md', etag: '"e2"' })
            : new Response('{"ok":false,"error":"The file changed since you opened it"}', { status: 412 })
        }
        return url in routes ? reply(routes[url as keyof typeof routes]) : new Response('{}', { status: 404 })
      }),
    )
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <FilesTab wsId="ws-1" />
      </QueryClientProvider>,
    )
    fireEvent.click(await screen.findByText('a.md'))
    fireEvent.click(await screen.findByText('Edit'))
    fireEvent.change(screen.getByLabelText('File content'), { target: { value: 'new' } })
    status = 412
    fireEvent.click(screen.getByText('Save'))
    expect(await screen.findByRole('alert')).toBeTruthy()
    expect((puts[0].headers as Record<string, string>)['If-Match']).toBe('"e1"')
    expect(puts[0].body).toBe('new')
    expect((screen.getByText('Save') as HTMLButtonElement).disabled).toBe(true)
    fireEvent.click(screen.getByText('Reload latest'))
    await waitFor(() => expect(screen.queryByRole('alert')).toBeNull())
    status = 200
    fireEvent.click(screen.getByText('Save'))
    await waitFor(() => expect(screen.queryByText('Save')).toBeNull())
  })

  it('reload latest fetches the current file when an agent changed it without a change event', async () => {
    let served = { path: 'a.md', size: 3, content: 'old', truncated: false, binary: false, etag: '"e1"' }
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (init?.method === 'PUT') return new Response('{"ok":false,"error":"The file changed since you opened it"}', { status: 412 })
        if (url.endsWith('/files')) return reply([{ path: 'a.md', size: 3, dir: false }])
        if (url.endsWith('/files/a.md')) return reply(served)
        return new Response('{}', { status: 404 })
      }),
    )
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <FilesTab wsId="ws-1" />
      </QueryClientProvider>,
    )
    fireEvent.click(await screen.findByText('a.md'))
    fireEvent.click(await screen.findByText('Edit'))
    served = { ...served, content: 'AGENT WROTE THIS', etag: '"e2"' } // changes with no ping to the client
    fireEvent.change(screen.getByLabelText('File content'), { target: { value: 'mine' } })
    fireEvent.click(screen.getByText('Save'))
    expect(await screen.findByRole('alert')).toBeTruthy()
    fireEvent.click(screen.getByText('Reload latest'))
    await waitFor(() => expect((screen.getByLabelText('File content') as HTMLTextAreaElement).value).toBe('AGENT WROTE THIS'))
    expect(screen.queryByRole('alert')).toBeNull()
  })

  it('sends a comment to the lead', async () => {
    const calls: { url: string; body: unknown }[] = []
    const routes = mdRoutes('hi')
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string, init?: RequestInit) => {
        if (init?.method === 'POST') {
          calls.push({ url, body: JSON.parse(String(init.body)) })
          return reply({ queued: true })
        }
        return reply(routes[url as keyof typeof routes])
      }),
    )
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <FilesTab wsId="ws-1" />
      </QueryClientProvider>,
    )
    fireEvent.click(await screen.findByText('a.md'))
    fireEvent.change(await screen.findByLabelText('Comment for the lead'), { target: { value: 'fix intro' } })
    fireEvent.click(screen.getByText('Send comment'))
    expect(await screen.findByText(/Sent to the lead/)).toBeTruthy()
    expect(calls).toEqual([{ url: '/api/workstreams/ws-1/files/a.md/comments', body: { text: 'fix intro' } }])
  })
})

describe('FileList', () => {
  it('renders folders and files as .kv rows and reports the file picked', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        reply([
          { path: 'notes', dir: true, size: 0 },
          { path: 'notes/a.md', dir: false, size: 2048 },
        ]),
      ),
    )
    const onOpen = vi.fn()
    const { container } = render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <FileList wsId="ws-1" selected={null} onOpen={onOpen} />
      </QueryClientProvider>,
    )
    fireEvent.click(await screen.findByRole('button', { name: 'a.md' }))
    expect(onOpen).toHaveBeenCalledWith('notes/a.md')
    expect(container.querySelectorAll('.kv')).toHaveLength(2)
    expect(screen.getByText('▸ notes/')).toBeTruthy()
    expect(screen.getByText('2.0 KB')).toBeTruthy()
  })
})
