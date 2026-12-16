import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen, waitFor } from '@testing-library/react'
import { HostsPage } from './HostsPage'
import { renderWithQuery, reply, stubApi } from './testutil'
import type { Host } from '../types'

afterEach(() => vi.unstubAllGlobals())

const local: Host = { id: 'local', name: 'local', kind: 'local', endpoint: '', labels: {}, capacity: 0, status: 'active', options: {}, created_at: '', has_credential: false, used: 1, free: null }
const remote: Host = { id: 'b', name: 'box-b', kind: 'docker-ssh', endpoint: 'ssh://u@10.0.0.5', labels: { region: 'eu', gpu: '' }, capacity: 2, status: 'active', options: {}, created_at: '', has_credential: true, used: 2, free: 0 }
const queue = {
  items: [{ execution_id: 'abcdef123456', template_id: 'worker', workstream_title: 'Docs', created_at: '', reason: 'no host has free capacity' }],
  global_limit: 4,
  in_use: 3,
}

describe('HostsPage', () => {
  it('lists hosts with load and the waiting queue, without secrets', async () => {
    stubApi({ 'GET /api/hosts': [local, remote], 'GET /api/hosts/queue': queue })
    const { container } = renderWithQuery(<HostsPage />)
    expect(await screen.findByText('box-b')).toBeTruthy()
    expect(screen.getByText(/2 in use of 2 \(0 free\)/)).toBeTruthy()
    expect(screen.getByText(/1 in use of unlimited/)).toBeTruthy()
    expect(screen.getByText(/credential stored/)).toBeTruthy()
    expect(screen.getByText(/region=eu, gpu/)).toBeTruthy()
    const item = await screen.findByTestId('queue-item')
    expect(item.textContent).toContain('Docs')
    expect(item.textContent).toContain('no host has free capacity')
    expect(screen.getByText(/3 sandboxes in use of a global limit of 4/)).toBeTruthy()
    expect(container.textContent).not.toContain('PRIVATE KEY')
  })

  it('saves capacity and the global limit', async () => {
    const calls = stubApi({
      'GET /api/hosts': [local, remote],
      'GET /api/hosts/queue': queue,
      'PATCH /api/hosts/b': { ...remote, capacity: 5 },
      'PUT /api/hosts/limits': { global_limit: 8 },
    })
    renderWithQuery(<HostsPage />)
    await screen.findByText('box-b')
    fireEvent.change(screen.getByLabelText('Capacity of box-b'), { target: { value: '5' } })
    fireEvent.click(screen.getAllByText('Save capacity')[1])
    await waitFor(() => expect(calls.find((c) => c.method === 'PATCH')?.body).toEqual({ capacity: 5 }))
    await screen.findByTestId('queue-item')
    fireEvent.change(screen.getByLabelText('Global limit'), { target: { value: '8' } })
    fireEvent.click(screen.getByText('Save limit'))
    await waitFor(() => expect(calls.find((c) => c.method === 'PUT')?.body).toEqual({ global_limit: 8 }))
  })

  it('adds a host and clears the secret fields afterwards', async () => {
    const calls = stubApi({ 'GET /api/hosts': [local], 'GET /api/hosts/queue': { items: [], global_limit: 0, in_use: 0 }, 'POST /api/hosts': remote })
    renderWithQuery(<HostsPage />)
    await screen.findByText('Add a remote Docker host')
    fireEvent.change(screen.getByLabelText('Name'), { target: { value: 'box-b' } })
    fireEvent.change(screen.getByLabelText('Endpoint'), { target: { value: 'ssh://u@10.0.0.5' } })
    fireEvent.change(screen.getByLabelText(/SSH private key/), { target: { value: 'KEYDATA' } })
    fireEvent.change(screen.getByLabelText(/Server host key/), { target: { value: 'ssh-ed25519 AAAA' } })
    fireEvent.change(screen.getByLabelText(/Labels/), { target: { value: 'region=eu, gpu' } })
    fireEvent.change(screen.getByLabelText(/Agent port bind address/), { target: { value: '10.0.0.5' } })
    fireEvent.click(screen.getByText('Add host'))
    await waitFor(() => expect(calls.find((c) => c.method === 'POST')).toBeTruthy())
    const body = calls.find((c) => c.method === 'POST')!.body as { options: { bind_ip: string; allow_workstreams?: boolean }; credential: { ssh_private_key: string }; labels: Record<string, string>; capacity: number }
    expect(body.credential.ssh_private_key).toBe('KEYDATA')
    expect(body.labels).toEqual({ region: 'eu', gpu: '' })
    expect(body.capacity).toBe(2)
    expect(body.options.bind_ip).toBe('10.0.0.5')
    expect(body.options.allow_workstreams).toBeUndefined()
    await waitFor(() => expect((screen.getByLabelText(/SSH private key/) as HTMLTextAreaElement).value).toBe(''))
  })

  it('tells a non-admin the page is for administrators', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => reply('Forbidden', 403)))
    renderWithQuery(<HostsPage />)
    expect(await screen.findByText('Hosts are managed by administrators.')).toBeTruthy()
  })
})
