import { afterEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, screen } from '@testing-library/react'
import { AgentsPanel } from './AgentsPanel'
import { renderWithQuery, stubApi } from './testutil'

afterEach(() => vi.unstubAllGlobals())

const agents = [
  { execution_id: 'w1', role: 'worker', task_id: 'TASK-1', template: 'worker', state: 'completed', model: 'openrouter/anthropic/claude-sonnet-4.6',
    model_source: 'override', skills: ['review'], mcp: [{ name: 'github', source: 'yours' }, { name: 'docs', source: 'no_auth' }], idle: true, config: {} },
  { execution_id: 'l1', role: 'lead', template: 'lead', state: 'executing', model: 'openrouter/deepseek/deepseek-v4-flash',
    model_source: 'template', skills: [], mcp: [], config: {} },
  { execution_id: 'w2', role: 'worker', task_id: 'TASK-2', template: 'worker', state: 'executing', model: 'm2',
    model_source: 'template', skills: [], mcp: [], config: {} },
]

describe('AgentsPanel', () => {
  it('shows each agent model, skills and idle state', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/agents': agents })
    renderWithQuery(<AgentsPanel wsId="ws-1" />)
    expect(await screen.findByText('openrouter/anthropic/claude-sonnet-4.6')).toBeTruthy()
    expect(screen.getByText(/\(override\)/)).toBeTruthy()
    expect(screen.getByText('Skills: review')).toBeTruthy()
    expect(screen.getByText('MCP: github (yours), docs (no sign-in)')).toBeTruthy()
    expect(screen.getByText('idle, reusable')).toBeTruthy()
    expect(screen.getAllByText('Skills: template default').length).toBe(2)
    expect(screen.getByText('openrouter/deepseek/deepseek-v4-flash')).toBeTruthy()
  })

  it('counts running agents and shows status pills', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/agents': agents })
    renderWithQuery(<AgentsPanel wsId="ws-1" />)
    expect(await screen.findByText('2 running')).toBeTruthy()
    expect(screen.getAllByText('executing')[0]).toHaveClass('st', 'ip')
    expect(screen.getByText('completed')).toHaveClass('st', 'dn')
  })

  it('Stop all interrupts every running agent through the per-agent route', async () => {
    const calls = stubApi({
      'GET /api/workstreams/ws-1/agents': agents,
      'POST /api/workstreams/ws-1/agents/l1/interrupt': { interrupted: 'l1' },
      'POST /api/workstreams/ws-1/agents/w2/interrupt': { interrupted: 'w2' },
    })
    renderWithQuery(<AgentsPanel wsId="ws-1" />)
    await screen.findByText('2 running')
    fireEvent.click(screen.getByRole('button', { name: 'Stop all' }))
    await vi.waitFor(() => expect(calls.filter((c) => c.method === 'POST')).toHaveLength(2))
    expect(calls.filter((c) => c.method === 'POST').map((c) => c.url).sort()).toEqual([
      '/api/workstreams/ws-1/agents/l1/interrupt',
      '/api/workstreams/ws-1/agents/w2/interrupt',
    ])
  })

  it('stops one agent from its row', async () => {
    const calls = stubApi({
      'GET /api/workstreams/ws-1/agents': [agents[2]],
      'POST /api/workstreams/ws-1/agents/w2/interrupt': { interrupted: 'w2' },
    })
    renderWithQuery(<AgentsPanel wsId="ws-1" />)
    fireEvent.click(await screen.findByRole('button', { name: 'Stop' }))
    await vi.waitFor(() => expect(calls.some((c) => c.method === 'POST' && c.url.endsWith('/w2/interrupt'))).toBe(true))
  })

  it('disables Stop all when nothing runs', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/agents': [agents[0]] })
    renderWithQuery(<AgentsPanel wsId="ws-1" />)
    expect(await screen.findByText('0 running')).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Stop all' })).toBeDisabled()
  })

  it('shows an empty state', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/agents': [] })
    renderWithQuery(<AgentsPanel wsId="ws-1" />)
    expect(await screen.findByText('No agents yet.')).toBeTruthy()
  })

  it('shows why a failed agent stopped', async () => {
    stubApi({
      'GET /api/workstreams/ws-1/agents': [
        { execution_id: 'l1', role: 'lead', template: 't', state: 'failed', error: 'image lacks: git', model: 'm', model_source: 'template', skills: [], mcp: [], config: {} },
      ],
    })
    renderWithQuery(<AgentsPanel wsId="ws-1" />)
    expect((await screen.findByTestId('agent-error')).textContent).toBe('image lacks: git')
  })

  it('names each MCP server with the connection it uses, or just the name without a catalog', async () => {
    stubApi({
      'GET /api/workstreams/ws-1/agents': [
        { ...agents[1], mcp: [{ name: 'github', source: 'shared' }, { name: 'sentry', source: 'none' }, { name: 'wiki', source: 'not_in_catalog' }] },
        { ...agents[2], mcp: [{ name: 'context7', source: '' }] },
      ],
    })
    renderWithQuery(<AgentsPanel wsId="ws-1" />)
    expect(await screen.findByText('MCP: github (shared), sentry (not connected), wiki (not in catalog)')).toBeTruthy()
    expect(screen.getByText('MCP: context7')).toBeTruthy()
  })
})
