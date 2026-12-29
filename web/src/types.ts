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
  /** Factory version the workstream is pinned to. */
  factory_version_id?: string
  /** The pinned version's number, and the factory's published version when newer (offered by Retry). */
  factory_version?: FactoryVersionRef
  newer_factory_version?: FactoryVersionRef
  created_at: string
  updated_at: string
}

export interface FactoryVersionRef {
  id: string
  n: number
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
  /** Factory worker that runs (or last ran) the task. */
  worker?: string
  /** Blueprint factories: the task's qualified stage (e.g. work/review, or end). */
  stage?: string
  /** Outputs recorded when the task left each stage. */
  stage_outputs?: Record<string, string>
  /** Human gates by name: the last answer of each gate the task met; null while open. */
  gate_answers?: Record<string, string | null>
  /** Gates of the task's current stage that wait for the user (from the server). */
  open_gates?: string[]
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
  /** Why a failed or dead-lettered agent stopped. */
  error?: string
  model: string
  model_source: 'override' | 'template'
  skills: string[]
  /** MCP servers it may call (its template's, then its override's) and the connection each resolves to. */
  mcp: AgentMCP[]
  idle?: boolean
  config: AgentConfig
}

/** One MCP server an agent may call. source is '' when the orchestrator has no connectors catalog. */
export interface AgentMCP {
  name: string
  source: ConnectorSource | ''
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

/** A published factory the creation wizard offers (GET /api/factories). */
export interface FactorySummary {
  id: string
  /** Stable name, sent as `factory` when creating a workstream. */
  name: string
  /** factory.yaml name. */
  title: string
  description: string
  built_in: boolean
  version: number
  version_id: string
  goal_prompt: string
  goal_hints: string[]
  settings: Partial<WorkstreamSettings>
  workers: string[]
  connectors: FactoryConnector[]
  /** Connector names that are not in the catalog. */
  unknown_connectors: string[]
  legacy_mcp_warnings: string[]
}

/** A catalog MCP server a factory lists (x-agentorbit.connectors, or a remote mcpServers name). */
export interface FactoryConnector {
  name: string
  required: boolean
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

/** One row of the factory editor list (GET /api/factories?all=1). */
export interface FactoryListItem {
  id: string
  name: string
  built_in: boolean
  published_version_id: string
  created_by?: string
  created_at: string
  updated_at: string
  title: string
  published_n: number
  draft_n: number
  draft_problems: number
  draft_version_id: string
}

/** A validation finding; line is 1-based, 0 when unknown; path "" is the whole tree. */
export interface FactoryProblem {
  path: string
  line: number
  message: string
}

export interface GraphStage {
  name: string
  displayName?: string
  scope: string
  worker: string
  inline: boolean
  nested: boolean
  line: number
}
export interface GraphEdge {
  scope: string
  from: string
  to: string
  when?: string
  line: number
}
export interface GraphGate {
  stage: string
  name: string
  when?: string
  prompt: string
  outputs: string
}
/** Blueprint view computed by the server's parser. */
export interface BlueprintGraph {
  stages: GraphStage[]
  edges: GraphEdge[]
  gates: GraphGate[]
}

/** A factory version as the editor sees it. */
export interface FactoryVersion {
  id: string
  n: number
  status: 'draft' | 'published'
  files: Record<string, string>
  etags: Record<string, string>
  problems: FactoryProblem[]
  graph: BlueprintGraph | null
  /** The factory is built-in: read-only, duplicate to edit. */
  built_in?: boolean
  /** Catalog MCP servers the factory uses, sorted by name (empty when factory.yaml can't be read). */
  connectors?: FactoryConnector[]
  /** Those of them that are not in the connectors catalog. */
  unknown_connectors?: string[]
  /** Remote mcpServers entries whose url and headers are not used. */
  legacy_mcp_warnings?: string[]
}

/** The signed-in user (GET /api/me). Admin-only views show only when is_admin. */
export interface Me {
  id: string
  username: string
  is_admin: boolean
}

export type ConnectorAuthType = 'none' | 'bearer' | 'basic' | 'api_key'
export type ConnectionStatus = 'connected' | 'failing'

/** The signed-in user's own connection to a server. The token is never returned. */
export interface MyConnection {
  account: string // "@login", or "" when the server can't say
  status: ConnectionStatus
  last_error: string
  last_used_at: string // "" when never used
  created_at: string
}

/** One catalog server as the signed-in user sees it (GET /api/connectors). */
export interface Connector {
  name: string
  display_name: string
  auth_type: ConnectorAuthType
  token_help: { url?: string; scopes: string[] }
  built_in: boolean
  mine: MyConnection | null
  /** last_error is sent to admins only. */
  shared: { account: string; status: ConnectionStatus; last_error?: string } | null
  needed_by: { factory: string; required: boolean }[]
  // Admins only: absent for everyone else.
  url?: string
  headers?: Record<string, string>
  user_count?: number
  /** Usernames with their own connection. */
  users?: string[]
}

/** A catalog entry as an admin adds or edits it (POST /api/connectors, PUT /api/connectors/{name}). */
export interface ServerInput {
  name: string
  display_name: string
  url: string
  auth_type: ConnectorAuthType
  headers: Record<string, string>
  token_help: { url?: string; scopes: string[] }
}

/** A catalog entry as the admin routes return it after a save. */
export interface CatalogServer extends ServerInput {
  built_in: boolean
  user_count: number
  users: string[]
}

/** PUT /api/connectors/{name}: the saved entry, and the connections deleted because its URL moved to another host. */
export interface UpdateServerResult extends CatalogServer {
  disconnected: { users: string[]; shared: boolean }
}

/** A probe that reached the server: its tools, or that it asks for a token. */
export interface ProbeResult {
  tools: string[]
  account: string
  needs_token: boolean
  message: string
}

/** Who lost a connection when a server was removed. */
export interface RemoveServerResult {
  removed: string
  users: string[]
  had_shared: boolean
  factories: string[]
}

/** Outcome of connecting or re-testing a connection. */
export interface ConnectionResult {
  account: string
  status: ConnectionStatus
  error: string
}

/** A published factory that lists a server missing from the catalog (admins: GET /api/connectors/unknown). */
export interface UnknownConnector {
  factory: string
  name: string
  required: boolean
}

/**
 * Which connection a server resolves to for a user: their own, the shared one, none needed
 * (no_auth), or missing (none: not connected; not_in_catalog: no such catalog entry).
 */
export type ConnectorSource = 'yours' | 'shared' | 'no_auth' | 'none' | 'not_in_catalog'

/** One server a factory lists, as the wizard's check sees it. */
export interface PreflightConnector {
  name: string
  required: boolean
  source: ConnectorSource
  /** The connection's account ("@login"), "" when unknown or not connected. */
  account: string
}

/** Whether the GitHub connection the workstream would use can see its repository. */
export interface RepoCheck {
  /** owner/name */
  repo: string
  checked_with: 'yours' | 'shared' | 'none'
  account: string
  ok: boolean
  /** Why not, naming whose token was used. */
  error: string
}

/** POST /api/workstreams/preflight, and the body of a 409 from POST /api/workstreams. */
export interface Preflight {
  connectors: PreflightConnector[]
  /** null: no repository, or not a GitHub one. */
  repo: RepoCheck | null
  can_start: boolean
}
