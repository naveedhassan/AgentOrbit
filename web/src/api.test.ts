import { afterEach, describe, expect, it, vi } from 'vitest'
import { api } from './api'

afterEach(() => vi.unstubAllGlobals())

const reply = (body: unknown, status = 200) =>
  vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify(body), { status })))

describe('api envelope', () => {
  it('unwraps {ok, data} so lists come back as arrays', async () => {
    reply({ ok: true, data: [{ id: 'ws-1' }] })
    expect(await api.workstreams()).toEqual([{ id: 'ws-1' }])
  })

  it('unwraps the waiting object', async () => {
    reply({ ok: true, data: { approvals: [], in_review: [] } })
    expect(await api.waiting('ws-1')).toEqual({ approvals: [], in_review: [] })
  })

  it('surfaces the server error message', async () => {
    reply({ ok: false, error: 'nope' }, 400)
    await expect(api.workstreams()).rejects.toThrow('nope')
  })
})
