export interface Workstream {
  id: string
  title: string
  repo_url?: string
  goal?: string
  lead_execution_id?: string
  worker_cap: number
  state: string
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
  created_at: string
  updated_at: string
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
}
