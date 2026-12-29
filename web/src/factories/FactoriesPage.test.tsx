import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { FactoriesPage } from './FactoriesPage'
import { renderWithQuery, reply, stubApi } from '../workspace/testutil'
import type { BlueprintGraph, FactoryListItem, FactoryVersion } from '../types'

afterEach(() => vi.unstubAllGlobals())

const item = (o: Partial<FactoryListItem>): FactoryListItem => ({
  id: 'f1', name: 'mine', built_in: false, published_version_id: '', created_at: '', updated_at: '',
  title: 'mine', published_n: 0, draft_n: 1, draft_problems: 0, draft_version_id: 'v1', ...o,
})
const builtIn = item({ id: 'b1', name: 'feature-work', title: 'Feature work', built_in: true, published_n: 1, draft_n: 0 })
const mine = item({})

const graph: BlueprintGraph = {
  stages: [
    { name: 'plan', scope: '', worker: 'lead', inline: true, nested: false, line: 5 },
    { name: 'build', scope: '', worker: 'coder', inline: false, nested: false, line: 8 },
  ],
  edges: [
    { scope: '', from: 'start', to: 'plan', line: 4 },
    { scope: '', from: 'plan', to: 'build', when: 'the plan is approved', line: 6 },
    { scope: '', from: 'build', to: 'end', line: 9 },
  ],
  gates: [{ stage: 'build', name: 'ship', prompt: 'Ship it?', outputs: 'pr' }],
}

const version = (o: Partial<FactoryVersion> = {}): FactoryVersion => ({
  id: 'v1', n: 1, status: 'draft',
  files: { 'factory.yaml': 'name: mine\n', 'workers/lead/worker.md': 'line one\nline two\nline three\n' },
  etags: { 'factory.yaml': 'e1', 'workers/lead/worker.md': 'w1' },
  problems: [], graph, ...o,
})

function renderAt(path: string) {
  return renderWithQuery(
    <MemoryRouter initialEntries={[path]}>
      <Routes>
        <Route path="/factories/:id?" element={<FactoriesPage />} />
      </Routes>
    </MemoryRouter>,
  )
}

describe('FactoriesPage', () => {
  it('lists factories with built-in badge and published/draft versions', async () => {
    stubApi({ 'GET /api/factories?all=1': [builtIn, mine] })
    renderAt('/factories')
    expect(await screen.findByText('Feature work')).toBeTruthy()
    expect(screen.getByText('built-in')).toBeTruthy()
    expect(screen.getByText('published v1')).toBeTruthy()
    expect(screen.getByText('draft v1')).toBeTruthy()
    expect(screen.getByText('unpublished')).toBeTruthy()
  })

  it('creates a new factory and duplicates one under the typed name', async () => {
    const calls = stubApi({
      'GET /api/factories?all=1': [builtIn],
      'POST /api/factories': (b: unknown) => ({ factory: item({ name: (b as { name: string }).name }), version: version() }),
      'GET /api/factories/copy/versions/current': version(),
    })
    renderAt('/factories')
    await screen.findByText('Feature work')
    fireEvent.change(screen.getByPlaceholderText(/letters, digits/), { target: { value: 'copy' } })
    fireEvent.click(screen.getByText('Duplicate'))
    await waitFor(() => expect(calls.find((c) => c.method === 'POST')?.body).toEqual({ name: 'copy', from: 'feature-work' }))
    // The new factory opens in the editor.
    expect(await screen.findByText(/draft v1/, { selector: '.top span' })).toBeTruthy()
  })

  it('edits and saves a file with its etag, and shows the blueprint', async () => {
    const calls = stubApi({
      'GET /api/factories?all=1': [mine],
      'GET /api/factories/mine/versions/current': version(),
      'PUT /api/factories/mine/draft/files/factory.yaml': {
        path: 'factory.yaml', etag: 'e2',
        version: version({ files: { ...version().files, 'factory.yaml': 'name: changed\n' }, etags: { ...version().etags, 'factory.yaml': 'e2' } }),
      },
    })
    renderAt('/factories/mine')
    fireEvent.click(await screen.findByText('factory.yaml'))
    const ta = screen.getByLabelText('File content') as HTMLTextAreaElement
    expect(ta.value).toBe('name: mine\n')
    fireEvent.change(ta, { target: { value: 'name: changed\n' } })
    fireEvent.click(screen.getByText('Save'))
    await waitFor(() => expect(calls.some((c) => c.method === 'PUT')).toBe(true))
    const put = calls.find((c) => c.method === 'PUT')!
    expect(put.body).toBe('name: changed\n')
    expect(put.headers).toEqual({ 'If-Match': 'e1' })
    await waitFor(() => expect(screen.queryByText('Unsaved changes')).toBeNull())
    // Blueprint renders from the server graph.
    expect(screen.getByTestId('stage-build').textContent).toContain('gate ship')
    expect(screen.getByText(/when the plan is approved/)).toBeTruthy()
  })

  it('shows the conflict banner when the file changed (409)', async () => {
    stubApi({
      'GET /api/factories?all=1': [mine],
      'GET /api/factories/mine/versions/current': version(),
      'PUT /api/factories/mine/draft/files/factory.yaml': () => reply('the file changed since you opened it', 409),
    })
    renderAt('/factories/mine')
    fireEvent.click(await screen.findByText('factory.yaml'))
    fireEvent.change(screen.getByLabelText('File content'), { target: { value: 'mine edit' } })
    fireEvent.click(screen.getByText('Save'))
    expect((await screen.findByRole('alert')).textContent).toContain('changed since you opened it')
    expect((screen.getByText('Save') as HTMLButtonElement).disabled).toBe(true)
    expect(screen.getByText('Reload latest')).toBeTruthy()
  })

  it('lists problems, jumps to file:line, and disables publish while invalid', async () => {
    stubApi({
      'GET /api/factories?all=1': [mine],
      'GET /api/factories/mine/versions/current': version({
        problems: [{ path: 'workers/lead/worker.md', line: 2, message: 'bad frontmatter' }],
      }),
    })
    renderAt('/factories/mine')
    const problem = await screen.findByText(/bad frontmatter/)
    expect(screen.getByText('workers/lead/worker.md:2')).toBeTruthy()
    expect((screen.getByText('Publish') as HTMLButtonElement).disabled).toBe(true)
    fireEvent.click(problem)
    const ta = (await screen.findByLabelText('File content')) as HTMLTextAreaElement
    expect(ta.value).toBe('line one\nline two\nline three\n')
    await waitFor(() => expect(ta.selectionStart).toBe('line one\n'.length))
    expect(ta.selectionEnd).toBe('line one\nline two'.length)
  })

  it('publishes a valid draft', async () => {
    let published = false
    const calls = stubApi({
      'GET /api/factories?all=1': [mine],
      'GET /api/factories/mine/versions/current': () => version(published ? { status: 'published' } : {}),
      'POST /api/factories/mine/draft/publish': () => {
        published = true
        return version({ status: 'published' })
      },
    })
    renderAt('/factories/mine')
    const pub = (await screen.findByText('Publish')) as HTMLButtonElement
    expect(pub.disabled).toBe(false)
    fireEvent.click(pub)
    await waitFor(() => expect(calls.some((c) => c.url.endsWith('/draft/publish'))).toBe(true))
    expect(await screen.findByText(/published v1/, { selector: '.top span' })).toBeTruthy()
    expect((screen.getByText('Publish') as HTMLButtonElement).disabled).toBe(true)
    expect(screen.getByText('Export zip').getAttribute('href')).toBe('/api/factories/mine/versions/current/export')
  })

  it('shows built-in factories read-only', async () => {
    stubApi({
      'GET /api/factories?all=1': [builtIn],
      'GET /api/factories/feature-work/versions/current': version({ status: 'published' }),
    })
    renderAt('/factories/feature-work')
    expect(await screen.findByText(/duplicate to edit/)).toBeTruthy()
    fireEvent.click(await screen.findByText('factory.yaml'))
    expect((screen.getByLabelText('File content') as HTMLTextAreaElement).readOnly).toBe(true)
    expect(screen.queryByText('Save')).toBeNull()
    expect(screen.queryByText('Add file')).toBeNull()
    expect((screen.getByText('Publish') as HTMLButtonElement).disabled).toBe(true)
  })

  it('keeps a built-in read-only while the factory list is unavailable', async () => {
    stubApi({
      // No list (still loading or failed): the version alone says built-in.
      'GET /api/factories/feature-work/versions/current': version({ status: 'published', built_in: true }),
    })
    renderAt('/factories/feature-work')
    fireEvent.click(await screen.findByText('factory.yaml'))
    const area = screen.getByLabelText('File content') as HTMLTextAreaElement
    expect(area.readOnly).toBe(true)
    fireEvent.change(area, { target: { value: 'edited' } })
    expect(screen.queryByText('Save')).toBeNull()
    expect(screen.queryByText('Add file')).toBeNull()
    expect(screen.queryByText('Rename')).toBeNull()
    expect(screen.queryByText('Delete')).toBeNull()
    expect(screen.getByText(/duplicate to edit/)).toBeTruthy()
    // Validate stays available.
    expect((screen.getByText('Validate') as HTMLButtonElement).disabled).toBe(false)
  })

  it('imports a zip as multipart', async () => {
    const calls = stubApi({
      'GET /api/factories?all=1': [],
      'POST /api/factories/import': { factory: item({ name: 'imported' }), version: version() },
      'GET /api/factories/imported/versions/current': version(),
    })
    renderAt('/factories')
    const input = await screen.findByLabelText('Factory zip')
    fireEvent.change(input, { target: { files: [new File(['PK'], 'imported.zip', { type: 'application/zip' })] } })
    fireEvent.click(screen.getByText('Import imported.zip'))
    await waitFor(() => expect(calls.some((c) => c.url === '/api/factories/import')).toBe(true))
    expect(calls.find((c) => c.url === '/api/factories/import')!.body).toBeInstanceOf(FormData)
  })

  it("shows the factory's connectors, flags unknown ones and explains legacy mcpServers", async () => {
    stubApi({
      'GET /api/factories?all=1': [mine],
      'GET /api/factories/mine/versions/current': version({
        connectors: [
          { name: 'datadog', required: true },
          { name: 'github', required: true },
          { name: 'wiki', required: false },
        ],
        unknown_connectors: ['datadog', 'wiki'],
        legacy_mcp_warnings: ['mcpServers.wiki: its url and headers are ignored; agents reach the connectors catalog entry named "wiki".'],
      }),
    })
    renderAt('/factories/mine')
    const panel = await screen.findByLabelText('Connectors')
    expect(within(panel).getByRole('heading', { name: 'Connectors' })).toBeTruthy()
    const gh = screen.getByTestId('factory-connector-github')
    expect(within(gh).getByText('required')).toHaveClass('chip', 'a')
    expect(within(gh).queryByText('not in the catalog')).toBeNull()
    expect(within(screen.getByTestId('factory-connector-wiki')).getByText('optional')).toBeTruthy()
    expect(within(screen.getByTestId('factory-connector-datadog')).getByText('not in the catalog')).toHaveClass('chip', 'warn')
    const notes = within(panel).getAllByRole('note').map((n) => n.textContent)
    expect(notes).toEqual([
      "datadog isn't in the connectors catalog. Workstreams from this factory can't start until an admin adds it.",
      "wiki isn't in the connectors catalog. Agents run without it.",
      'mcpServers.wiki: its url and headers are ignored; agents reach the connectors catalog entry named "wiki".',
    ])
    expect(within(panel).getAllByRole('link', { name: 'connectors catalog' })[0]).toHaveAttribute('href', '/connectors')
  })

  it('says when a factory uses no connectors', async () => {
    stubApi({ 'GET /api/factories?all=1': [mine], 'GET /api/factories/mine/versions/current': version() })
    renderAt('/factories/mine')
    const panel = await screen.findByLabelText('Connectors')
    expect(panel.textContent).toContain("None: agents get only AgentOrbit's own tools.")
    expect(within(panel).queryAllByRole('note')).toHaveLength(0)
  })
})
