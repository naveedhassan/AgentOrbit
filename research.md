# AgentOrbit v1 Codebase Research

> Generated: 2026-05-29
> Source: `agentorbit/` (v1, as deployed)

---

## 1. File Inventory

### `cmd/orchestrator/main.go`
**Purpose:** Entry point. Loads config, store, templates, manager, OpenCode client, orchestrator, executor, HTTP server. Graceful shutdown on SIGINT/SIGTERM.
**Exported types:** none
**Exported functions:** `main()`
**Dependencies:** `internal` (all)

---

### `internal/types.go`
**Purpose:** All domain types, state constants, terminal-state map.
**Exported types:**
- `ExecutionState` (string)
- `StateReceived`, `StateQueued`, `StateProvisioning`, `StateExecuting`, `StateAwaitingApproval`, `StateCollecting`, `StateDelivering`, `StateCompleted`, `StateRetrying`, `StateTimedOut`, `StateFailed`, `StateDeadLetter`, `StateRejected` (constants)
- `TerminalStates` (map[ExecutionState]bool)
- `User` (struct)
- `Sandbox` (struct)
- `Execution` (struct)
- `StateTransition` (struct)
- `PendingAction` (struct)
- `ChatMessage` (struct)
- `AgentTemplate` (struct)
**Exported functions:** `(ExecutionState) IsTerminal() bool`, `now() time.Time`
**Dependencies:** `encoding/json`, `time`

---

### `internal/config.go`
**Purpose:** Config struct and loader from env vars.
**Exported types:** `Config` (struct)
**Exported functions:** `(Config) SandboxURL(subdomain string) string`, `LoadConfig() (*Config, error)`
**Dependencies:** `fmt`, `os`, `time`

---

### `internal/store.go`
**Purpose:** SQLite database connection, table creation, migrations.
**Exported types:** `Store` (struct)
**Exported functions:** `NewStore(path string) (*Store, error)`, `(*Store) Close() error`, `(*Store) Checkpoint()`, `parseTime(s string) time.Time`
**Dependencies:** `database/sql`, `fmt`, `time`, `modernc.org/sqlite`

---

### `internal/store_execution.go`
**Purpose:** Execution CRUD — create, get, list, update, scan.
**Exported types:** `ErrDuplicateEventID` (sentinel error), `scannable` (interface)
**Exported functions:**
- `(*Store) CreateExecution(ex *Execution) error`
- `(*Store) GetExecution(id string) (*Execution, error)`
- `(*Store) GetByState(state ExecutionState, extra string, args ...any) ([]*Execution, error)`
- `(*Store) ListExecutions(limit int) ([]*Execution, error)`
- `(*Store) GetNonTerminal() ([]*Execution, error)`
- `(*Store) UpdateExecution(ex *Execution) error`
- `scanExecution(row scannable) (*Execution, error)`
- `parseTimePtr(s string) *time.Time`
- `pendingActionJSON(a *PendingAction) string`
- `artifactListJSON(a []string) string`
- `timePtrFormat(t *time.Time) string`
**Dependencies:** `store.go` (uses `s.db`), `types.go` (Execution, ExecutionState, PendingAction)

---

### `internal/store_sandbox.go`
**Purpose:** Sandbox CRUD — create, get by ID/user/subdomain, list idle, delete.
**Exported functions:**
- `(*Store) CreateSandbox(sb *Sandbox) error`
- `(*Store) GetSandbox(id string) (*Sandbox, error)`
- `(*Store) GetSandboxByUserID(userID string) (*Sandbox, error)`
- `(*Store) GetSandboxBySubdomain(subdomain string) (*Sandbox, error)`
- `(*Store) UpdateSandboxStatus(id, status string) error`
- `(*Store) UpdateSandboxLastActive(id string) error`
- `(*Store) ListIdleSandboxes(timeout time.Duration) ([]*Sandbox, error)`
- `(*Store) DeleteSandbox(id string) error`
- `scanSandbox(row scannable) (*Sandbox, error)`
- `(*Store) listSandboxRows(...) ([]*Sandbox, error)`
**Dependencies:** `store.go`, `types.go` (Sandbox), `database/sql`, `time`

---

### `internal/store_log.go`
**Purpose:** State transition log insert/query.
**Exported functions:**
- `(*Store) InsertStateLog(executionID string, from, to ExecutionState, reason string) error`
- `(*Store) GetStateLog(executionID string) ([]*StateTransition, error)`
**Dependencies:** `store.go`, `types.go` (StateTransition, ExecutionState)

---

### `internal/store_user.go`
**Purpose:** User create and lookup by session token.
**Exported functions:**
- `(*Store) CreateUser(id, sessionToken string) error`
- `(*Store) GetUserBySession(token string) (*User, error)`
**Dependencies:** `store.go`, `types.go` (User), `database/sql`

---

### `internal/orchestrator.go`
**Purpose:** Core orchestration logic — state machine transitions, execution lifecycle, Docker container management, OpenCode session management, artifact collection.
**Exported types:** `Orchestrator` (struct)
**Exported functions:**
- `NewOrchestrator(store, manager, opencode, templates, cfg) *Orchestrator`
- `(*Orchestrator) transition(ex, to, reason, opts) error`
- `(*Orchestrator) handleExecutionError(ex, err)`
- `(*Orchestrator) provisionAndExecute(ctx, ex)`
- `(*Orchestrator) buildPrompt(ex) string`
- `(*Orchestrator) collectArtifacts(id) []string`
- `(*Orchestrator) collectOutput(ctx, oc, addr, sessionID, postResp) (json.RawMessage, json.RawMessage)`
- `(*Orchestrator) cleanupContainer(ex)`
- `(*Orchestrator) SubmitExecution(ex) error`
- `isRetryable(err) bool`
- `(*Orchestrator) backoffDuration(attempt) time.Duration`
- `normalizeChatLog(msgs) []ChatMessage`
**Dependencies:** `store.go`, `manager.go`, `opencode.go`, `templates.go`, `config.go`, `types.go`, `context`, `encoding/json`, `fmt`, `log`, `math`, `os`, `path/filepath`, `strings`, `sync`, `time`, `github.com/google/uuid`

---

### `internal/manager.go`
**Purpose:** Docker container lifecycle — create, stop, force-remove, inspect, build image, init shared templates.
**Exported types:** `Manager` (struct)
**Exported functions:**
- `NewManager(image, network, dataRoot, templatesDir, sharedTemplatesDir, sharedTemplatesVol, apiKey, baseURL) *Manager`
- `(*Manager) CreateContainer(name, sandboxPassword, execID, templateID, dataSources) (string, error)`
- `(*Manager) StopContainer(id string) error`
- `(*Manager) ForceRemoveContainer(id string) error`
- `(*Manager) IsRunning(id string) bool`
- `(*Manager) ContainerExists(id string) bool`
- `(*Manager) InitSharedTemplates()`
- `(*Manager) BuildImage(tag, dockerfileDir string) error`
**Dependencies:** `bytes`, `fmt`, `log`, `os`, `os/exec`, `path/filepath`, `strings`

---

### `internal/executor.go`
**Purpose:** Background loop that ticks every 1s — processes queued, retrying, timed-out executions, GC idle sandboxes.
**Exported types:** `Executor` (struct)
**Exported functions:**
- `NewExecutor(o, store, cfg) *Executor`
- `(*Executor) Start()`
- `(*Executor) Stop()`
- `(*Executor) tickLoop(ctx)`
- `(*Executor) tick(ctx)`
- `(*Executor) processQueued(ctx)`
- `(*Executor) processRetrying(ctx)`
- `(*Executor) processGC(ctx)`
- `(*Executor) processTimedOut(ctx)`
**Dependencies:** `orchestrator.go`, `store.go`, `config.go`, `context`, `log`, `time`

---

### `internal/opencode.go`
**Purpose:** HTTP client for the OpenCode server running inside sandbox containers.
**Exported types:** `OpenCodeClient` (struct), `CreateSessionRequest` (struct), `CreateSessionResponse` (struct), `SendMessageRequest` (struct), `MessagePart` (struct), `MessageResponse` (struct), `MessageInfo` (struct), `SessionMessagesResponse` (struct)
**Exported functions:**
- `NewOpenCodeClient(password string) *OpenCodeClient`
- `(*OpenCodeClient) doRequest(ctx, method, url, body) (*http.Response, error)`
- `(*OpenCodeClient) WaitForReady(ctx, addr, timeout) error`
- `(*OpenCodeClient) CreateSession(ctx, addr, title) (string, error)`
- `(*OpenCodeClient) SendMessage(ctx, addr, sessionID, prompt) (json.RawMessage, error)`
- `(*OpenCodeClient) GetMessages(ctx, addr, sessionID) ([]SessionMessagesResponse, error)`
**Dependencies:** `bytes`, `context`, `encoding/json`, `fmt`, `io`, `net/http`, `time`

---

### `internal/server.go`
**Purpose:** HTTP server — login, dashboard, API (invoke, executions, templates), sandbox reverse proxy.
**Exported types:** `Server` (struct), `invokeRequest` (struct)
**Exported functions:**
- `NewServer(cfg, store, orch, tmpls, mgr) *Server`
- `(*Server) registerRoutes()`
- `(*Server) ServeHTTP(w, r)`
- `(*Server) handleLogin(w, r)`
- `(*Server) handleInvoke(w, r)`
- `(*Server) handleExecutions(w, r)`
- `(*Server) handleListTemplates(w, r)`
- `(*Server) handleDashboard(w, r)`
- `(*Server) handleSandboxProxy(w, r, subdomain)`
- `(*Server) requireAuth(next) http.HandlerFunc`
- `(*Server) renderTemplate(w, name, data)`
- `writeJSON(w, status, data)`
- `writeJSONError(w, msg, status)`
- `formatTimePtr(t) string`
**Dependencies:** `store.go`, `orchestrator.go`, `templates.go`, `manager.go`, `config.go`, `types.go`, `bytes`, `context`, `embed`, `encoding/json`, `fmt`, `html/template`, `io`, `log`, `net/http`, `net/http/httputil`, `net/url`, `strconv`, `strings`, `time`, `github.com/google/uuid`

Embedded files: `login.html`, `dashboard.html` (via `//go:embed`)

---

### `internal/recovery.go`
**Purpose:** Startup recovery — finds non-terminal executions and attempts to resume or re-queue them.
**Exported functions:**
- `(*Orchestrator) RecoverOnStartup(ctx) error`
- `(*Orchestrator) recoverExecution(ctx, ex)`
- `(*Orchestrator) recoverProvisioning(ctx, ex)`
- `(*Orchestrator) recoverExecuting(ctx, ex)`
- `(*Orchestrator) resumePolling(ctx, ex, oc, addr) error`
- `(*Orchestrator) recoverCollecting(ctx, ex)`
**Dependencies:** `orchestrator.go` (transition, handleExecutionError, cleanupContainer, collectArtifacts, normalizeChatLog, manager), `store.go`, `types.go`, `context`, `encoding/json`, `fmt`, `log`, `time`

---

### `internal/templates.go`
**Purpose:** Load, list, get, check existence of agent templates from JSON files on disk.
**Exported types:** `TemplateRegistry` (struct)
**Exported functions:**
- `NewTemplateRegistry() *TemplateRegistry`
- `(*TemplateRegistry) LoadTemplates(root) error`
- `loadTemplate(dir) (*AgentTemplate, error)`
- `(*TemplateRegistry) Get(id) *AgentTemplate`
- `(*TemplateRegistry) List() []*AgentTemplate`
- `(*TemplateRegistry) Exists(id) bool`
**Dependencies:** `encoding/json`, `fmt`, `os`, `path/filepath`, `sort`

---

### `internal/orchestrator_test.go`
**Purpose:** Unit tests for backoff duration, retryability, terminal states.
**Dependencies:** `internal`, `testing`, `time`

### `internal/store_test.go`
**Purpose:** Unit tests for execution dedup, GetByState, GetNonTerminal, ListIdleSandboxes.
**Dependencies:** `internal`, `encoding/json`, `os`, `testing`, `time`, `github.com/google/uuid`

---

## 2. Type Map

### `User`

| Field | Type | JSON tag | Read by | Written by |
|-------|------|----------|---------|------------|
| ID | string | `id` | store_user.go:18 (GetUserBySession scan), server.go:376 (auth context) | store_user.go:7 (CreateUser), server.go:102 |
| SessionToken | string | `session_token` | store_user.go:18 (scan) | store_user.go:7 (CreateUser), server.go:103 |
| CreatedAt | time.Time | `created_at` | store_user.go:28 (parsed) | store_user.go:7 (CreateUser), server.go:104 |

### `Sandbox`

| Field | Type | JSON tag | Read by | Written by |
|-------|------|----------|---------|------------|
| ID | string | `id` | store_sandbox.go:26 (scan), server.go:327, orchestrator.go:344, recovery.go:49-56, executor.go:103-104 | orchestrator.go:161-172 (provisionAndExecute) |
| UserID | string | `user_id` | store_sandbox.go:34-36 (scan, nullable) | orchestrator.go:163 (empty string in provisionAndExecute) |
| Subdomain | string | `subdomain` | store_sandbox.go:26 (scan), server.go:316 (proxy lookup) | orchestrator.go:164 (prefix `sx-` + first 8 chars of exec ID) |
| ContainerID | string | `container_id` | store_sandbox.go:26 (scan), server.go:322 (IsRunning), server.go:329 (proxy target), executor.go:103, recovery.go:52, 84, 90 | orchestrator.go:165, manager.go:70 (docker create returns container ID) |
| TemplateID | string | `template_id` | store_sandbox.go:26 (scan) | orchestrator.go:166 |
| Password | string | `password` | store_sandbox.go:26 (scan), recovery.go:96 | orchestrator.go:140 (uuid), orchestrator.go:167 |
| Status | string | `status` | store_sandbox.go:26 (scan), store_sandbox.go:98 (ListIdleSandboxes WHERE status='running') | orchestrator.go:168 ("running"), executor.go:104 ("stopped") |
| LastActive | time.Time | `last_active` | store_sandbox.go:38 (scan), store_sandbox.go:98 (WHERE comparison) | orchestrator.go:169, store_sandbox.go:86 (UpdateSandboxLastActive) |
| CreatedAt | time.Time | `created_at` | store_sandbox.go:38 (scan) | orchestrator.go:170 |

### `Execution`

| Field | Type | JSON tag | Read by (api) | Written by |
|-------|------|----------|---------------|------------|
| ID | string | `id` | All store queries (primary key) | orchestrator.go:162 (uuid), server.go:162 |
| EventID | string | `event_id` | store_execution.go:48 (GetExecution) | server.go:157-160 (from idempotency-key or uuid) |
| TriggerType | string | `trigger_type` | store_execution.go:48 | server.go:165 ("api") |
| TriggerSource | string | `trigger_source` | store_execution.go:48 | server.go:166 (user input, defaults "api") |
| TemplateID | string | `template_id` | All store queries | server.go:167 (from invoke request) |
| State | ExecutionState | `state` | All store queries; server.go:238 (api response) | transition() in orchestrator.go:46 |
| Attempt | int | `attempt` | store_execution.go:48 | transition() when opts.Attempt != 0; server.go:169 (initial 1) |
| MaxAttempts | int | `max_attempts` | store_execution.go:48 | server.go:170 (cfg.MaxAttempts) |
| SandboxID | string | `sandbox_id,omitempty` | store_execution.go:48 | orchestrator.go:178 (after container created) |
| SessionID | string | `session_id,omitempty` | store_execution.go:48 | orchestrator.go:203 (after CreateSession) |
| Params | json.RawMessage | `params,omitempty` | store_execution.go:200 | server.go:171 (from invoke request body) |
| RawEvent | json.RawMessage | `raw_event,omitempty` | store_execution.go:201 | **Never explicitly set in code** |
| PendingAction | *PendingAction | `pending_action,omitempty` | store_execution.go:207-208 (unmarshal) | **Never explicitly set in v1 code** |
| ReviewDecision | string | `review_decision,omitempty` | store_execution.go:48 | **Never explicitly set in v1 code** |
| Confidence | float64 | `confidence,omitempty` | store_execution.go:48 | **Never explicitly set in v1 code** |
| Output | json.RawMessage | `output,omitempty` | store_execution.go:202; server.go:243 (string output) | orchestrator.go:240-244 (collectOutput result) |
| ChatLog | json.RawMessage | `chat_log,omitempty` | store_execution.go:203; server.go:232-233 (unmarshal for dashboard) | orchestrator.go:240-244 (normalizeChatLog result) |
| Artifacts | []string | `artifacts,omitempty` | store_execution.go:210-211 (unmarshal) | orchestrator.go:240 (collectArtifacts result) |
| Error | string | `error,omitempty` | store_execution.go:204 | handleExecutionError via transition opts |
| CreatedAt | time.Time | `created_at` | store_execution.go:213 | server.go:172 (now()) |
| UpdatedAt | time.Time | `updated_at` | store_execution.go:214 | transition() in orchestrator.go:47 (always set to now()) |
| StartedAt | *time.Time | `started_at,omitempty` | store_execution.go:215 | orchestrator.go:179-181 (after container created) |
| CompletedAt | *time.Time | `completed_at,omitempty` | store_execution.go:216 | transition() when to.IsTerminal() at orchestrator.go:49 |
| NextRetryAt | *time.Time | `next_retry_at,omitempty` | store_execution.go:217 | handleExecutionError / processTimedOut |

### `StateTransition`

| Field | Type | JSON tag |
|-------|------|----------|
| ID | int64 | `id` |
| ExecutionID | string | `execution_id` |
| FromState | ExecutionState | `from_state` |
| ToState | ExecutionState | `to_state` |
| Reason | string | `reason` |
| Timestamp | time.Time | `timestamp` |

### `PendingAction`

| Field | Type | JSON tag |
|-------|------|----------|
| Tool | string | `tool` |
| Args | json.RawMessage | `args` |
| AgentDraft | string | `agent_draft` |
| GatedAt | time.Time | `gated_at` |
| ExpiresAt | time.Time | `expires_at` |

### `ChatMessage`

| Field | Type | JSON tag |
|-------|------|----------|
| Role | string | `role` |
| Content | string | `content` |

### `AgentTemplate`

| Field | Type | JSON tag |
|-------|------|----------|
| ID | string | `id` |
| Name | string | `name` |
| Version | string | `version` |
| Description | string | `description` |
| Model | string | `model` |
| DataSources | []string | `data_sources` |
| Credentials | []string | `credentials` |
| Strategy | string | `sandbox_strategy` |
| Retention | string | `artifact_retention` |
| Path | string | `-` (not serialized) |

### `Config`

| Field | Type | Source |
|-------|------|--------|
| BaseDomain | string | `BASE_DOMAIN` (required) |
| Scheme | string | `SCHEME` (default: "http") |
| ExternalPort | string | `EXTERNAL_PORT` (default: "8080") |
| SharedPassword | string | `SHARED_PASSWORD` (required) |
| ListenAddr | string | `LISTEN_ADDR` (default: ":8080") |
| DBPath | string | `DB_PATH` (default: "/data/orchestrator.db") |
| SandboxImage | string | `SANDBOX_IMAGE` (default: "af-sandbox:latest") |
| DockerNetwork | string | `DOCKER_NETWORK` (default: "af-network") |
| OpenRouterAPIKey | string | `OPENROUTER_API_KEY` (required) |
| OpenRouterBaseURL | string | `OPENROUTER_BASE_URL` (default: "https://openrouter.ai/api/v1") |
| TemplatesDir | string | `TEMPLATES_DIR` (default: "/data/templates") |
| SharedTemplatesDir | string | `SHARED_TEMPLATES_DIR` (default: "") |
| SharedTemplatesVolume | string | `SHARED_TEMPLATES_VOLUME` (default: "") |
| DataRoot | string | `DATA_ROOT` (default: "/data") |
| ExecutionTimeout | time.Duration | hardcoded: 15m |
| IdleTimeout | time.Duration | hardcoded: 30m |
| GCInterval | time.Duration | hardcoded: 60s |
| MaxConcurrentProvisions | int | hardcoded: 5 |
| MaxAttempts | int | hardcoded: 3 |
| InitialBackoff | time.Duration | hardcoded: 5s |
| MaxBackoff | time.Duration | hardcoded: 5m |
| BackoffMultiplier | float64 | hardcoded: 3.0 |

---

## 3. State Machine Trace

### All 13 states and transitions:

```
received → queued          (SubmitExecution -> transition to "queued")
queued   → provisioning    (provisionAndExecute -> transition to "provisioning")
queued   → queued          (recoverExecution for queued: no-op)
queued   → retrying        (processRetrying moves retrying → queued, not queued → retrying)
                           Actually: retrying → queued (processRetrying transitions retrying to queued when backoff elapsed)

provisioning → executing   (provisionAndExecute, after docker container created + sandbox saved)
provisioning → queued      (recoverProvisioning -> re-queues)
provisioning → retrying    (handleExecutionError if docker fails, attempt < max)
provisioning → failed      (handleExecutionError if non-retryable)
provisioning → dead_letter (handleExecutionError if max attempts exceeded)
provisioning → timed_out   (would transition via processTimedOut, but processTimedOut queries for StateExecuting)

executing   → collecting   (provisionAndExecute, after SendMessage succeeds)
executing   → timed_out    (processTimedOut -> transition)
executing   → retrying     (processTimedOut -> transition when timed_out + attempt < max)
executing   → dead_letter  (processTimedOut -> transition when timed_out + max exceeded)
executing   → queued       (recoverExecuting -> recoverProvisioning -> re-queues)
executing   → failed       (handleExecutionError)
executing   → dead_letter  (handleExecutionError)
executing   → retrying     (handleExecutionError)

collecting  → delivering   (provisionAndExecute, after collectOutput + collectArtifacts)
collecting  → completed    (recoverCollecting skips delivering? No, goes collecting -> delivering -> completed)
collecting  → delivering   (recoverCollecting -> transition to delivering, then -> completed)

delivering  → completed    (provisionAndExecute, after delivering transition)
delivering  → (no recovery case for delivering alone; recoverCollecting handles both collecting and delivering)

retrying    → queued       (processRetrying, after backoff elapsed)
retrying    → (no direct recovery action; stays retrying)

received    → (no direct recovery action; stays received)
```

### `transition()` call sites and locking:

| Call site | File:Line | Lock held? | Side effect following transition |
|-----------|-----------|-----------|----------------------------------|
| SubmitExecution | orchestrator.go:354 | **NO** | None — just writes to DB |
| provisionAndExecute (→ provisioning) | orchestrator.go:149 | **NO** | Continues to CreateContainer |
| provisionAndExecute (→ executing w/ sandbox) | orchestrator.go:181 | **NO** | Creates sandbox record, starts opencode client |
| provisionAndExecute (→ executing w/ session) | orchestrator.go:204 | **NO** | Sends message to agent |
| provisionAndExecute (→ collecting) | orchestrator.go:227 | **NO** | Collects output and artifacts |
| provisionAndExecute (→ delivering) | orchestrator.go:240 | **NO** | Transitions to completed next |
| provisionAndExecute (→ completed) | orchestrator.go:248 | **NO** | Cleans up container |
| handleExecutionError (→ retrying) | orchestrator.go:100 | **NO** | Cleans up container |
| handleExecutionError (→ failed) | orchestrator.go:106 | **NO** | Cleans up container |
| handleExecutionError (→ dead_letter) | orchestrator.go:111 | **NO** | Cleans up container |
| processRetrying (→ queued) | executor.go:84 | **NO** | None |
| processTimedOut (→ timed_out) | executor.go:119 | **NO** | Cleans up container; may transition again to retrying/dead_letter |
| processTimedOut (→ retrying) | executor.go:128 | **NO** | None |
| processTimedOut (→ dead_letter) | executor.go:134 | **NO** | None |
| recoverProvisioning (→ queued) | recovery.go:58 | **NO** | None |
| resumePolling (→ collecting) | recovery.go:139 | **NO** | Continues to transition delivering, completed |
| resumePolling (→ delivering) | recovery.go:143 | **NO** | Continues to transition completed |
| resumePolling (→ completed) | recovery.go:146 | **NO** | Cleans up container |
| recoverCollecting (→ delivering) | recovery.go:156 | **NO** | Continues to transition completed, cleanup |
| recoverCollecting (→ completed) | recovery.go:159 | **NO** | Cleans up container |

**Key finding:** `transition()` is called from multiple goroutines concurrently:
- `provisionAndExecute` is launched as a goroutine from `processQueued` (executor.go:69)
- `processRetrying` runs in the tick loop (same goroutine as tick)
- `processTimedOut` runs in the tick loop
- `RecoverOnStartup` runs in main goroutine before executor starts
- **There is NO mutex protecting the execution record.** The `Orchestrator.mu` (`sync.Mutex`) exists (orchestrator.go:26) but is **never acquired anywhere** in the codebase.

This means concurrent goroutines can call `transition()` on the same `Execution` pointer simultaneously, causing:
1. Lost updates (last writer wins, overwriting intermediate changes)
2. Race conditions on state checks (read the state, transition to new state, but another goroutine already moved it)
3. The `Store.UpdateExecution` and `Store.InsertStateLog` may interleave

### `StateTimedOut` note:
`StateTimedOut` is not in `TerminalStates` (types.go:26-31). It's used as an intermediate state in `processTimedOut` — the function transitions to `StateTimedOut`, then immediately transitions again to either `StateRetrying` or `StateDeadLetter`. This means `StateTimedOut` is always transient and should never persist. But the code does `cleanupContainer(ex)` between the two transitions (executor.go:122), which could race if a retry transition happens concurrently.

---

## 4. Docker Integration

### Container creation (`manager.go:CreateContainer`, line 37-75)

**Docker command built:**
```
docker run -d \
  --name sb-{executionID} \
  --network {cfg.DockerNetwork} \
  --restart no \
  -e OPENROUTER_API_KEY={apiKey} \
  -e OPENROUTER_BASE_URL={baseURL} \
  -e OPENCODE_SERVER_PASSWORD={sandboxPassword} \
  -e TEMPLATE_ID={templateID} \
  -v sessions:/home/agent/.local/share \
  -v artifacts:/home/agent/output \
  [-v kb:/home/agent/knowledge-base:ro] \   # if dataSources includes /home/agent/knowledge-base
  [-v {sharedTemplatesVol}:/home/agent/.templates:ro] \  # if sharedTemplatesVol != ""
  {SandboxImage}
```

### Container naming pattern:
```
sb-{execution.ID}     where execution.ID is a UUID (from github.com/google/uuid)
```
Example: `sb-3b3c1e2a-7f4d-4b8c-9a1b-2c3d4e5f6a7b`

### How the orchestrator reaches the container:
The orchestrator constructs address as `fmt.Sprintf("%s:4096", containerName)` (orchestrator.go:186, recovery.go:98).
- containerName = `sb-{execution.ID}`
- Port 4096 is exposed by the sandbox Dockerfile (EXPOSE 4096)
- This relies on Docker's embedded DNS on the user-defined bridge network — Docker Compose creates the network `agentorbit_af-network` (docker-compose.yml:35-36), and the orchestrator container is attached to this network (docker-compose.yml:33)
- **Yes**, the orchestrator can resolve `sb-{id}` as a hostname via Docker DNS on the `af-network` bridge network

### Network:
- Config default: `"af-network"` (config.go:51)
- docker-compose.yml overrides to: `"agentorbit_af-network"` (the Compose project prefix + network name)
- Created as a bridge network `agentorbit_af-network` with driver bridge (docker-compose.yml:36-37)

### Container lifecycle:
- `docker stop --time 10 {id}` + `docker rm -f {id}` (StopContainer, line 77-84)
- `docker rm -f {id}` (ForceRemoveContainer, line 86-92)
- `docker inspect --format '{{.State.Running}}' {id}` (IsRunning, line 94-99)
- `docker inspect --format '{{.ID}}' {id}` (ContainerExists, line 102-108)
- `docker build -t {tag} {dir}` (BuildImage, line 139-148)

### Shared templates:
- `InitSharedTemplates()` copies files from `templatesDir` to `sharedTemplatesDir` using `os.ReadDir` + `os.ReadFile` + `os.WriteFile` (no Docker cp)
- Mounted into container via named volume: `{sharedTemplatesVol}:/home/agent/.templates:ro`

### Volumes used:
- `sessions` → `/home/agent/.local/share`
- `artifacts` → `/home/agent/output`
- `kb` → `/home/agent/knowledge-base` (conditional, read-only)
- `{sharedTemplatesVol}` → `/home/agent/.templates` (conditional, read-only)

### Sandbox subdomain naming:
`"sx-" + ex.ID[:8]` (orchestrator.go:164) — first 8 characters of the execution UUID.
Example: `sx-3b3c1e2a`

### Docker socket:
The orchestrator container mounts `/var/run/docker.sock` (docker-compose.yml:13), giving it Docker-in-Docker capability via the host's Docker daemon.

---

## 5. OpenCode API Surface

### Base URL format:
```
http://{containerAddr}/...
```
where `containerAddr` = `"{containerName}:4096"` = `"sb-{execID}:4096"`

### Endpoints called:

#### 1. Health Check
```
GET /global/health
```
- Used by: `WaitForReady`
- Expected status: 200 OK (polled every 500ms)
- Auth: Basic auth (`opencode`:`{password}`)

#### 2. Create Session
```
POST /session
```
- Request body: `{"title": "execution-{execID}"}` (CreateSessionRequest)
- Response: `{"id": "session-uuid-string"}` (CreateSessionResponse)
- Used by: `CreateSession` (opencode.go:70-93)

#### 3. Send Message
```
POST /session/{sessionID}/message
```
- Request body: `{"parts": [{"type": "text", "text": "{prompt}"}]}` (SendMessageRequest)
- Response: has `info.id` and `parts[]` (MessageResponse shape)
- Uses a **separate** http.Client with 5-minute timeout (opencode.go:128-130)
- Returns `json.RawMessage` — the caller parses it
- Used by: `SendMessage` in `provisionAndExecute` (orchestrator.go:215)
- **Blocking**: the call blocks for up to 5 minutes (the http.Client timeout) while OpenCode processes the message. It returns the full response once the agent finishes.
- **Not streaming**: reads the entire response body with `io.ReadAll` (opencode.go:137)

#### 4. Get Messages (Poll Session)
```
GET /session/{sessionID}/message
```
- Request: empty body, Basic auth
- Response: `[{"info": {"id": "...", "role": "..."}, "parts": [{"type": "text", "text": "..."}]}]`
- Used by: `GetMessages` (opencode.go:154-173)
- Response type: `[]SessionMessagesResponse`
- Used in:
  - `collectOutput` (orchestrator.go:327) — called once after SendMessage completes
  - `resumePolling` (recovery.go:123) — polled every 2s during recovery

### SessionState / PollSession details:
- **There is no `PollSession` function** in the codebase. The pattern is:
  1. `SendMessage` blocks until response (up to 5 min)
  2. Then `GetMessages` is called once to fetch the full chat log
- **There is no "gated" or "permission_pending" status** exposed by this API surface
- The `MessageInfo` struct only has `ID` and `Role` — no status/gating field
- There is no polling loop in normal execution; polling only happens in recovery (`resumePolling`)

### CollectOutput flow:
1. SendMessage returns a response with `info.id` and `parts[]`
2. If the response has a message ID, it calls `GetMessages` to fetch the full conversation
3. `normalizeChatLog` converts `[]SessionMessagesResponse` → `[]ChatMessage`
4. Both `output` (the response parts) and `chatLog` (the full conversation) are stored on the execution

### Auth:
Every request uses `BasicAuth("opencode", password)`. The password is a UUID generated per-sandbox (orchestrator.go:140).

---

## 6. Reverse Proxy

### Request routing (`server.go:ServeHTTP`, line 65-86):
```go
host := strings.Split(r.Host, ":")[0]
```
- If host == `BaseDomain` or `localhost` or `127.0.0.1` → serve local routes (login, dashboard, API)
- If host ends with `.{BaseDomain}` → extract subdomain and proxy to sandbox
- Otherwise → 404

### Subdomain extraction:
`server.go:78`: `subdomain := strings.TrimSuffix(host, "."+s.cfg.BaseDomain)`

Example: `sx-3b3c1e2a.lvh.me` → subdomain = `sx-3b3c1e2a`

### Container address resolution:
`server.go:316`: `sb, err := s.store.GetSandboxBySubdomain(subdomain)`
- Looks up sandbox by subdomain in SQLite
- Gets `sb.ContainerID` (not the container name — this is the Docker container ID hash)
- `server.go:329`: `targetURL, _ := url.Parse(fmt.Sprintf("http://%s:4096", sb.ContainerID))`
- **Uses `ContainerID` (the Docker hash like `a1b2c3d4e5f6`)**, NOT the container name (`sb-{uuid}`)
- This works because Docker DNS also resolves container IDs on the user-defined bridge network (but container IDs are long hashes)

### Headers set/modified:
- `Rewrite` (httputil.ProxyRequest, line 331-334):
  - `pr.SetURL(targetURL)` — rewrites to `http://{containerID}:4096`
  - `pr.Out.Host = pr.In.Host` — preserves the original Host header
- `ModifyResponse` (line 335-361):
  - Only applies to `text/html` responses
  - Injects a CSP `nonce` into the Content-Security-Policy header
  - Injects two `<script>` tags before `</body>`:
    1. `modelScript`: Sets a default model in localStorage (`claude-sonnet-latest` via OpenRouter) if none configured
    2. `errScript`: Hides the "Something went wrong" error screen using MutationObserver
  - Updates `Content-Length` header

### Container name vs ContainerID confusion:
- `provisionAndExecute` stores `containerID` (from `docker run` output) in `Sandbox.ContainerID` (orchestrator.go:165)
- `cleanupContainer` references the container by name `sb-{execID}` (orchestrator.go:338-339)
- `recoverProvisioning` references containers both by name `sb-{execID}` (recovery.go:46) and by `sandbox.ContainerID` (recovery.go:52-53)
- The reverse proxy references `sb.ContainerID` (which is the Docker container hash, not the name)
- This inconsistency works because Docker accepts both name and ID for most operations

### Sandbox still running check:
`server.go:322`: `s.manager.IsRunning(sb.ContainerID)` — checks via `docker inspect`

---

## 7. Executor Loop

### Overview:
Background goroutine launched by `Executor.Start()` (executor.go:29)
Runs `e.tick(ctx)` every 1 second (executor.go:40-51)

### tick() function (executor.go:53-58):
```go
func (e *Executor) tick(ctx context.Context) {
    e.processQueued(ctx)
    e.processRetrying(ctx)
    e.processTimedOut(ctx)
    e.processGC(ctx)
}
```

### processQueued (executor.go:60-74):
1. Queries `GetByState(StateQueued, "")` — all queued executions
2. For each execution, attempts to acquire `provisionSem` (buffered chan, cap = `MaxConcurrentProvisions` = 5)
3. On success, launches `go e.orchestrator.provisionAndExecute(ctx, ex)` as a new goroutine
4. On failure (semaphore full), returns immediately (remaining queued executions wait for next tick)
5. **No limit on how many goroutines are spawned per tick** — up to 5 can be launched per tick (until semaphore blocks)

### processRetrying (executor.go:76-88):
1. Queries `GetByState(StateRetrying, "next_retry_at <= ? AND next_retry_at != ''", now)` — retries whose backoff has elapsed
2. For each, transitions to `StateQueued` (clearing `NextRetryAt`)
3. **No goroutines spawned** — runs synchronously in the tick goroutine

### processTimedOut (executor.go:111-139):
1. Queries `GetByState(StateExecuting, "COALESCE(NULLIF(started_at,''), updated_at) <= ?", cutoff)` — executing executions past the 15-min timeout
2. For each:
   - Transitions to `StateTimedOut`, sets error
   - Calls `cleanupContainer(ex)` — this runs **docker stop/rm** and **DeleteSandbox** synchronously
   - If `attempt < maxAttempts`: transitions to `StateRetrying` (increments attempt, sets backoff)
   - Else: transitions to `StateDeadLetter`
3. **Two transitions happen sequentially** (StateTimedOut → StateRetrying or StateDeadLetter)

### processGC (executor.go:90-109):
1. Rate-limited: runs every `GCInterval` (60s)
2. Calls `ListIdleSandboxes(IdleTimeout)` where idle = `status='running' AND last_active < cutoff AND no non-terminal executions`
3. For each idle sandbox: calls `StopContainer` (docker stop + rm) and updates status to `"stopped"`
4. **No goroutines spawned** — runs synchronously

### Concurrency model:
- The tick loop runs in a single goroutine
- `provisionAndExecute` is spawned as new goroutines (up to 5 concurrent via semaphore)
- `processTimedOut` and `processGC` can run concurrently with `provisionAndExecute` goroutines
- `processRetrying` can modify execution state (transition to queued) concurrently with `provisionAndExecute` which may also try to transition
- **No mutex is ever acquired** (`Orchestrator.mu` is declared but never used)

### GC pattern (even if broken/unwired?):
The GC is wired and active. It runs every `GCInterval` (60s) and:
1. Finds idle sandboxes (`ListIdleSandboxes` SQL query)
2. Calls `docker stop --time 10` + `docker rm -f` on each
3. Updates sandbox status to `"stopped"`
4. Logs the count

Note: The `cleanupContainer` function in orchestrator.go (used after execution completes or fails) also deletes the sandbox record. The GC only marks as "stopped" — so there's a pattern inconsistency: execution cleanup deletes, GC marks stopped.

---

## 8. Store Patterns

### Timestamp formatting and comparison:
- Format: `time.RFC3339` = `"2006-01-02T15:04:05Z07:00"` (store.go:11)
- All timestamps stored as TEXT in SQLite
- `now()` returns `time.Now().UTC()` (types.go:118)
- `parseTime(s)` parses with `time.Parse(timeFormat, s)` — **ignores parse errors** (returns zero time) (store.go:133-136)
- `parseTimePtr(s)` returns nil on empty string, else parsed time pointer (store_execution.go:222-228)
- Comparison in queries uses string comparison of RFC3339 format — this works because RFC3339 is lexicographically ordered
- All writes use `time.Format(timeFormat)` and all reads use `parseTime()` / `parseTimePtr()`

### Error handling patterns:
- **Sentinel errors:** `ErrDuplicateEventID` (store_execution.go:11)
- **Wrapped errors:** `fmt.Errorf("context: %w", err)` — used consistently across the codebase
- **Error type:** There is no custom error type; only `testError` in test code
- **SQL errors:** Checked for `sql.ErrNoRows` to return `nil, nil` (not found is not an error) in `scanExecution` and `scanSandbox`
- **Duplicate detection:** String matching on `"UNIQUE constraint"` (store_execution.go:36) — fragile

### DB connection sharing:
- `Store.db` is a `*sql.DB` with `SetMaxOpenConns(1)` (store.go:23)
- This serializes all database access through a single connection
- **This is the implicit serialization mechanism** — even though goroutines call `transition()` concurrently without a mutex, SQLite serializes writes at the connection level via the `sql.DB` connection pool (which has only 1 connection)
- However: `transition()` does read-then-write without any locking, so two goroutines can both read the same state and both write, with the second write overwriting the first

### Transaction patterns:
- **No explicit transactions** are used anywhere in the codebase
- All operations are individual `db.Exec` or `db.Query` calls
- `transition()` does an `UpdateExecution` followed by an `InsertStateLog` — if the first succeeds and the second fails, the state change is persisted but the log is lost
- `processTimedOut` does multiple transitions sequentially with no rollback

### JSON column marshaling/unmarshaling:
- **Params, RawEvent, Output, ChatLog** (json.RawMessage) → stored as TEXT, converted via `string(ex.Params)` on write and `json.RawMessage(string)` on read
- **PendingAction** (*PendingAction) → marshal to JSON via `pendingActionJSON()` (json.Marshal → string), unmarshal via `json.Unmarshal` after checking `pendingAction != ""`
- **Artifacts** ([]string) → same pattern via `artifactListJSON()` and `json.Unmarshal`
- All empty/null values stored as empty string `""`
- No JSON validation at the store layer

### Scanning helpers:
- `scannable` interface (store_execution.go:177-179) with `Scan(dest ...any) error` — implemented by both `*sql.Row` and `*sql.Rows`
- `scanExecution(row scannable)` — scans all columns, handles JSON deserialization, parses timestamps
- `scanSandbox(row scannable)` — scans all columns, handles nullable `user_id`

### PRAGMAs set on connection (store.go:25-36):
- `journal_mode = WAL`
- `synchronous = FULL`
- `wal_autocheckpoint = 1000`
- `foreign_keys = ON`

### Checkpoint:
- `Checkpoint()` runs `PRAGMA wal_checkpoint(TRUNCATE)` — called after cleanup and during recovery

---

## 9. Config Loading

### Env vars and defaults:

| Env var | Default | Required | Type |
|---------|---------|----------|------|
| `BASE_DOMAIN` | — | **YES** | string |
| `SCHEME` | `"http"` | no | string |
| `EXTERNAL_PORT` | `"8080"` | no | string |
| `SHARED_PASSWORD` | — | **YES** | string |
| `LISTEN_ADDR` | `":8080"` | no | string |
| `DB_PATH` | `"/data/orchestrator.db"` | no | string |
| `SANDBOX_IMAGE` | `"af-sandbox:latest"` | no | string |
| `DOCKER_NETWORK` | `"af-network"` | no | string |
| `OPENROUTER_API_KEY` | — | **YES** | string |
| `OPENROUTER_BASE_URL` | `"https://openrouter.ai/api/v1"` | no | string |
| `TEMPLATES_DIR` | `"/data/templates"` | no | string |
| `SHARED_TEMPLATES_DIR` | `""` | no | string |
| `SHARED_TEMPLATES_VOLUME` | `""` | no | string |
| `DATA_ROOT` | `"/data"` | no | string |

### Hardcoded values (not configurable via env):
- `ExecutionTimeout: 15 * time.Minute`
- `IdleTimeout: 30 * time.Minute`
- `GCInterval: 60 * time.Second`
- `MaxConcurrentProvisions: 5`
- `MaxAttempts: 3`
- `InitialBackoff: 5 * time.Second`
- `MaxBackoff: 5 * time.Minute`
- `BackoffMultiplier: 3.0`

### Validation (config.go:68-76):
- Returns error if `BASE_DOMAIN` is empty
- Returns error if `SHARED_PASSWORD` is empty
- Returns error if `OPENROUTER_API_KEY` is empty
- No other validation (ports, durations, URLs are not validated)

### What's missing (that v2 would need):
- **No logging configuration** (log level, format, output destination) — logs go to stderr via `log.Printf`
- **No TLS configuration** (cert paths, TLS mode)
- **No rate limiting configuration**
- **No database migration configuration**
- **No SSE/WebSocket configuration**
- **No CORS configuration**
- **No session timeout/duration configuration** (30-day MaxAge hardcoded in server.go:117)
- **No artifact storage path configuration** — `DataRoot + "/artifacts"` is hardcoded (orchestrator.go:289)
- **No notification/webhook configuration**
- **No multi-tenant/user isolation configuration**

---

## 10. HTML / Dashboard

### Template embedding:
Both `login.html` and `dashboard.html` are embedded at compile time via `//go:embed` directives (server.go:22-26). Templates are parsed once in `init()` (server.go:30-33).

### Routes:
| Path | Method | Auth | Handler | Response |
|------|--------|------|---------|----------|
| `/login` | GET | No | handleLogin | HTML (login page) |
| `/login` | POST | No | handleLogin | Redirect to /dashboard or 401 |
| `/dashboard` | GET | **Yes** | handleDashboard | HTML (dashboard page) |
| `/api/invoke` | POST | **Yes** | handleInvoke | JSON |
| `/api/executions/{id}` | GET | **Yes** | handleExecutions | JSON |
| `/api/templates` | GET | **Yes** | handleListTemplates | JSON |
| `{subdomain}.{baseDomain}` | Any | No | handleSandboxProxy | Proxied HTML/other |

### Dashboard template variables (`handleDashboard`):
```go
map[string]interface{}{
    "Executions": []execInfo{ID, TemplateID, State, Output, Error, CreatedAt, UpdatedAt},
    "Templates":  []tmplInfo{ID, Name, Description},
}
```

- `Executions`: up to 50 most recent, with Output truncated to 120 chars
- `Templates`: all loaded templates from registry

### Login flow:
- POST `/login` validates `SharedPassword`, creates a user record with UUID session token, sets `session_token` cookie (30-day MaxAge, HttpOnly, SameSite=Lax)
- GET `/login` renders the login form

### Auth middleware (`requireAuth`):
- Reads `session_token` cookie
- Looks up user in DB via `GetUserBySession`
- If invalid: redirects to `/login` (for pages) or returns 401 JSON (for API)
- Sets `user` in request context

### API response format:
**Success:** `{"ok": true, "data": {...}}`
**Error:** `{"ok": false, "error": "message"}`

### Invoke endpoint (`/api/invoke`):
- Accepts JSON body with `template_id`, `params` (JSON object), `trigger_source`
- Supports idempotency via `Idempotency-Key` header → maps to `event_id`
- Returns `202 Accepted` with `execution_id`, `state`, `poll` URL
- Duplicate event_id returns the existing execution with `"duplicate": true`

### Execution detail endpoint (`/api/executions/{id}`):
- Returns full execution data including `chat_log` (parsed from JSON), `output` (raw string), `artifacts`, timestamps
- Chat log is optionally parsed (via json.Unmarshal) — may be null

### Dashboard JavaScript features:
- **Invoke form**: Submits to `/api/invoke`, shows toast on success, reloads page after 1.5s
- **Detail modal**: Fetches `/api/executions/{id}`, renders conversation view (chat bubbles) or params/output view
- **Conversation display**: Renders chat messages with role-based alignment (user right, assistant left)
- **Error handling**: Toast notifications, network error handling
- **No polling/auto-refresh**: Page must be manually reloaded to see updated execution states

---

## 11. Sandbox Image Build / Entrypoint

### Dockerfile (`images/sandbox/Dockerfile`, 22 lines)
- **Base image:** `debian:bookworm-slim`
- **Packages installed:** `ca-certificates`, `curl`, `git`, `ripgrep`, `jq`, `unzip`, `bash`
- **User:** Creates non-root `agent` user (no password, no gecos)
- **OpenCode install:** Downloads via `curl -fsSL https://opencode.ai/install | bash /dev/stdin` (always pulls the latest published version at build time)
- **Pre-created directories:**
  - `/home/agent/.config/opencode`
  - `/home/agent/.opencode/skills`
  - `/home/agent/output`
  - `/home/agent/.local/state`
  - `/home/agent/.local/share`
  - `/home/agent/.templates`
- **Files copied into image:**
  - `images/sandbox/opencode.json` → `/home/agent/.config/opencode/opencode.json` (base config — empty `{}`)
  - `templates/.` → `/home/agent/.templates/` (all template directories with their AGENTS.md, opencode.json, etc. are baked into the image)
  - `images/sandbox/entrypoint.sh` → `/entrypoint.sh` (made executable)
- **Port:** `EXPOSE 4096`
- **Entrypoint:** `["/entrypoint.sh"]`

### Entrypoint (`images/sandbox/entrypoint.sh`, 55 lines)
**Environment variables consumed:**
| Var | Default | Purpose |
|-----|---------|---------|
| `TEMPLATE_ID` | `"explorer"` | Selects which template subdirectory under `/home/agent/.templates/` to use for skills/config |
| `OPENROUTER_API_KEY` | *(required)* | API key for OpenRouter provider |
| `OPENROUTER_BASE_URL` | `"https://openrouter.ai/api/v1"` | OpenRouter API base URL |
| `OPENROUTER_MODEL` | `"openrouter/anthropic/claude-haiku-4.5"` | Default model override |
| `OPENCODE_EXPERIMENTAL_OUTPUT_TOKEN_MAX` | `16000` | Output token limit for OpenCode |

**Config generation flow:**
1. Generate base config at `/tmp/opencode-base.json` with heredoc
2. All permissions set to `"allow"`:
   ```json
   {
     "permission": {
       "edit": "allow",
       "write": "allow",
       "bash": { "*": "allow" },
       "read": { "/home/agent/**": "allow", "*": "deny" },
       "glob": { "/home/agent/**": "allow", "*": "deny" },
       "grep": { "/home/agent/**": "allow", "*": "deny" },
       "external_directory": { "/home/agent/**": "allow", "*": "deny" },
       "webfetch": "allow",
       "websearch": "allow"
     }
   }
   ```
3. If template-level `opencode.json` exists at `${SKILLS_PATH}/opencode.json` and is >2 bytes, merge it via `jq -s '.[0] * .[1]'` (deep merge, right-side wins)
4. Substitute placeholders with `sed`:
   - `OPENROUTER_API_KEY_PLACEHOLDER` → `$OPENROUTER_API_KEY`
   - `OPENROUTER_BASE_URL_PLACEHOLDER` → `$OPENROUTER_BASE_URL`
   - `OPENROUTER_MODEL_PLACEHOLDER` → `$OPENROUTER_MODEL`
5. Run `opencode web --hostname 0.0.0.0 --port 4096`

**Key implication:** The permission config generated at runtime has **every permission = `"allow"`**. OpenCode will never block a tool call for approval. No `permission.updated` SSE events will ever fire because no tool evaluation results in `"ask"`.

### Base image `opencode.json` (`images/sandbox/opencode.json`)
Contains only `{}` — no overrides. All configuration is generated at runtime by the entrypoint script.

### Image build process (`Manager.BuildImage`, manager.go:139-148)
```go
docker build -t {tag} {dockerfileDir}
```
Called from Makefile target `sandbox-image` (Makefile:17):
```
docker build -t af-sandbox:latest -f images/sandbox/Dockerfile .
```
The build context is the repository root (so `COPY templates/.` and `COPY images/sandbox/...` resolve correctly).

### Skills path resolution
`SKILLS_PATH="/home/agent/.templates/${TEMPLATE_ID:-explorer}"` (entrypoint.sh:8)
This path is injected into the OpenCode config under `"skills": { "paths": [...] }`. If a template has a `skills/` subdirectory (e.g., `data-analyzer/skills/formatter/`), those skills are available inside the sandbox.

---

## 12. OpenCode Permission Gate API

Source: OpenCode SDK type definitions and official API docs at `opencode.ai/docs/server`. The OpenCode server exposes an OpenAPI 3.1 spec at `http://{host}:{port}/doc`. The v1 AgentOrbit client (`opencode.go`) does not use most of these endpoints.

### Session Status (no "gated" state)
From the SDK types (`types.gen.ts:452-461`):
```typescript
type SessionStatus =
  | { type: "idle" }
  | { type: "retry"; attempt: number; message: string; next: number }
  | { type: "busy" }
```
**There is no `"gated"`, `"permission_pending"`, or `"awaiting_approval"` session status.** When a permission gate is hit, session status remains `"busy"`.

### Permission request events (SSE)
**Endpoint:** `GET /global/event` (SSE stream)

**Event type:** `permission.updated`
```typescript
type Permission = {
  id: string;                    // permissionID (used to respond)
  type: string;                  // e.g. "bash", "edit"
  pattern?: string | string[];   // the pattern that matched, e.g. "rm -rf /"
  sessionID: string;             // which session this belongs to
  messageID: string;             // which message triggered it
  callID?: string;               // tool call ID within the message
  title: string;                 // human-readable description
  metadata: { [key: string]: unknown };
  time: { created: number };     // unix timestamp ms
}
```

**Event type:** `permission.replied`
```typescript
type EventPermissionReplied = {
  type: "permission.replied";
  properties: {
    sessionID: string;
    permissionID: string;
    response: string;  // "once" | "always" | "reject"
  };
}
```

### Respond to permission gate
**Endpoint:** `POST /session/{id}/permissions/{permissionID}`
```
POST /session/{sessionID}/permissions/{permissionID}
Body: { "response": "once" | "always" | "reject" }
Returns: boolean (200) or 400/404
```
- `"once"` — approve this one time
- `"always"` — approve for the remainder of the session (saves the pattern)
- `"reject"` — deny and tell the agent the tool was rejected

### How `POST /session/{id}/message` interacts with permissions
When `POST /session/{id}/message` is sent and the agent hits a tool with `"ask"` permission:
1. The message processing **blocks** (the HTTP request stays open)
2. A `permission.updated` event is pushed to the SSE stream (`/global/event`)
3. A separate client must call `POST /session/{id}/permissions/{permissionID}` to unblock
4. Once approved, the tool executes and message processing continues

If no client responds, the `POST /session/{id}/message` call **hangs indefinitely** (until the provider timeout, typically 5 min).

### What the v1 client does (and doesn't) use
| Endpoint | Used by v1? | In file |
|----------|------------|---------|
| `GET /global/health` | Yes | opencode.go:41-60 (WaitForReady) |
| `POST /session` | Yes | opencode.go:70-93 (CreateSession) |
| `POST /session/{id}/message` | Yes | opencode.go:114-147 (SendMessage) |
| `GET /session/{id}/message` | Yes | opencode.go:154-173 (GetMessages) |
| `GET /global/event` (SSE) | **No** | — |
| `POST /session/{id}/permissions/{permissionID}` | **No** | — |
| `GET /session/status` | **No** | — |
| `POST /session/{id}/abort` | **No** | — |
| `GET /event` (SSE) | **No** | — |

### Why gates never fire in v1
The sandbox entrypoint generates a config with all permissions = `"allow"`. This means the permission evaluation in OpenCode always returns `"allow"` — no `permission.updated` event is ever emitted. The v1 agent never needs to listen to SSE or respond to permission requests.

### v1 `PendingAction` struct vs OpenCode's permission model
The v1 codebase defines `PendingAction` (types.go:91-97) and `StateAwaitingApproval` (types.go:15) but never uses them. OpenCode's actual permission gating works via:
1. SSE events (`permission.updated`) — no REST endpoint to list pending permissions
2. A dedicated respond endpoint (`POST /session/{id}/permissions/{permissionID}`)
3. Session remains `"busy"` while waiting — there is no separate session status

### Relevant OpenCode source files (from `anomalyco/opencode` repo):
- SDK types: `packages/sdk/js/src/gen/types.gen.ts` (auto-generated from OpenAPI spec)
- Permission server handler: `packages/opencode/src/server/routes/session.ts` (routes)
- Permission business logic: `packages/opencode/src/permission/` (evaluation + gating)

---

## Surprising/Inconsistent Patterns & TODOs

1. **Unused mutex**: `Orchestrator.mu` is declared but never locked (orchestrator.go:26). There's no concurrent access protection despite multiple goroutines calling `transition()`.

2. **Two-phase timeout**: `processTimedOut` transitions through `StateTimedOut` as an intermediate state that should never persist, but does `cleanupContainer` between the two transition calls (executor.go:119-137).

3. **ContainerID vs container name**: The reverse proxy uses `sb.ContainerID` (Docker hash) for proxying, while `cleanupContainer` uses `"sb-" + ex.ID` (container name). Both work because Docker accepts both, but it's inconsistent.

4. **ContainerExists check is unused in CreateContainer**: `CreateContainer` calls `ContainerExists(name)` and `ForceRemoveContainer(name)` before creating, but this is defensive — the `--name` flag would fail if a container with that name exists.

5. **collectArtifacts is broken**: `collectArtifacts` reads from `cfg.DataRoot + "/artifacts"` but the sandbox writes to `/home/agent/output` which is mounted as `artifacts` volume. On the host, these artifacts are at the Docker volume path, not under `DataRoot`. The function effectively reads from the wrong directory (orchestrator.go:289, manager.go:49).

6. **Idempotency-Key for dedup but not for the execute path**: The Idempotency-Key is only checked at the API layer. The `provisionAndExecute` and `transition` paths don't check for idempotency.

7. **`StateAwaitingApproval` is defined but never used**: It's a constant in types.go:15 but never assigned to any execution's State.

8. **`PendingAction` is defined but never populated**: The struct exists and is stored in the DB column, but no code ever sets `PendingAction` on an execution.

9. **`ReviewDecision` and `Confidence` are defined but never set**: Columns exist in the DB and struct, but no code writes them.

10. **`RawEvent` is never populated**: The field exists on Execution and is stored in the DB, but nothing sets it.

11. **`Exec.Command("docker", "rm", "-f", id).Run()` silently ignored**: In `StopContainer`, the `docker rm -f` return value is ignored (manager.go:82).

12. **`s.db.Exec` errors in migrations are silently ignored**: In `createTables`, migration `ALTER TABLE` errors are discarded (store.go:127).

13. **`exec.Command("docker", "inspect", ...)` errors return `false`**: Both `IsRunning` and `ContainerExists` silently return false on any error, including Docker daemon connectivity issues.

14. **Template `chat_log` column migration**: The only migration adds the `chat_log` column (store.go:123-124), suggesting it was added after initial deployment.

15. **No context propagation in transition()**: `transition()` doesn't take a context parameter, so it can't be cancelled. However, the underlying `db.Exec` doesn't accept a context either since there's no `ExecContext`.

16. **`s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")` error ignored**: Both in `Close()` and `Checkpoint()`.

17. **1s tick interval may be too fast**: The executor ticks every 1 second, but for most operations (processing queued, timed out, etc.), this means redundant SQL queries.

18. **Container name collision unlikely but possible**: Container name = `"sb-" + execID` where execID is a UUID. Two different executions with the same UUID would collide, but UUIDs are generated with `uuid.New()`.

19. **Sandbox ID only 8 chars**: `uuid.New().String()[:8]` — collisions are possible though unlikely.

20. **OpenCode communication in recovery doesn't transition through `StateExecuting`**: `resumePolling` transitions directly from whatever state the execution was in to `StateCollecting`, bypassing `StateExecuting`.
