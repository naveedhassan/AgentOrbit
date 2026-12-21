package internal

import (
	"encoding/json"
	"time"
)

type ExecutionState string

const (
	StateReceived         ExecutionState = "received"
	StateQueued           ExecutionState = "queued"
	StateProvisioning     ExecutionState = "provisioning"
	StateExecuting        ExecutionState = "executing"
	StateAwaitingApproval ExecutionState = "awaiting_approval"
	StateCollecting       ExecutionState = "collecting"
	StateDelivering       ExecutionState = "delivering"
	StateCompleted        ExecutionState = "completed"
	StateRetrying         ExecutionState = "retrying"
	StateTimedOut         ExecutionState = "timed_out"
	StateFailed           ExecutionState = "failed"
	StateDeadLetter       ExecutionState = "dead_letter"
	StateRejected         ExecutionState = "rejected"
	StateDeliveryRetrying ExecutionState = "delivery_retrying"
)

var TerminalStates = map[ExecutionState]bool{
	StateCompleted:  true,
	StateFailed:     true,
	StateRejected:   true,
	StateDeadLetter: true,
}

func (s ExecutionState) IsTerminal() bool {
	return TerminalStates[s]
}

type User struct {
	ID        string    `json:"id"`
	Username  string    `json:"username"`
	IsAdmin   bool      `json:"is_admin"`
	CreatedAt time.Time `json:"created_at"`
}

type Sandbox struct {
	ID          string    `json:"id"`
	UserID      string    `json:"user_id"`
	Subdomain   string    `json:"subdomain"`
	ContainerID string    `json:"container_id"`
	TemplateID  string    `json:"template_id"`
	Password    string    `json:"password"`
	Status      string    `json:"status"`
	LastActive  time.Time `json:"last_active"`
	CreatedAt   time.Time `json:"created_at"`
	ContainerIP string    `json:"container_ip,omitempty"`
	// IdleUntil is set while the container is kept after its execution's
	// turn ended: a resume before then reuses it, GC removes it after.
	IdleUntil time.Time `json:"idle_until,omitempty"`
}

type Execution struct {
	ID             string          `json:"id"`
	UserID         string          `json:"user_id,omitempty"`
	EventID        string          `json:"event_id"`
	TriggerType    string          `json:"trigger_type"`
	TriggerSource  string          `json:"trigger_source"`
	TemplateID     string          `json:"template_id"`
	State          ExecutionState  `json:"state"`
	Attempt        int             `json:"attempt"`
	MaxAttempts    int             `json:"max_attempts"`
	SandboxID      string          `json:"sandbox_id,omitempty"`
	SessionID      string          `json:"session_id,omitempty"`
	Params         json.RawMessage `json:"params,omitempty"`
	RawEvent       json.RawMessage `json:"raw_event,omitempty"`
	PendingAction  *PendingAction  `json:"pending_action,omitempty"`
	ReviewDecision string          `json:"review_decision,omitempty"`
	Confidence     float64         `json:"confidence,omitempty"`
	Output         json.RawMessage `json:"output,omitempty"`
	ChatLog        json.RawMessage `json:"chat_log,omitempty"`
	Artifacts      []string        `json:"artifacts,omitempty"`
	Error          string          `json:"error,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
	StartedAt      *time.Time      `json:"started_at,omitempty"`
	CompletedAt    *time.Time      `json:"completed_at,omitempty"`
	NextRetryAt    *time.Time      `json:"next_retry_at,omitempty"`
	PermissionID   string          `json:"permission_id,omitempty"`
	Classification string          `json:"classification,omitempty"`
	Priority       string          `json:"priority,omitempty"`
	SessionPath    string          `json:"session_path,omitempty"`
	Conversation   json.RawMessage `json:"conversation,omitempty"`
	AgentConfig    *AgentConfig    `json:"-"` // set only when submitting; stored in executions.agent_config
	Template       *AgentTemplate  `json:"-"` // runtime-only, not persisted
	PoolPS         *PoolSandbox    `json:"-"` // runtime-only, not persisted
}

type StateTransition struct {
	ID          int64          `json:"id"`
	ExecutionID string         `json:"execution_id"`
	FromState   ExecutionState `json:"from_state"`
	ToState     ExecutionState `json:"to_state"`
	Reason      string         `json:"reason"`
	Timestamp   time.Time      `json:"timestamp"`
}

type PendingAction struct {
	Tool         string          `json:"tool"`
	Args         json.RawMessage `json:"args"`
	AgentDraft   string          `json:"agent_draft"`
	GatedAt      time.Time       `json:"gated_at"`
	ExpiresAt    time.Time       `json:"expires_at"`
	PermissionID string          `json:"permission_id,omitempty"`
	Title        string          `json:"title,omitempty"`
	// Kind is PendingKindQuestion for an ask_user question; empty for tool
	// gates and confidence reviews.
	Kind     string `json:"kind,omitempty"`
	Question string `json:"question,omitempty"`
	// Gate and TaskID are set when the question is a blueprint gate: the
	// answer is stored on the task under the gate's name.
	Gate   string `json:"gate,omitempty"`
	TaskID string `json:"task_id,omitempty"`
}

// PendingKindQuestion marks a PendingAction created by the ask_user tool.
const PendingKindQuestion = "question"

type TriggerConfig struct {
	Source          string            `json:"source"`
	EventFilter     []string          `json:"event_filter,omitempty"`
	ParamExtractors map[string]string `json:"param_extractors,omitempty"`
}

type DeliveryConfig struct {
	Adapter        string            `json:"adapter"`
	WebhookURL     string            `json:"webhook_url,omitempty"`
	WebhookHeaders map[string]string `json:"webhook_headers,omitempty"`
}

type ConfidenceConfig struct {
	AutoApprove  float64 `json:"auto_approve,omitempty"`
	QuickReview  float64 `json:"quick_review,omitempty"`
	FullReview   float64 `json:"full_review,omitempty"`
	BypassReview bool    `json:"bypass_review,omitempty"`
}

type LLMConfig struct {
	Provider  string           `json:"provider,omitempty"`
	Model     string           `json:"model,omitempty"`
	RateLimit *RateLimitConfig `json:"rate_limit,omitempty"`
}

type RateLimitConfig struct {
	RPD   int `json:"rpd,omitempty"`
	Burst int `json:"burst,omitempty"`
}

type ReviewLevel string

const (
	ReviewAutoApprove ReviewLevel = "auto_approve"
	ReviewQuick       ReviewLevel = "quick_review"
	ReviewFull        ReviewLevel = "full_review"
	ReviewFlagged     ReviewLevel = "flagged"
)

type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type ConversationMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content"`
	MessageID  string           `json:"message_id,omitempty"`
	Timestamp  string           `json:"timestamp,omitempty"`
	ToolCalls  []ToolCallRecord `json:"tool_calls,omitempty"`
	GateAction *GateAction      `json:"gate_action,omitempty"`
}

type ToolCallRecord struct {
	ToolID     string `json:"tool_id"`
	ToolName   string `json:"tool_name"`
	Args       string `json:"args"`
	Result     string `json:"result"`
	DurationMs int64  `json:"duration_ms"`
	Success    bool   `json:"success"`
}

type GateAction struct {
	PermissionID string `json:"permission_id"`
	Decision     string `json:"decision"`
	Timestamp    string `json:"timestamp"`
	Title        string `json:"title"`
}

type AgentTemplate struct {
	ID                     string            `json:"id"`
	Name                   string            `json:"name"`
	Version                string            `json:"version"`
	Description            string            `json:"description"`
	Model                  string            `json:"model"`
	DataSources            []string          `json:"data_sources"`
	Credentials            []string          `json:"credentials"`
	Strategy               string            `json:"sandbox_strategy"`
	Retention              string            `json:"artifact_retention"`
	Params                 json.RawMessage   `json:"params,omitempty"`
	Examples               []string          `json:"examples,omitempty"`
	Path                   string            `json:"-"`
	Triggers               []TriggerConfig   `json:"triggers,omitempty"`
	PoolSize               int               `json:"pool_size,omitempty"`
	Delivery               *DeliveryConfig   `json:"delivery,omitempty"`
	ConfidenceThresholds   *ConfidenceConfig `json:"confidence_thresholds,omitempty"`
	CredentialRequirements []string          `json:"credentials_required,omitempty"`
	Connectors             []string          `json:"connectors,omitempty"` // catalog MCP servers its agents may call (besides built-ins)
	CronExpr               string            `json:"cron_expr,omitempty"`
	CronTimezone           string            `json:"cron_timezone,omitempty"`
	CronParams             json.RawMessage   `json:"cron_params,omitempty"`
	LLMConfig              *LLMConfig        `json:"llm,omitempty"`
	DefaultPrompt          string            `json:"default_prompt,omitempty"`
	EgressAllow            []string          `json:"egress_allow,omitempty"`
	ActivityTimeout        string            `json:"activity_timeout,omitempty"`     // e.g. "30m"; overrides the role default
	CeilingTimeout         string            `json:"ceiling_timeout,omitempty"`      // e.g. "4h"; wall-clock limit
	IdleTimeoutMinutes     *int              `json:"idle_timeout_minutes,omitempty"` // keep the container this long after a turn; nil/0 = remove at once
	Sandbox                *SandboxSpec      `json:"sandbox,omitempty"`              // the container to run in; nil = the default sandbox
	Deleted                bool              `json:"-"`                              // runtime-only, not persisted
}

// SandboxSpec is the container a template runs in, compiled from a factory
// worker's runner. The zero value is the default sandbox (SANDBOX_IMAGE with
// the default limits).
type SandboxSpec struct {
	Image          string   `json:"image,omitempty"`           // runner.platform.linux.dockerImage; "" = SANDBOX_IMAGE
	RegistrySecret string   `json:"registry_secret,omitempty"` // credential name for pulling Image
	CPUs           string   `json:"cpus,omitempty"`            // instanceShape.vcpus; capped by MAX_SANDBOX_CPUS
	Memory         string   `json:"memory,omitempty"`          // instanceShape.memoryGb as "<n>g"; capped by MAX_SANDBOX_MEMORY
	SetupCommands  []string `json:"setup_commands,omitempty"`  // run as root in the working tree before the agent starts
	// BootstrapCommands (runner x-agentorbit) run as root before the git
	// check and the clone, e.g. to install git.
	BootstrapCommands []string `json:"bootstrap_commands,omitempty"`
}

func now() time.Time {
	return time.Now().UTC()
}
