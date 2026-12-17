export interface Workstream {
  id: string
  title: string
  repo_url?: string
  goal?: string
  lead_execution_id?: string
  worker_cap: number
  state: string
  pinned?: boolean
  settings?: WorkstreamSettings
  created_at: string
  updated_at: string
}

export type TaskStatus = 'todo' | 'in_progress' | 'in_review' | 'done' | 'canceled'

export interface Task {
  id: string
  workstream_id: string
  title: string
  notes: string
  status: TaskStatus
  owner_execution_id?: string
  pr_url?: string
  depends_on?: string[]
  sort_order?: number
  created_at: string
  updated_at: string
}

export interface AgentConfig {
  model?: string
  skills?: string[]
  mcp?: string[]
}

export interface AgentInfo {
  execution_id: string
  role: string
  task_id?: string
  task_title?: string
  template: string
  state: string
  model: string
  model_source: 'override' | 'template'
  skills: string[]
  mcp: string[]
  idle?: boolean
  config: AgentConfig
}

export interface WaitingItem {
  execution_id: string
  role: string
  task_id?: string
  kind: 'question' | 'tool_gate' | 'review'
  title?: string
  question?: string
  tool?: string
  gated_at: string
  expires_at?: string
}

export interface Waiting {
  approvals: WaitingItem[]
  in_review: Task[]
}

export interface WorkstreamChange {
  kind: string
  id?: string
  /** kind "draft": the lead's open message so far; empty clears it. */
  text?: string
}

export interface FileEntry {
  path: string
  dir: boolean
  size: number
}

export interface FileContent {
  path: string
  size: number
  content: string
  truncated: boolean
  binary: boolean
  etag: string
}

export interface WorkstreamSettings {
  autonomy: 'low' | 'medium' | 'high'
  worker_cap: number
  prices?: Record<string, ModelPrice>
  price_model?: string
  budget_usd?: number
  notifications?: NotifySettings
  pr_auto_fix?: PRAutoFix
  max_open_prs?: number
  auto_merge?: AutoMergeSettings
  agent_allow?: { models?: string[]; skills?: string[]; mcp?: string[] }
}

export interface PRAutoFix {
  ci: boolean
  comments: boolean
  conflicts: boolean
  update_limit: number
}

export interface AutoMergeSettings {
  enabled: boolean
  max_files: number
}

export interface NotifySettings {
  channels?: ('in_app' | 'webhook' | 'email' | 'slack')[]
  level?: 'all' | 'questions' | 'none'
  webhook_url?: string
  /** Write-only: the server never returns it, only webhook_secret_set. */
  webhook_secret?: string
  webhook_secret_set?: boolean
}

export interface AppNotification {
  id: number
  workstream_id: string
  kind: 'ask_user' | 'ask_lead' | 'approval' | 'pr_ready'
  title: string
  body: string
  execution_id?: string
  created_at: string
  acked_at?: string
}

export interface ModelPrice {
  in: number
  out: number
}

export interface UsageTotals {
  prompt_tokens: number
  completion_tokens: number
  requests: number
  usd: number | null
}

export interface UsageRow {
  execution_id: string
  role: string
  task_id?: string
  prompt_tokens: number
  completion_tokens: number
  requests: number
  estimated: boolean
  usd: number | null
  /** The model the execution ran (its override, else its template's). */
  model?: string
  /** True when the model has no price of its own and the default price was used. */
  price_assumed?: boolean
}

export interface WorkstreamUsage {
  executions: UsageRow[]
  roles: Record<string, UsageTotals>
  total: UsageTotals
  price_model: string
  priced: boolean
  budget_usd: number
  over_budget: boolean
}

export type ActivityKind = 'tool_call' | 'event' | 'human_message' | 'state_change'

export interface Activity {
  id: number
  workstream_id: string
  execution_id: string
  role: string
  kind: ActivityKind
  name: string
  summary: string
  created_at: string
}

export type PRStateName = 'open' | 'draft' | 'closed' | 'merged'

export interface PRSummary {
  workstream_id: string
  task_id: string
  number: number
  state: PRStateName
  mergeable: 'mergeable' | 'conflicting' | 'unknown'
  checks: 'none' | 'pending' | 'success' | 'failure'
  review_state: 'none' | 'approved' | 'changes_requested'
  head_sha: string
  updated_at: string
  task_title: string
  workstream_title?: string
}

export interface PRDetail {
  title: string
  body: string
  author: string
  url: string
  base: string
  head: string
  commits: number
}

export interface PRThreadItem {
  kind: 'review' | 'comment'
  user: string
  state?: string
  body: string
  created_at: string
}

export interface PRFile {
  filename: string
  status: string
  additions: number
  deletions: number
  patch: string
}

export interface PRCheck {
  name: string
  status: string
  conclusion: string
}

export interface PRFull {
  pr: PRSummary
  detail: PRDetail
  conversation: PRThreadItem[]
  files: PRFile[]
  checks: PRCheck[]
}

export type MergeMethod = 'merge' | 'squash' | 'rebase'
export type ReviewEvent = 'APPROVE' | 'REQUEST_CHANGES' | 'COMMENT'

export type AutomationTrigger = 'cron' | 'github' | 'webhook'

export interface Automation {
  id: string
  workstream_id: string
  name: string
  trigger_type: AutomationTrigger
  cron_expr: string
  tz: string
  filter: Record<string, string>
  target: 'lead' | 'execution'
  target_execution_id?: string
  message_template: string
  enabled: boolean
  approved: boolean
  webhook_secret_set?: boolean
  /** Only present in the response that created or rotated the secret. */
  webhook_secret?: string
  last_fired_at: string
}

export type AutomationInput = Partial<
  Pick<Automation, 'name' | 'trigger_type' | 'cron_expr' | 'tz' | 'filter' | 'target' | 'message_template' | 'enabled'>
>

export interface Starter {
  id: string
  title: string
  description: string
  goal_prompt: string
  goal_hints: string[]
  templates: string[]
  role_group: string
  settings: Partial<WorkstreamSettings>
}

export type HostKind = 'local' | 'docker-ssh' | 'docker-tls'
export type HostStatus = 'active' | 'draining' | 'disabled' | 'offline'

/** A place sandboxes run. Credentials are never returned, only whether one is stored. */
export interface Host {
  id: string
  name: string
  kind: HostKind
  endpoint: string
  labels: Record<string, string>
  capacity: number // 0 = unlimited
  status: HostStatus
  options: { proxy_url?: string; egress_proxy_url?: string; docker_socket?: string; image?: string; bind_ip?: string; allow_workstreams?: boolean }
  created_at: string
  has_credential: boolean
  used: number
  free: number | null
}

/** Write-only secret material for a remote host. */
export interface HostCredentialInput {
  ssh_private_key?: string
  ssh_host_key?: string
  tls_ca?: string
  tls_cert?: string
  tls_key?: string
}

export interface HostInput {
  name: string
  kind: 'docker-ssh' | 'docker-tls'
  endpoint: string
  capacity: number
  labels?: Record<string, string>
  options?: Host['options']
  credential?: HostCredentialInput
}

export interface HostQueueItem {
  execution_id: string
  template_id: string
  workstream_id?: string
  workstream_title?: string
  labels?: Record<string, string>
  created_at: string
  reason: string
}

export interface HostQueue {
  items: HostQueueItem[]
  global_limit: number
  in_use: number
}
