import { afterEach, describe, expect, it, vi } from 'vitest'
import { screen } from '@testing-library/react'
import { AgentsPanel } from './AgentsPanel'
import { renderWithQuery, stubApi } from './testutil'

afterEach(() => vi.unstubAllGlobals())

const agents = [
  { execution_id: 'w1', role: 'worker', task_id: 'TASK-1', template: 'worker', state: 'completed', model: 'openrouter/anthropic/claude-sonnet-4.6',
    model_source: 'override', skills: ['review'], mcp: ['context7'], idle: true, config: {} },
  { execution_id: 'l1', role: 'lead', template: 'lead', state: 'executing', model: 'openrouter/deepseek/deepseek-v4-flash',
    model_source: 'template', skills: [], mcp: [], config: {} },
]

describe('AgentsPanel', () => {
  it('shows each agent model, skills and idle state', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/agents': agents })
    renderWithQuery(<AgentsPanel wsId="ws-1" />)
    expect(await screen.findByText('openrouter/anthropic/claude-sonnet-4.6')).toBeTruthy()
    expect(screen.getByText(/\(override\)/)).toBeTruthy()
    expect(screen.getByText('Skills: review')).toBeTruthy()
    expect(screen.getByText('MCP: context7')).toBeTruthy()
    expect(screen.getByText('idle, reusable')).toBeTruthy()
    expect(screen.getByText('Skills: template default')).toBeTruthy()
    expect(screen.getByText('openrouter/deepseek/deepseek-v4-flash')).toBeTruthy()
  })

  it('shows an empty state', async () => {
    stubApi({ 'GET /api/workstreams/ws-1/agents': [] })
    renderWithQuery(<AgentsPanel wsId="ws-1" />)
    expect(await screen.findByText('No agents yet.')).toBeTruthy()
  })
})
