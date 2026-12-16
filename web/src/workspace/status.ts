/** Maps a task, agent or workstream state to the mockup's status pill variant (.st.ip/.rv/.td/.dn/.fl). */
export function stClass(status: string): 'ip' | 'rv' | 'td' | 'dn' | 'fl' {
  switch (status) {
    case 'in_progress':
    case 'executing':
    case 'running':
    case 'provisioning':
    case 'awaiting_approval':
    case 'collecting':
    case 'delivering':
      return 'ip'
    case 'in_review':
    case 'active':
    case 'open':
      return 'rv'
    case 'done':
    case 'completed':
    case 'merged':
      return 'dn'
    case 'failed':
    case 'rejected':
    case 'dead_letter':
      return 'fl'
    default:
      return 'td'
  }
}

export const statusText = (s: string) => s.replace(/_/g, ' ')

/** Agent states in which the agent is still working (these can be interrupted). */
export const RUNNING_STATES = ['provisioning', 'executing', 'awaiting_approval', 'collecting', 'delivering']

/** Short relative age such as "8m" or "3h". */
export function ago(iso: string, now = Date.now()): string {
  const t = Date.parse(iso)
  if (!t) return ''
  const s = Math.max(0, Math.round((now - t) / 1000))
  if (s < 60) return 'now'
  if (s < 3600) return `${Math.floor(s / 60)}m`
  if (s < 86400) return `${Math.floor(s / 3600)}h`
  return `${Math.floor(s / 86400)}d`
}
