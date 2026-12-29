package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type pendingRestore struct {
	containerName string
	containerAddr string
	password      string
	oc            AgentClient
	expiresAt     time.Time
}

type Orchestrator struct {
	store            *Store
	manager          ContainerRuntime
	opencode         *OpenCodeClient
	templates        *TemplateRegistry
	cfg              *Config
	broker           *SSEBroker
	pool             *PoolManager
	deliveryAdapters map[string]DeliveryAdapter
	chatRelay        *ChatRelay

	provisionSem    chan struct{}
	mu              sync.Mutex
	pendingRestores sync.Map // execID -> *pendingRestore

	continueMu map[string]*sync.Mutex

	newAgent AgentClientFactory
	clock    Clock

	// Workstream hooks (nil outside workstreams): onTransition runs after every
	// committed state change, onResumeDone when a resumed turn has ended.
	onTransition func(ex *Execution, to ExecutionState)
	onResumeDone func(execID string)

	// answerWaits: executions whose answered question is being resumed; the
	// resume goroutine closes the channel when its turn ends (answer.go).
	answerWaits sync.Map // execID -> *answerWait
	// resumeNote, when set, adds context (the workstream's PR state) to an answered question's resume message.
	resumeNote func(execID string) string
	// narrator, when set, returns the event hook for an execution's turn (nil for none).
	narrator func(execID string) func(typ, props string)
}

// SetWorkstreamHooks lets the workstream manager follow execution state and
// resumed-turn ends.
func (o *Orchestrator) SetWorkstreamHooks(onTransition func(ex *Execution, to ExecutionState), onResumeDone func(execID string)) {
	o.onTransition, o.onResumeDone = onTransition, onResumeDone
}

func (o *Orchestrator) notifyResumeDone(execID string) {
	o.signalAnswerDone(execID)
	if o.onResumeDone != nil {
		o.onResumeDone(execID)
	}
}

func NewOrchestrator(store *Store, manager ContainerRuntime, opencode *OpenCodeClient, templates *TemplateRegistry, cfg *Config, broker *SSEBroker, pool *PoolManager, deliveryAdapters map[string]DeliveryAdapter, chatRelay *ChatRelay) *Orchestrator {
	// Minimal password for OpenCodeClient — real password is per-sandbox.
	// We create per-sandbox clients in provisionAndExecute.
	_ = opencode

	return &Orchestrator{
		store:            store,
		manager:          manager,
		opencode:         opencode,
		templates:        templates,
		cfg:              cfg,
		broker:           broker,
		pool:             pool,
		deliveryAdapters: deliveryAdapters,
		chatRelay:        chatRelay,
		provisionSem:     make(chan struct{}, cfg.MaxConcurrentProvisions),
		continueMu:       make(map[string]*sync.Mutex),
		newAgent:         defaultAgentClientFactory,
		clock:            realClock{},
	}
}

func (o *Orchestrator) now() time.Time {
	return o.clock.Now().UTC()
}

func (o *Orchestrator) transition(ex *Execution, to ExecutionState, reason string, opts *Execution) error {
	from := ex.State
	prevUpdated := ex.UpdatedAt
	ex.State = to
	ex.UpdatedAt = o.now()
	// Time parked in awaiting_approval does not count toward the ceiling:
	// push the start forward by the wait.
	if from == StateAwaitingApproval && to == StateExecuting && ex.StartedAt != nil && !prevUpdated.IsZero() {
		if wait := ex.UpdatedAt.Sub(prevUpdated); wait > 0 {
			shifted := ex.StartedAt.Add(wait)
			ex.StartedAt = &shifted
		}
	}
	if to.IsTerminal() {
		t := o.now()
		ex.CompletedAt = &t
	}
	if opts != nil {
		if opts.Attempt != 0 {
			ex.Attempt = opts.Attempt
		}
		if opts.Error != "" {
			ex.Error = opts.Error
		}
		if opts.NextRetryAt != nil {
			ex.NextRetryAt = opts.NextRetryAt
		}
		if opts.SandboxID != "" {
			ex.SandboxID = opts.SandboxID
		}
		if opts.SessionID != "" {
			ex.SessionID = opts.SessionID
		}
		if len(opts.Output) > 0 {
			ex.Output = opts.Output
		}
		if len(opts.ChatLog) > 0 {
			ex.ChatLog = opts.ChatLog
		}
		if opts.Artifacts != nil {
			ex.Artifacts = opts.Artifacts
		}
		if opts.StartedAt != nil {
			ex.StartedAt = opts.StartedAt
		}
		if opts.PermissionID != "" {
			ex.PermissionID = opts.PermissionID
		}
		if opts.PendingAction != nil {
			ex.PendingAction = opts.PendingAction
		}
		if opts.Classification != "" {
			ex.Classification = opts.Classification
		}
		if opts.Priority != "" {
			ex.Priority = opts.Priority
		}
		if opts.SessionPath != "" {
			ex.SessionPath = opts.SessionPath
		}
		if len(opts.Conversation) > 0 {
			ex.Conversation = opts.Conversation
		}
	}

	var sandboxID any
	if ex.SandboxID != "" {
		sandboxID = ex.SandboxID
	}
	var sessionID any
	if ex.SessionID != "" {
		sessionID = ex.SessionID
	}

	tx, err := o.store.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	result, err := tx.Exec(
		`UPDATE executions SET
			state = ?, updated_at = ?, completed_at = ?, error = ?, attempt = ?,
			sandbox_id = ?, session_id = ?, output = ?, chat_log = ?, artifacts = ?,
			started_at = ?, next_retry_at = ?,
			permission_id = ?, pending_action = ?,
			session_path = ?, conversation = ?
		 WHERE id = ? AND state = ?`,
		ex.State, ex.UpdatedAt.Format(timeFormat), timePtrFormat(ex.CompletedAt),
		ex.Error, ex.Attempt, sandboxID, sessionID,
		string(ex.Output), string(ex.ChatLog), artifactListJSON(ex.Artifacts),
		timePtrFormat(ex.StartedAt), timePtrFormat(ex.NextRetryAt),
		ex.PermissionID, pendingActionJSON(ex.PendingAction),
		ex.SessionPath, string(ex.Conversation),
		ex.ID, from,
	)
	if err != nil {
		return fmt.Errorf("update exec: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return ErrStateConflict
	}

	switch to {
	case StateCompleted, StateFailed, StateDeadLetter, StateRejected, StateTimedOut, StateRetrying, StateQueued:
		// The resumed turn, if there was one, is over.
		if _, err := tx.Exec(`UPDATE executions SET resume_message = '' WHERE id = ?`, ex.ID); err != nil {
			return fmt.Errorf("clear resume message: %w", err)
		}
	}

	if to == StateExecuting {
		// Silence is measured from the moment the run starts or resumes.
		if _, err := tx.Exec(`UPDATE executions SET last_activity_at = ? WHERE id = ?`,
			ex.UpdatedAt.Format(timeFormat), ex.ID); err != nil {
			return fmt.Errorf("touch activity: %w", err)
		}
	}

	if _, err := tx.Exec(
		`INSERT INTO state_log (execution_id, from_state, to_state, reason, timestamp)
		 VALUES (?, ?, ?, ?, ?)`,
		ex.ID, from, to, reason, o.now().Format(timeFormat),
	); err != nil {
		return fmt.Errorf("log state: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}

	if o.broker != nil {
		o.broker.Publish(ex.ID, to)
	}
	if o.onTransition != nil {
		o.onTransition(ex, to)
	}
	return nil
}

func (o *Orchestrator) handleExecutionError(ex *Execution, err error) {
	log.Printf("execution %s error (attempt %d/%d): %v", ex.ID, ex.Attempt, ex.MaxAttempts, err)
	errStr := err.Error()

	if isRetryable(err) && ex.Attempt < ex.MaxAttempts {
		o.cleanupContainer(ex)
		nextAttempt := ex.Attempt + 1
		backoff := o.backoffDuration(nextAttempt)
		nextRetry := o.now().Add(backoff)
		if terr := o.transition(ex, StateRetrying, "retryable: "+errStr, &Execution{
			Attempt:     nextAttempt,
			NextRetryAt: &nextRetry,
			Error:       errStr,
		}); terr != nil {
			log.Printf("execution %s: transition to retrying failed: %v", ex.ID[:8], terr)
		}
	} else if !isRetryable(err) {
		o.transition(ex, StateFailed, "non-retryable: "+errStr, &Execution{
			Error: errStr,
		})
		if o.chatRelay != nil {
			o.chatRelay.SendToBrowser(ex.ID, ChatClientEvent{
				Type:    "execution_complete",
				Payload: map[string]interface{}{"state": string(StateFailed)},
			})
		}
		o.cleanupContainer(ex)
	} else {
		o.transition(ex, StateDeadLetter, "max attempts exceeded: "+errStr, &Execution{
			Error: errStr,
		})
		if o.chatRelay != nil {
			o.chatRelay.SendToBrowser(ex.ID, ChatClientEvent{
				Type:    "execution_complete",
				Payload: map[string]interface{}{"state": string(StateDeadLetter)},
			})
		}
		o.cleanupContainer(ex)
	}
}

func isRetryable(err error) bool {
	msg := err.Error()
	if strings.Contains(msg, "docker") || strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "timeout") || strings.Contains(msg, "context deadline exceeded") ||
		strings.Contains(msg, "context canceled") {
		return true
	}
	return false
}

func (o *Orchestrator) backoffDuration(attempt int) time.Duration {
	d := float64(o.cfg.InitialBackoff) * math.Pow(o.cfg.BackoffMultiplier, float64(attempt-1))
	if d > float64(o.cfg.MaxBackoff) {
		d = float64(o.cfg.MaxBackoff)
	}
	return time.Duration(d)
}

func (o *Orchestrator) provisionAndExecute(ctx context.Context, ex *Execution) {
	defer func() { <-o.provisionSem }()

	containerName := "sb-" + ex.ID
	sandboxPassword := uuid.New().String()
	sandboxID := uuid.New().String()[:8]

	tmpl := o.templates.Get(ex.TemplateID)
	if tmpl == nil {
		o.handleExecutionError(ex, fmt.Errorf("template not found: %s", ex.TemplateID))
		return
	}

	if tmpl.Strategy == "pool" && o.pool != nil {
		ps, err := o.pool.Acquire(ex.TemplateID, ex.ID)
		if err == nil {
			ex.PoolPS = ps
			containerName = ps.ContainerID
			sandboxPassword = ps.Password
			sandboxID = ps.SandboxID
		} else {
			log.Printf("pool acquire failed for %s: %v, using fresh container", ex.TemplateID, err)
		}
	}

	if err := o.transition(ex, StateProvisioning, "creating container", nil); err != nil {
		log.Printf("transition to provisioning: %v", err)
		return
	}

	var err error
	if ex.PoolPS == nil {
		containerID, containerIP, err := o.manager.CreateContainer(containerName, sandboxPassword, ex.ID, ex.TemplateID, tmpl.DataSources)
		if err != nil {
			o.handleExecutionError(ex, fmt.Errorf("docker: %w", err))
			return
		}
		log.Printf("exec %s: container %s created (id=%s, ip=%s)", ex.ID[:8], containerName, containerID[:12], containerIP)

		sb := &Sandbox{
			ID:          sandboxID,
			UserID:      ex.UserID,
			Subdomain:   "sx-" + ex.ID[:8],
			ContainerID: containerName,
			ContainerIP: containerIP,
			TemplateID:  ex.TemplateID,
			Password:    sandboxPassword,
			Status:      "running",
			LastActive:  o.now(),
			CreatedAt:   o.now(),
		}
		if err := o.store.CreateSandbox(sb); err != nil {
			o.manager.StopContainer(containerID)
			o.handleExecutionError(ex, fmt.Errorf("save sandbox: %w", err))
			return
		}

	}

	ex.SandboxID = sandboxID
	t := o.now()
	ex.StartedAt = &t
	if err := o.transition(ex, StateExecuting, "container running", &Execution{SandboxID: sandboxID}); err != nil {
		return
	}

	oc := o.newAgent(sandboxPassword)
	containerAddr := agentAddr(o.manager, containerName)

	if err := oc.WaitForReady(ctx, containerAddr, 90*time.Second); err != nil {
		o.handleExecutionError(ex, fmt.Errorf("opencode ready: %w", err))
		return
	}
	log.Printf("exec %s: opencode ready at %s", ex.ID[:8], containerAddr)

	<-o.clock.After(2 * time.Second)

	sessionID, err := oc.CreateSession(ctx, containerAddr, "execution-"+ex.ID)
	if err != nil {
		o.handleExecutionError(ex, fmt.Errorf("create session: %w", err))
		return
	}
	log.Printf("exec %s: session %s created", ex.ID[:8], sessionID)

	ex.SessionID = sessionID
	if err := o.transition(ex, StateExecuting, "session created", &Execution{SessionID: sessionID}); err != nil {
		return
	}

	if o.chatRelay != nil {
		o.chatRelay.StartRelay(ex.ID, containerAddr, sandboxPassword, sessionID)
	}

	// For UI chat invocations with no params, park the container and wait for the
	// user's first message. Emit state_change: idle so the browser enables its
	// input and shows the welcome screen (overrides the executing event from the broker).
	if ex.TriggerSource == "invoke" && emptyParams(ex.Params) {
		if o.chatRelay != nil {
			o.chatRelay.SendToBrowser(ex.ID, ChatClientEvent{
				Type:    "state_change",
				Payload: map[string]interface{}{"state": "idle"},
			})
		}
		return
	}

	prompt := o.buildPrompt(ex)

	var resp json.RawMessage
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			<-o.clock.After(time.Duration(attempt) * 500 * time.Millisecond)
		}
		resp, err = o.runAgentWithGates(ctx, oc, containerAddr, sessionID, prompt, ex)
		if err == nil {
			break
		}
		var gateErr *GateError
		if errors.As(err, &gateErr) {
			o.handlePermissionGate(ex, gateErr.Gate)
			return
		}
		log.Printf("exec %s: send message attempt %d: %v", ex.ID[:8], attempt+1, err)
		var turnErr *AgentTurnError
		if errors.As(err, &turnErr) {
			break // the model rejected the turn; sending the same prompt again will not help
		}
	}
	var abortErr *AgentTurnError
	if err != nil && errors.As(err, &abortErr) && abortErr.Name == "MessageAbortedError" {
		// interrupt_agent aborted the turn on purpose. OpenCode reports that as
		// a turn error; it ends the turn, it does not fail the execution.
		log.Printf("exec %s: turn aborted by interrupt", ex.ID[:8])
		resp = json.RawMessage(`{"parts":[{"type":"text","text":"[turn interrupted]"}]}`)
		err = nil
	}
	if err != nil {
		o.handleExecutionError(ex, fmt.Errorf("send message: %w", err))
		return
	}
	log.Printf("exec %s: send message OK (resp len=%d)", ex.ID[:8], len(resp))

	if o.parkIfAsked(ctx, ex, oc, containerAddr, resp) {
		return
	}
	o.completeExecution(ctx, ex, oc, containerAddr, resp)
}

func (o *Orchestrator) rewriteMCPURLs(containerName, templateID string) error {
	tmpl := o.templates.Get(templateID)
	if tmpl == nil {
		return nil
	}
	opencodePath := filepath.Join(tmpl.Path, "opencode.json")
	data, err := os.ReadFile(opencodePath)
	if err != nil {
		return nil
	}

	// Unmarshal into a generic map so all fields (e.g. "instructions") are preserved.
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("parse opencode.json: %w", err)
	}

	rawServers, ok := cfg["mcp"]
	if !ok {
		return nil
	}
	var servers map[string]struct {
		Type string `json:"type"`
		URL  string `json:"url"`
	}
	if err := json.Unmarshal(rawServers, &servers); err != nil || len(servers) == 0 {
		return nil
	}

	proxyBase := "http://orchestrator:8080"
	for svc, server := range servers {
		if server.URL != "" {
			server.URL = proxyBase + "/mcp-proxy/" + svc + "/sse"
			servers[svc] = server
		}
	}

	rewritten, err := json.Marshal(servers)
	if err != nil {
		return fmt.Errorf("marshal mcpServers: %w", err)
	}
	cfg["mcp"] = json.RawMessage(rewritten)

	modified, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal modified config: %w", err)
	}

	if out, err := o.manager.Exec(context.Background(), containerName,
		[]string{"sh", "-c", "cat > /home/agent/.config/opencode/opencode.json"},
		ExecOpts{Stdin: bytes.NewReader(modified)}); err != nil {
		return fmt.Errorf("docker exec write config: %s: %w", strings.TrimSpace(string(out)), err)
	}

	return nil
}

func emptyParams(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	var m map[string]interface{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return false
	}
	return len(m) == 0
}

func (o *Orchestrator) buildPrompt(ex *Execution) string {
	tmpl := o.templates.Get(ex.TemplateID)
	if tmpl == nil {
		return "Execute the task."
	}

	if len(ex.Params) > 0 {
		var params map[string]interface{}
		if json.Unmarshal(ex.Params, &params) == nil && len(params) > 0 {
			if prompt, ok := params["prompt"].(string); ok && prompt != "" {
				if article, ok := params["article"].(string); ok && article != "" {
					return fmt.Sprintf("[Article: %s]\n%s", article, prompt)
				}
				return prompt
			}
			if article, ok := params["article"].(string); ok && article != "" {
				return fmt.Sprintf("Article: %s", article)
			}
			return fmt.Sprintf("Parameters:\n%s", string(ex.Params))
		}
	}
	if tmpl.DefaultPrompt != "" {
		return tmpl.DefaultPrompt
	}
	return "Execute the task."
}

// collectArtifacts lists the files under artifacts/<execution id>, the directory
// the container's /home/agent/output is mounted from.
func (o *Orchestrator) collectArtifacts(execID string) []string {
	entries, err := os.ReadDir(o.cfg.DataRoot + "/artifacts/" + execID)
	if err != nil {
		return nil
	}
	var result []string
	for _, e := range entries {
		result = append(result, filepath.Join(o.cfg.DataRoot, "artifacts", execID, e.Name()))
	}
	return result
}

func normalizeChatLog(msgs []SessionMessagesResponse) []ChatMessage {
	var out []ChatMessage
	for _, m := range msgs {
		role := m.Info.Role
		if role == "" {
			role = "assistant"
		}
		var parts []string
		for _, p := range m.Parts {
			parts = append(parts, p.Text)
		}
		content := strings.Join(parts, "\n")
		out = append(out, ChatMessage{Role: role, Content: content})
	}
	return out
}

func (o *Orchestrator) collectOutput(ctx context.Context, oc AgentClient, containerAddr, sessionID string, postResp json.RawMessage, ex *Execution) (json.RawMessage, json.RawMessage) {
	// SendMessage returns an async ACK — wait for the agent to actually reply.
	msgs, _ := oc.WaitForAssistantReply(ctx, containerAddr, sessionID, 5*time.Minute)

	if len(msgs) == 0 {
		// Fallback: try to at least get whatever messages exist.
		msgs, _ = oc.GetMessages(ctx, containerAddr, sessionID)
	}

	if len(msgs) > 0 {
		chatLog, _ := json.Marshal(normalizeChatLog(msgs))
		if ex != nil {
			ex.Conversation = buildConversationJSON(msgs)
			ex.ChatLog = chatLog
		}
		// Use the last assistant message as the output.
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Info.Role == "assistant" {
				output, _ := json.Marshal(map[string]interface{}{
					"message_id": msgs[i].Info.ID,
					"parts":      msgs[i].Parts,
				})
				return output, chatLog
			}
		}
		return postResp, chatLog
	}
	return postResp, nil
}

func (o *Orchestrator) CreateSandboxSession(userID, templateID, title string, params json.RawMessage) (sandboxURL, password, sessionID string, err error) {
	tmpl := o.templates.Get(templateID)
	if tmpl == nil {
		return "", "", "", fmt.Errorf("template not found: %s", templateID)
	}

	sandboxPassword := uuid.New().String()
	sandboxID := uuid.New().String()[:8]
	containerName := "sx-" + sandboxID

	log.Printf("sandbox session %s: creating container", sandboxID)
	containerID, containerIP, err := o.manager.CreateContainer(containerName, sandboxPassword, "", templateID, tmpl.DataSources)
	if err != nil {
		return "", "", "", fmt.Errorf("create container: %w", err)
	}
	log.Printf("sandbox session %s: container %s created (id=%s)", sandboxID, containerName, containerID)
	_ = containerID

	sb := &Sandbox{
		ID:          sandboxID,
		UserID:      userID,
		Subdomain:   "sx-" + sandboxID,
		ContainerID: containerName,
		ContainerIP: containerIP,
		TemplateID:  templateID,
		Password:    sandboxPassword,
		Status:      "running",
		LastActive:  o.now(),
		CreatedAt:   o.now(),
	}
	if err := o.store.CreateSandbox(sb); err != nil {
		o.manager.StopContainer(containerName)
		return "", "", "", fmt.Errorf("save sandbox: %w", err)
	}

	oc := o.newAgent(sandboxPassword)
	containerAddr := agentAddr(o.manager, containerName)

	log.Printf("sandbox session %s: waiting for opencode at %s", sandboxID, containerAddr)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if err := oc.WaitForReady(ctx, containerAddr, 60*time.Second); err != nil {
		o.manager.StopContainer(containerName)
		o.store.DeleteSandbox(sandboxID)
		return "", "", "", fmt.Errorf("opencode ready: %w", err)
	}
	log.Printf("sandbox session %s: opencode ready", sandboxID)

	sessionID, err = oc.CreateSession(ctx, containerAddr, title)
	if err != nil {
		o.manager.StopContainer(containerName)
		o.store.DeleteSandbox(sandboxID)
		return "", "", "", fmt.Errorf("create session: %w", err)
	}
	log.Printf("sandbox session %s: session %s created", sandboxID, sessionID)

	if len(params) > 0 {
		msgCtx, msgCancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer msgCancel()

		var prompt string
		var p map[string]interface{}
		if json.Unmarshal(params, &p) == nil {
			if s, ok := p["prompt"].(string); ok && s != "" {
				prompt = s
			} else if s, ok := p["case_context"].(string); ok && s != "" {
				prompt = s
			}
		}
		if prompt == "" {
			prompt = fmt.Sprintf("Context:\n%s", string(params))
		}

		log.Printf("sandbox session %s: sending initial message", sandboxID)
		if _, err := oc.SendMessage(msgCtx, containerAddr, sessionID, prompt); err != nil {
			log.Printf("sandbox session %s: send initial message: %v", sandboxID, err)
		} else {
			log.Printf("sandbox session %s: initial message sent OK", sandboxID)
		}
	}

	sandboxURL = o.cfg.SandboxURL(sb.Subdomain)
	log.Printf("sandbox session %s: returning sandbox_url=%s", sandboxID, sandboxURL)
	return sandboxURL, sandboxPassword, sessionID, nil
}

func (o *Orchestrator) SteerExecution(execID, message, reason string) error {
	ex, err := o.store.GetExecution(execID)
	if err != nil {
		return fmt.Errorf("get execution: %w", err)
	}
	if ex == nil {
		return fmt.Errorf("execution not found: %s", execID)
	}
	if ex.State != StateExecuting {
		return fmt.Errorf("execution %s is in state %s, not executing", execID, ex.State)
	}

	sb, err := o.store.GetSandbox(ex.SandboxID)
	if err != nil {
		return fmt.Errorf("get sandbox: %w", err)
	}
	if sb == nil {
		return fmt.Errorf("sandbox not found for execution %s", execID)
	}

	oc := o.newAgent(sb.Password)
	containerAddr := agentAddr(o.manager, sb.ContainerID)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := oc.SendMessage(ctx, containerAddr, ex.SessionID, message); err != nil {
		return fmt.Errorf("send steer message: %w", err)
	}

	logEntry := "operator_steer"
	if reason != "" {
		logEntry += ": " + reason
	}
	return o.store.InsertStateLog(execID, StateExecuting, StateExecuting, logEntry)
}

// containerNameFrom is the container an execution's live sandbox runs in. A
// resumed workstream turn runs in sc-<id>, everything else in sb-<id>.
func containerNameFrom(ex *Execution, sb *Sandbox) string {
	if sb != nil && (strings.HasPrefix(sb.ContainerID, "sb-") || strings.HasPrefix(sb.ContainerID, "sc-")) {
		return sb.ContainerID
	}
	return "sb-" + ex.ID
}

func (o *Orchestrator) containerNameFor(ex *Execution) string {
	var sb *Sandbox
	if ex.SandboxID != "" {
		sb, _ = o.store.GetSandbox(ex.SandboxID)
	}
	return containerNameFrom(ex, sb)
}

func (o *Orchestrator) cleanupContainer(ex *Execution) {
	if ex.PoolPS != nil {
		if o.pool != nil {
			o.pool.Release(ex.PoolPS)
		}
		ex.PoolPS = nil
		return
	}
	containerName := o.containerNameFor(ex)
	if o.manager.ContainerExists(containerName) {
		if err := o.manager.StopContainer(containerName); err != nil {
			log.Printf("cleanup container %s: %v", containerName, err)
		}
	}
	if ex.SandboxID != "" {
		o.store.DeleteSandbox(ex.SandboxID)
		ex.SandboxID = "" // prevent transition from re-referencing the deleted sandbox row
	}
	o.store.Checkpoint()
}

func (o *Orchestrator) deliverOutput(ctx context.Context, ex *Execution, output json.RawMessage) error {
	tmpl := o.templates.Get(ex.TemplateID)
	if tmpl == nil {
		return fmt.Errorf("template not found: %s", ex.TemplateID)
	}
	if tmpl.Delivery == nil {
		return nil
	}
	adapter, ok := o.deliveryAdapters[tmpl.Delivery.Adapter]
	if !ok {
		return fmt.Errorf("delivery adapter %q not registered", tmpl.Delivery.Adapter)
	}
	ex.Template = tmpl
	return adapter.Deliver(ctx, ex, output)
}

func (o *Orchestrator) SubmitExecution(ex *Execution) error {
	if err := o.store.CreateExecution(ex); err != nil {
		return err
	}
	if err := o.transition(ex, StateQueued, "accepted", nil); err != nil {
		return fmt.Errorf("queue execution: %w", err)
	}
	return nil
}

type GateError struct {
	Gate *PermissionEvent
}

func (e *GateError) Error() string {
	return fmt.Sprintf("permission gate: %s (%s)", e.Gate.ToolType, e.Gate.ID)
}

// activityToucher returns a hook that records agent activity for the
// execution, writing at most once a second.
func (o *Orchestrator) activityToucher(execID string) func() {
	var mu sync.Mutex
	var last time.Time
	return func() {
		t := o.now()
		mu.Lock()
		if !last.IsZero() && t.Sub(last) < time.Second {
			mu.Unlock()
			return
		}
		last = t
		mu.Unlock()
		if err := o.store.TouchActivity(execID, t); err != nil {
			log.Printf("exec %s: touch activity: %v", execID, err)
		}
	}
}

// assistantResponse builds a SendMessage-shaped response from the session's
// last assistant message; ok is false while there is none.
// assistantResponse returns the latest assistant message once it is finished.
// An assistant message OpenCode has not completed yet (a session.idle that
// arrives early) is not a response, and one that ended in an error is returned
// as that error instead of as an answer.
func assistantResponse(msgs []SessionMessagesResponse) (json.RawMessage, bool, error) {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Info.Role != "assistant" {
			continue
		}
		if err := m.Info.turnError(); err != nil {
			return nil, false, err
		}
		if m.Info.Time != nil && m.Info.Time.Completed == 0 {
			return nil, false, nil
		}
		b, err := json.Marshal(map[string]any{"info": m.Info, "parts": m.Parts})
		return b, err == nil, nil
	}
	return nil, false, nil
}

func (o *Orchestrator) runAgentWithGates(ctx context.Context, oc AgentClient, addr, sessionID, prompt string, ex *Execution) (json.RawMessage, error) {
	gateCh := make(chan *PermissionEvent, 1)
	idleCh := make(chan struct{}, 1)

	subCtx, subCancel := context.WithCancel(withActivityHook(ctx, o.activityToucher(ex.ID)))
	defer subCancel()
	if o.narrator != nil {
		if hook := o.narrator(ex.ID); hook != nil {
			subCtx = withEventHook(subCtx, hook)
		}
	}

	// SubscribeEvents blocks on client.Do until the server sends its first SSE byte,
	// which only happens after agent activity starts. Run it concurrently so
	// SendMessage can proceed without deadlocking.
	go func() {
		if err := oc.SubscribeEvents(subCtx, addr, gateCh, idleCh); err != nil {
			log.Printf("exec: sse subscribe failed (continuing without gates): %v", err)
		}
	}()

	// Workstream roles send the prompt without holding a request open (which
	// is capped at 5 minutes) and wait for session.idle. When the server has
	// no prompt_async endpoint the blocking send below is used instead.
	async := false
	if o.store.ExecutionWorkstreamID(ex.ID) != "" {
		switch err := oc.PromptAsync(ctx, addr, sessionID, prompt); {
		case err == nil:
			async = true
		case errors.Is(err, ErrPromptAsyncUnsupported):
			log.Printf("exec %s: prompt_async unsupported, using blocking send", ex.ID[:8])
		default:
			return nil, err
		}
	}

	type sendResult struct {
		resp json.RawMessage
		err  error
	}
	resultCh := make(chan sendResult, 1)

	if !async {
		go func() {
			resp, err := oc.SendMessage(ctx, addr, sessionID, prompt)
			resultCh <- sendResult{resp, err}
		}()
	}

	for {
		select {
		case result := <-resultCh:
			// SendMessage is synchronous in opencode — it blocks until the agent
			// finishes and returns the full response. No idle wait needed.
			if result.err != nil {
				return nil, result.err
			}
			return result.resp, nil
		case <-idleCh:
			if !async {
				continue
			}
			msgs, err := oc.GetMessages(ctx, addr, sessionID)
			if err != nil {
				log.Printf("exec %s: read messages after idle: %v", ex.ID[:8], err)
				continue
			}
			resp, ok, err := assistantResponse(msgs)
			if err != nil {
				return nil, err
			}
			if ok {
				return resp, nil
			}
		case gate := <-gateCh:
			if o.shouldAutoApprove(ex, gate) {
				if err := oc.RespondPermission(ctx, addr, sessionID, gate.ID, "once"); err != nil {
					log.Printf("exec %s: auto-approve respond: %v", ex.ID[:8], err)
				}
				continue
			}
			subCancel()
			return nil, &GateError{Gate: gate}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (o *Orchestrator) handlePermissionGate(ex *Execution, gate *PermissionEvent) {
	now := o.now()
	expiresAt := now.Add(24 * time.Hour)

	pa := &PendingAction{
		Tool:         gate.ToolType,
		PermissionID: gate.ID,
		Title:        gate.Title,
		GatedAt:      now,
		ExpiresAt:    expiresAt,
	}

	ex.PendingAction = pa
	ex.PermissionID = gate.ID

	log.Printf("exec %s: permission gate %s (%s)", ex.ID[:8], gate.ID, gate.ToolType)
	o.transition(ex, StateAwaitingApproval, fmt.Sprintf("gate: %s (%s)", gate.ToolType, gate.ID), &Execution{
		PermissionID:  gate.ID,
		PendingAction: pa,
		SandboxID:     ex.SandboxID, // a resumed turn runs in a different sandbox and session
		SessionID:     ex.SessionID,
	})
	if o.chatRelay != nil {
		gatePayload := map[string]interface{}{
			"permission_id": pa.PermissionID,
			"title":         pa.Title,
			"tool_type":     pa.Tool,
			"agent_draft":   pa.AgentDraft,
			"timestamp":     pa.GatedAt.Format(time.RFC3339),
		}
		if len(pa.Args) > 0 {
			gatePayload["args"] = pa.Args
		}
		o.chatRelay.SendToBrowser(ex.ID, ChatClientEvent{
			Type:    "gate",
			Payload: gatePayload,
		})
	}
}

func (o *Orchestrator) shouldAutoApprove(ex *Execution, gate *PermissionEvent) bool {
	tmpl := o.templates.Get(ex.TemplateID)
	if tmpl == nil {
		return false
	}
	thresholds := tmpl.ConfidenceThresholds
	autoThresh := 0.9
	if thresholds != nil && thresholds.AutoApprove > 0 {
		autoThresh = thresholds.AutoApprove
	}

	if ex.Confidence >= autoThresh {
		safeTools := map[string]bool{
			"read": true, "list": true, "get": true, "search": true,
			"view": true, "fetch": true, "glob": true, "grep": true,
		}
		if safeTools[gate.ToolType] {
			return true
		}
	}
	return false
}

func (o *Orchestrator) completeExecution(ctx context.Context, ex *Execution, oc AgentClient, addr string, resp json.RawMessage) {
	if err := o.transition(ex, StateCollecting, "message complete", nil); err != nil {
		return
	}

	artifacts := o.collectArtifacts(ex.ID)
	output, chatLog := o.collectOutput(ctx, oc, addr, ex.SessionID, resp, ex)

	confidence, classification := ExtractConfidence(output)
	ex.Confidence = confidence
	ex.Classification = classification

	tmpl := o.templates.Get(ex.TemplateID)
	var thresholds *ConfidenceConfig
	if tmpl != nil {
		thresholds = tmpl.ConfidenceThresholds
	}
	route := RouteByConfidence(confidence, thresholds)

	output = StripConfidenceKeys(output)

	if route != ReviewAutoApprove {
		now := o.now()
		pa := &PendingAction{
			Tool:      "confidence_review",
			Title:     fmt.Sprintf("Confidence %s (%.2f)", route, confidence),
			GatedAt:   now,
			ExpiresAt: now.Add(24 * time.Hour),
		}
		ex.PendingAction = pa

		containerName := o.containerNameFor(ex)
		if ex.PoolPS == nil {
			if err := o.manager.PreserveSession(ctx, ex, containerName, o.cfg.DataRoot); err != nil {
				log.Printf("exec %s: preserve session before gate: %v", ex.ID[:8], err)
			}
		}

		o.transition(ex, StateAwaitingApproval, fmt.Sprintf("confidence: %s (%.2f)", route, confidence), &Execution{
			PendingAction:  pa,
			Confidence:     confidence,
			Classification: classification,
			Output:         output,
			ChatLog:        chatLog,
			Conversation:   ex.Conversation,
			Artifacts:      artifacts,
		})
		if o.chatRelay != nil {
			o.chatRelay.SendToBrowser(ex.ID, ChatClientEvent{
				Type: "gate",
				Payload: map[string]interface{}{
					"permission_id": pa.PermissionID,
					"title":         pa.Title,
					"tool_type":     pa.Tool,
					"confidence":    confidence,
					"timestamp":     pa.GatedAt.Format(time.RFC3339),
				},
			})
		}
		return
	}

	if err := o.transition(ex, StateDelivering, "confidence auto-approve", &Execution{
		Confidence:     confidence,
		Classification: classification,
		Artifacts:      artifacts,
		Output:         output,
		ChatLog:        chatLog,
	}); err != nil {
		return
	}

	if err := o.deliverOutput(ctx, ex, output); err != nil {
		log.Printf("exec %s: delivery failed: %v", ex.ID[:8], err)
		if isRetryable(err) && ex.Attempt < ex.MaxAttempts {
			nextAttempt := ex.Attempt + 1
			backoff := o.backoffDuration(nextAttempt)
			nextRetry := o.now().Add(backoff)
			o.transition(ex, StateDeliveryRetrying, "delivery: "+err.Error(), &Execution{
				Attempt:     nextAttempt,
				NextRetryAt: &nextRetry,
				Error:       err.Error(),
			})
		} else if !isRetryable(err) {
			o.transition(ex, StateFailed, "delivery non-retryable: "+err.Error(), &Execution{
				Error: err.Error(),
			})
		} else {
			o.transition(ex, StateDeadLetter, "delivery max attempts: "+err.Error(), &Execution{
				Error: err.Error(),
			})
		}
		o.cleanupContainer(ex)
		return
	}

	if err := o.transition(ex, StateCompleted, "done", &Execution{
		Conversation: ex.Conversation,
	}); err != nil {
		return
	}

	containerName := o.containerNameFor(ex)
	if ex.PoolPS == nil {
		if err := o.manager.PreserveSession(ctx, ex, containerName, o.cfg.DataRoot); err != nil {
			log.Printf("exec %s: preserve session: %v", ex.ID[:8], err)
		} else if ex.SessionPath != "" {
			if err := o.store.UpdateSessionPath(ex.ID, ex.SessionPath); err != nil {
				log.Printf("exec %s: persist session path: %v", ex.ID[:8], err)
			}
		}
	}

	if o.chatRelay != nil {
		o.chatRelay.SendToBrowser(ex.ID, ChatClientEvent{
			Type: "execution_complete",
			Payload: map[string]interface{}{
				"state":       string(StateCompleted),
				"has_session": ex.SessionPath != "",
			},
		})
	}

	o.cleanupContainer(ex)
}

// approvedResumeMessage is sent to the agent after the operator approves a gate.
// The session already holds the original prompt.
const approvedResumeMessage = "The operator approved the pending tool request. Continue the task from where you stopped."

func (o *Orchestrator) ContinueAfterGate(ctx context.Context, ex *Execution) {
	sb, err := o.store.GetSandbox(ex.SandboxID)
	if err != nil || sb == nil {
		o.handleExecutionError(ex, fmt.Errorf("sandbox not found for resume: %w", err))
		return
	}

	oc := o.newAgent(sb.Password)
	containerName := containerNameFrom(ex, sb)
	containerAddr := agentAddr(o.manager, containerName)

	if err := o.transition(ex, StateExecuting, "operator approved, resuming", nil); err != nil {
		return
	}

	resp, err := o.runAgentWithGates(ctx, oc, containerAddr, ex.SessionID, approvedResumeMessage, ex)
	if err != nil {
		var gateErr *GateError
		if errors.As(err, &gateErr) {
			o.handlePermissionGate(ex, gateErr.Gate)
			return
		}
		o.handleExecutionError(ex, fmt.Errorf("resume send: %w", err))
		return
	}

	if o.parkIfAsked(ctx, ex, oc, containerAddr, resp) {
		return
	}
	o.completeExecution(ctx, ex, oc, containerAddr, resp)
}

// defaultContinuationCap is the chat cap; a row with continuation_cap > 0 overrides it.
const defaultContinuationCap = 10

// ResumeTarget identifies the agent session a resume started or reused.
type ResumeTarget struct {
	Addr      string
	Password  string
	SessionID string
}

// ContinueExecution is the browser-facing wrapper: it enforces the persisted
// continuation cap, then resumes with the browser's relayReady gate.
func (o *Orchestrator) ContinueExecution(ctx context.Context, ex *Execution, message string, relayReady <-chan struct{}) (containerAddr string, password string, sessionID string, err error) {
	n, ok, err := o.store.TryIncrementContinuation(ex.ID, defaultContinuationCap)
	if err != nil {
		return "", "", "", fmt.Errorf("continuation count: %w", err)
	}
	if !ok {
		return "", "", "", fmt.Errorf("maximum continuations (%d) reached", n)
	}
	t, err := o.resume(ctx, ex, message, relayReady)
	if err != nil {
		return "", "", "", err
	}
	return t.Addr, t.Password, t.SessionID, nil
}

// resumeExecution is the browser-free resume core: pending restore, session
// restore, live container send, then replay. It applies no continuation cap.
func (o *Orchestrator) resumeExecution(ctx context.Context, ex *Execution, message string) (ResumeTarget, error) {
	var target ResumeTarget
	var err error
	if ex.State == StateCompleted && o.store.ExecutionWorkstreamID(ex.ID) != "" {
		target, err = o.resumeCompletedWorkstreamAgent(ctx, ex, message)
	} else {
		target, err = o.resume(ctx, ex, message, nil)
	}
	// Relay the resumed turn to the run page, as the first turn is. Without
	// this the page shows nothing until the turn is over.
	if err == nil && o.chatRelay != nil && target.SessionID != "" && o.store.ExecutionWorkstreamID(ex.ID) != "" {
		o.chatRelay.StartRelay(ex.ID, target.Addr, target.Password, target.SessionID)
	}
	return target, err
}

// resumeCompletedWorkstreamAgent wakes a workstream agent (the lead) that sits
// completed between turns. Its turn runs as executing, like an answered turn,
// so a tool permission gate has a live state to park in; the turn settles
// back to completed when it ends. The clock restarts, or a lead woken hours
// after its first turn would be killed at once by the 1h ceiling.
func (o *Orchestrator) resumeCompletedWorkstreamAgent(ctx context.Context, ex *Execution, message string) (ResumeTarget, error) {
	restart := o.now()
	if err := o.transition(ex, StateExecuting, "woken by workstream events", &Execution{StartedAt: &restart}); err != nil {
		return ResumeTarget{}, err
	}
	o.store.SetResumeMessage(ex.ID, message)
	wait := &answerWait{done: make(chan struct{}), settleOnError: true}
	o.answerWaits.Store(ex.ID, wait)
	target, err := o.resume(ctx, ex, message, nil)
	if err != nil {
		o.answerWaits.Delete(ex.ID)
		if rerr := o.transition(ex, StateCompleted, "wake failed: "+err.Error(), nil); rerr != nil {
			log.Printf("exec %s: settle after failed wake: %v", ex.ID[:8], rerr)
		}
		return target, err
	}
	go o.finishAnswered(ex.ID, wait)
	return target, nil
}

func (o *Orchestrator) resume(ctx context.Context, ex *Execution, message string, relayReady <-chan struct{}) (ResumeTarget, error) {
	o.mu.Lock()
	mu, ok := o.continueMu[ex.ID]
	if !ok {
		mu = &sync.Mutex{}
		o.continueMu[ex.ID] = mu
	}
	o.mu.Unlock()

	mu.Lock()
	defer mu.Unlock()

	// Use pre-restored container if available (user clicked "Restore Context" first).
	if v, ok := o.pendingRestores.LoadAndDelete(ex.ID); ok {
		pr := v.(*pendingRestore)
		if o.clock.Now().Before(pr.expiresAt) {
			return toTarget(o.continueWithPending(ctx, ex, message, relayReady, pr))
		}
		// Expired — stop the dangling container and fall through.
		o.manager.StopContainer(pr.containerName)
	}

	// Prefer restore over live-container: if session was preserved the execution is
	// done, even if the sb-container hasn't been cleaned up yet.
	if ex.SessionPath != "" {
		return toTarget(o.continueWithRestore(ctx, ex, message, relayReady))
	}

	containerName := "sb-" + ex.ID
	if o.manager.IsRunning(containerName) {
		sb, err := o.store.GetSandbox(ex.SandboxID)
		if err == nil && sb != nil {
			oc := o.newAgent(sb.Password)
			addr := agentAddr(o.manager, containerName)
			go func() {
				defer o.notifyResumeDone(ex.ID)
				if relayReady != nil {
					<-relayReady
				}
				if _, err := oc.SendMessage(context.Background(), addr, ex.SessionID, message); err != nil {
					log.Printf("steer %s: send message: %v", ex.ID[:8], err)
					o.noteResumeErr(ex.ID, err)
					if o.chatRelay != nil {
						o.chatRelay.SendToBrowser(ex.ID, ChatClientEvent{
							Type:    "execution_error",
							Payload: map[string]interface{}{"error": err.Error()},
						})
					}
				}
			}()
			return ResumeTarget{Addr: addr, Password: sb.Password, SessionID: ex.SessionID}, nil
		}
		return ResumeTarget{}, fmt.Errorf("sandbox not found for execution %s", ex.ID)
	}

	if len(ex.ChatLog) > 0 {
		return toTarget(o.continueWithReplay(ctx, ex, message, relayReady))
	}

	return ResumeTarget{}, fmt.Errorf("cannot continue — no conversation history available")
}

func toTarget(addr, password, sessionID string, err error) (ResumeTarget, error) {
	if err != nil {
		return ResumeTarget{}, err
	}
	return ResumeTarget{Addr: addr, Password: password, SessionID: sessionID}, nil
}

func (o *Orchestrator) persistConversation(ex *Execution) error {
	tx, err := o.store.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	_, err = tx.Exec(
		`UPDATE executions SET chat_log = ?, conversation = ?, updated_at = ? WHERE id = ?`,
		string(ex.ChatLog), string(ex.Conversation), o.now().Format(timeFormat), ex.ID,
	)
	if err != nil {
		return fmt.Errorf("update conversation: %w", err)
	}

	return tx.Commit()
}

func (o *Orchestrator) continueWithRestore(ctx context.Context, ex *Execution, message string, relayReady <-chan struct{}) (string, string, string, error) {
	sandboxPassword := uuid.New().String()
	containerName := "sc-" + ex.ID

	tmpl := o.templates.Get(ex.TemplateID)
	var dataSources []string
	if tmpl != nil {
		dataSources = tmpl.DataSources
	}

	containerID, containerIP, err := o.manager.CreateContainerSuspended(containerName, sandboxPassword, ex.ID, ex.TemplateID, dataSources)
	if err != nil {
		return "", "", "", fmt.Errorf("create continuation container: %w", err)
	}
	_ = containerID

	if err := o.manager.RestoreSession(ctx, ex, containerName, o.cfg.DataRoot); err != nil {
		o.manager.StopContainer(containerName)
		return "", "", "", fmt.Errorf("restore session: %w", err)
	}

	if err := o.manager.SetupEnvironment(ctx, containerName, o.store.GetExecutionAgentConfig(ex.ID)); err != nil {
		o.manager.StopContainer(containerName)
		return "", "", "", fmt.Errorf("setup env: %w", err)
	}

	if err := o.manager.StartAgent(ctx, containerName); err != nil {
		o.manager.StopContainer(containerName)
		return "", "", "", err
	}

	oc := o.newAgent(sandboxPassword)
	containerAddr := agentAddr(o.manager, containerName)
	if err := oc.WaitForReady(ctx, containerAddr, 60*time.Second); err != nil {
		o.manager.StopContainer(containerName)
		return "", "", "", fmt.Errorf("opencode ready: %w", err)
	}

	// Create a fresh session rather than resuming ex.SessionID.
	// Resuming the old session causes OpenCode to treat the original user message
	// as still-pending and re-execute the entire original task before answering
	// the follow-up. A new session with injected conversation summary is reliable.
	sessionID, err := oc.CreateSession(ctx, containerAddr, "continue-"+ex.ID)
	if err != nil {
		o.manager.StopContainer(containerName)
		return "", "", "", fmt.Errorf("create session: %w", err)
	}

	sandboxID := uuid.New().String()[:8]
	sb := &Sandbox{
		ID:          sandboxID,
		UserID:      ex.UserID,
		Subdomain:   "scx-" + ex.ID[:8],
		ContainerID: containerName,
		ContainerIP: containerIP,
		TemplateID:  ex.TemplateID,
		Password:    sandboxPassword,
		Status:      "running",
		LastActive:  o.now(),
		CreatedAt:   o.now(),
	}
	if err := o.store.CreateSandbox(sb); err != nil {
		o.manager.StopContainer(containerName)
		return "", "", "", fmt.Errorf("save continuation sandbox: %w", err)
	}
	// The turn now lives in this container and session. Record them on the
	// execution so interrupting it, agent_status and the end-after-done path
	// reach this turn, not the first turn's stopped sandbox.
	if err := o.store.SetExecutionSandboxSession(ex.ID, sandboxID, sessionID); err != nil {
		log.Printf("continue %s: record sandbox and session: %v", ex.ID[:8], err)
	} else {
		ex.SandboxID, ex.SessionID = sandboxID, sessionID
	}

	fullPrompt := o.continuationPrompt(ex, message)

	go func() {
		defer o.notifyResumeDone(ex.ID)
		if relayReady != nil {
			<-relayReady
		}
		bgCtx := context.Background()
		var resp json.RawMessage
		var err error
		if o.store.ExecutionWorkstreamID(ex.ID) != "" {
			// Workstream agents resume like a first turn: prompt_async (no
			// 5 minute request cap) and a subscription for permission gates.
			resp, err = o.runAgentWithGates(bgCtx, oc, containerAddr, sessionID, fullPrompt, ex)
			var gateErr *GateError
			if errors.As(err, &gateErr) {
				if ex.State == StateExecuting {
					// Park in awaiting_approval with the container left up.
					// Approving the gate replies to this container and
					// continues the turn; record where it lives.
					ex.SandboxID, ex.SessionID = sandboxID, sessionID
					o.handlePermissionGate(ex, gateErr.Gate)
					return
				}
				// A woken lead stays completed, so there is no state to park
				// in. Refuse the request so the agent does not hang.
				if rerr := oc.RespondPermission(bgCtx, containerAddr, sessionID, gateErr.Gate.ID, "reject"); rerr != nil {
					log.Printf("continue %s: reject gate: %v", ex.ID[:8], rerr)
				}
				err = fmt.Errorf("permission gate (%s) on a resumed %s turn is not supported", gateErr.Gate.ToolType, ex.State)
			}
		} else {
			resp, err = oc.SendMessage(bgCtx, containerAddr, sessionID, fullPrompt)
		}
		if err != nil {
			log.Printf("continue %s: send message: %v", ex.ID[:8], err)
			o.noteResumeErr(ex.ID, err)
			o.manager.StopContainer(containerName)
			if o.chatRelay != nil {
				o.chatRelay.SendToBrowser(ex.ID, ChatClientEvent{
					Type:    "execution_error",
					Payload: map[string]interface{}{"error": err.Error()},
				})
			}
			return
		}
		newOutput, newChatLog := o.collectOutput(bgCtx, oc, containerAddr, sessionID, resp, nil)
		_ = newOutput
		if len(newChatLog) > 0 {
			var existing []ChatMessage
			if len(ex.ChatLog) > 0 {
				json.Unmarshal(ex.ChatLog, &existing)
			}
			var fresh []ChatMessage
			if err := json.Unmarshal(newChatLog, &fresh); err == nil {
				for i, m := range fresh {
					if i == 0 && m.Role == "user" {
						fresh[i].Content = message
					}
				}
				existing = append(existing, fresh...)
				if b, err := json.Marshal(existing); err == nil {
					ex.ChatLog = b
				}
			}
		}
		// Clear stale Conversation so buildChatResponse uses the updated ChatLog.
		ex.Conversation = nil
		if err := o.persistConversation(ex); err != nil {
			log.Printf("continue %s: persist conversation: %v", ex.ID[:8], err)
		}
		// Tell the browser to re-render the conversation from DB so the user's
		// question and the response show correctly (local appendUserMessage can be lost).
		if o.chatRelay != nil {
			o.chatRelay.SendToBrowser(ex.ID, ChatClientEvent{
				Type:    "conversation_updated",
				Payload: map[string]interface{}{},
			})
		}
		if err := o.manager.PreserveSession(bgCtx, ex, containerName, o.cfg.DataRoot); err != nil {
			log.Printf("continue %s: re-preserve session: %v", ex.ID[:8], err)
		} else if ex.SessionPath != "" {
			if err := o.store.UpdateSessionPath(ex.ID, ex.SessionPath); err != nil {
				log.Printf("continue %s: update session path: %v", ex.ID[:8], err)
			}
		}
		o.manager.StopContainer(containerName)
	}()

	return containerAddr, sandboxPassword, sessionID, nil
}

// PreRestoreExecution provisions an sc- container and restores the session files
// asynchronously, streaming progress events via SSE. The ready container is stored
// in pendingRestores so ContinueExecution can use it without repeating the restore.
func (o *Orchestrator) PreRestoreExecution(ex *Execution) {
	ctx := context.Background()

	emit := func(eventType string, payload map[string]interface{}) {
		if o.chatRelay != nil {
			o.chatRelay.SendToBrowser(ex.ID, ChatClientEvent{Type: eventType, Payload: payload})
		}
	}

	fail := func(msg string, err error) {
		log.Printf("pre-restore %s: %s: %v", ex.ID[:8], msg, err)
		emit("restore_error", map[string]interface{}{"error": msg})
	}

	emit("restore_start", map[string]interface{}{})

	sandboxPassword := uuid.New().String()
	containerName := "sc-" + ex.ID

	// Remove any leftover container from a previous restore attempt.
	o.manager.StopContainer(containerName)

	tmpl := o.templates.Get(ex.TemplateID)
	var dataSources []string
	if tmpl != nil {
		dataSources = tmpl.DataSources
	}

	emit("restore_step", map[string]interface{}{"step": "provisioning", "done": false, "message": "Provisioning sandbox"})

	_, _, err := o.manager.CreateContainerSuspended(containerName, sandboxPassword, ex.ID, ex.TemplateID, dataSources)
	if err != nil {
		fail("Failed to provision sandbox", err)
		return
	}
	emit("restore_step", map[string]interface{}{"step": "provisioning", "done": true})

	emit("restore_step", map[string]interface{}{"step": "restoring", "done": false, "message": "Restoring session files"})

	if err := o.manager.RestoreSession(ctx, ex, containerName, o.cfg.DataRoot); err != nil {
		o.manager.StopContainer(containerName)
		fail("Failed to restore session", err)
		return
	}
	if err := o.manager.SetupEnvironment(ctx, containerName, o.store.GetExecutionAgentConfig(ex.ID)); err != nil {
		o.manager.StopContainer(containerName)
		fail("Failed to configure environment", err)
		return
	}

	var msgCount int
	var chatLog []ChatMessage
	if len(ex.ChatLog) > 0 {
		if err := json.Unmarshal(ex.ChatLog, &chatLog); err == nil {
			msgCount = len(chatLog)
		}
	}
	emit("restore_step", map[string]interface{}{"step": "restoring", "done": true, "count": msgCount})

	emit("restore_step", map[string]interface{}{"step": "starting", "done": false, "message": "Starting AI runtime"})

	if err := o.manager.StartAgent(ctx, containerName); err != nil {
		o.manager.StopContainer(containerName)
		fail("Failed to start AI runtime", err)
		return
	}

	oc := o.newAgent(sandboxPassword)
	containerAddr := agentAddr(o.manager, containerName)
	if err := oc.WaitForReady(ctx, containerAddr, 60*time.Second); err != nil {
		o.manager.StopContainer(containerName)
		fail("AI runtime failed to start", err)
		return
	}

	emit("restore_step", map[string]interface{}{"step": "starting", "done": true})

	o.pendingRestores.Store(ex.ID, &pendingRestore{
		containerName: containerName,
		containerAddr: containerAddr,
		password:      sandboxPassword,
		oc:            oc,
		expiresAt:     o.clock.Now().Add(10 * time.Minute),
	})

	emit("restore_complete", map[string]interface{}{"message_count": msgCount})
}

// continueWithPending sends a message to an already-restored container.
func (o *Orchestrator) continueWithPending(ctx context.Context, ex *Execution, message string, relayReady <-chan struct{}, pr *pendingRestore) (string, string, string, error) {
	containerName := pr.containerName
	containerAddr := pr.containerAddr
	oc := pr.oc

	// Create a fresh session — resuming ex.SessionID causes OpenCode to replay
	// the original user message as unprocessed and re-execute the task.
	sessionID, err := oc.CreateSession(ctx, containerAddr, "continue-"+ex.ID)
	if err != nil {
		o.manager.StopContainer(containerName)
		return "", "", "", fmt.Errorf("create continuation session: %w", err)
	}

	fullPrompt := o.continuationPrompt(ex, message)

	go func() {
		defer o.notifyResumeDone(ex.ID)
		if relayReady != nil {
			<-relayReady
		}
		bgCtx := context.Background()
		resp, err := oc.SendMessage(bgCtx, containerAddr, sessionID, fullPrompt)
		if err != nil {
			log.Printf("pending-continue %s: send message: %v", ex.ID[:8], err)
			o.noteResumeErr(ex.ID, err)
			o.manager.StopContainer(containerName)
			if o.chatRelay != nil {
				o.chatRelay.SendToBrowser(ex.ID, ChatClientEvent{
					Type:    "execution_error",
					Payload: map[string]interface{}{"error": err.Error()},
				})
			}
			return
		}
		newOutput, newChatLog := o.collectOutput(bgCtx, oc, containerAddr, sessionID, resp, nil)
		_ = newOutput
		if len(newChatLog) > 0 {
			var existing []ChatMessage
			if len(ex.ChatLog) > 0 {
				json.Unmarshal(ex.ChatLog, &existing)
			}
			var fresh []ChatMessage
			if err := json.Unmarshal(newChatLog, &fresh); err == nil {
				for i, m := range fresh {
					if i == 0 && m.Role == "user" {
						fresh[i].Content = message
					}
				}
				existing = append(existing, fresh...)
				if b, err := json.Marshal(existing); err == nil {
					ex.ChatLog = b
				}
			}
		}
		ex.Conversation = nil // cleared so buildChatResponse uses updated ChatLog
		if err := o.persistConversation(ex); err != nil {
			log.Printf("pending-continue %s: persist: %v", ex.ID[:8], err)
		}
		if o.chatRelay != nil {
			o.chatRelay.SendToBrowser(ex.ID, ChatClientEvent{
				Type:    "conversation_updated",
				Payload: map[string]interface{}{},
			})
		}
		if err := o.manager.PreserveSession(bgCtx, ex, containerName, o.cfg.DataRoot); err != nil {
			log.Printf("pending-continue %s: re-preserve: %v", ex.ID[:8], err)
		} else if ex.SessionPath != "" {
			if err := o.store.UpdateSessionPath(ex.ID, ex.SessionPath); err != nil {
				log.Printf("pending-continue %s: update session path: %v", ex.ID[:8], err)
			}
		}
		o.manager.StopContainer(containerName)
	}()

	return containerAddr, pr.password, sessionID, nil
}

// buildContinuationPrompt builds a single prompt that injects the already-completed
// conversation as read-only context and appends the new follow-up question.
// This is used by all continuation paths (restore, replay) so the model never
// sees unanswered user messages in the session and re-executes them.
// continuationPrompt picks the resume prompt. A chat follow-up treats the
// earlier task as finished. A workstream lead or worker that is woken or has
// its question answered is in the middle of its assignment, so it gets that
// assignment back and is told to carry on.
func (o *Orchestrator) continuationPrompt(ex *Execution, message string) string {
	if o.store.ExecutionWorkstreamID(ex.ID) != "" {
		return buildWorkstreamResumePrompt(ex, message)
	}
	return buildContinuationPrompt(ex, message)
}

// buildWorkstreamResumePrompt restores the original assignment (unmasked) and
// a short tail of what the agent said so far, then the new message.
func buildWorkstreamResumePrompt(ex *Execution, message string) string {
	var chatLog []ChatMessage
	if err := json.Unmarshal(ex.ChatLog, &chatLog); err != nil || len(chatLog) == 0 {
		return message
	}
	var b strings.Builder
	b.WriteString("You are resuming your work in a workstream; this is a new session. Your original assignment was:\n\n")
	first := 0
	for i, m := range chatLog {
		if m.Role == "user" {
			b.WriteString(m.Content)
			first = i + 1
			break
		}
	}
	var said []string
	for _, m := range chatLog[first:] {
		if m.Role != "assistant" {
			continue
		}
		if t := strings.TrimSpace(m.Content); t != "" {
			said = append(said, truncate(t, 400))
		}
	}
	if len(said) > 6 {
		said = said[len(said)-6:]
	}
	if len(said) > 0 {
		b.WriteString("\n\nWhat you said and did so far, most recent last:\n- " + strings.Join(said, "\n- "))
	}
	b.WriteString("\n\nNew message for you:\n" + message)
	b.WriteString("\n\nContinue the assignment from where you stopped. Do not repeat steps you already completed; if unsure, check list_tasks and the shared folder first. Use ask_user only for a question the assignment and this message do not settle.")
	return b.String()
}

func buildContinuationPrompt(ex *Execution, message string) string {
	var chatLog []ChatMessage
	if err := json.Unmarshal(ex.ChatLog, &chatLog); err != nil || len(chatLog) == 0 {
		return message
	}
	var contextParts []string
	for i, m := range chatLog {
		content := m.Content
		if i == 0 && m.Role == "user" {
			// Mask the original task so the model doesn't re-execute it.
			content = "[The user originally asked to complete a task — it is already done. See the assistant's responses below for the results.]"
		}
		if m.Role == "assistant" {
			// Keep only the plain text parts of the assistant response;
			// strip internal reasoning lines that start with tool-call markers.
			var lines []string
			for _, line := range strings.Split(content, "\n") {
				trimmed := strings.TrimSpace(line)
				if trimmed == "" {
					continue
				}
				// Skip lines that look like model chain-of-thought or tool invocations.
				if strings.HasPrefix(trimmed, "bash") || strings.HasPrefix(trimmed, "webfetch") ||
					strings.HasPrefix(trimmed, "write") || strings.HasPrefix(trimmed, "read") ||
					strings.HasPrefix(trimmed, "The user") || strings.HasPrefix(trimmed, "Let me") ||
					strings.HasPrefix(trimmed, "Actually") || strings.HasPrefix(trimmed, "Wait") {
					continue
				}
				lines = append(lines, line)
			}
			if len(lines) > 0 {
				content = strings.Join(lines, "\n")
			}
		}
		contextParts = append(contextParts, m.Role+": "+content)
	}
	return "The following conversation has already been completed. Do NOT re-execute, re-fetch, or redo any prior work. Answer ONLY the new follow-up question using the context below.\n\n" +
		"Completed conversation:\n" + strings.Join(contextParts, "\n") +
		"\n\nNew follow-up question: " + message
}

func (o *Orchestrator) continueWithReplay(ctx context.Context, ex *Execution, message string, relayReady <-chan struct{}) (string, string, string, error) {
	sandboxPassword := uuid.New().String()
	containerName := "sc-" + ex.ID

	tmpl := o.templates.Get(ex.TemplateID)
	var dataSources []string
	if tmpl != nil {
		dataSources = tmpl.DataSources
	}

	containerID, containerIP, err := o.manager.CreateContainerSuspended(containerName, sandboxPassword, ex.ID, ex.TemplateID, dataSources)
	if err != nil {
		return "", "", "", fmt.Errorf("create continuation container: %w", err)
	}
	_ = containerID

	if err := o.manager.SetupEnvironment(ctx, containerName, o.store.GetExecutionAgentConfig(ex.ID)); err != nil {
		o.manager.StopContainer(containerName)
		return "", "", "", fmt.Errorf("setup env: %w", err)
	}

	if err := o.manager.StartAgent(ctx, containerName); err != nil {
		o.manager.StopContainer(containerName)
		return "", "", "", err
	}

	oc := o.newAgent(sandboxPassword)
	containerAddr := agentAddr(o.manager, containerName)
	if err := oc.WaitForReady(ctx, containerAddr, 60*time.Second); err != nil {
		o.manager.StopContainer(containerName)
		return "", "", "", fmt.Errorf("opencode ready: %w", err)
	}

	sessionID, err := oc.CreateSession(ctx, containerAddr, "continue-"+ex.ID)
	if err != nil {
		o.manager.StopContainer(containerName)
		return "", "", "", fmt.Errorf("create session: %w", err)
	}

	fullPrompt := o.continuationPrompt(ex, message)

	sandboxID := uuid.New().String()[:8]
	sb := &Sandbox{
		ID:          sandboxID,
		UserID:      ex.UserID,
		Subdomain:   "scx-" + ex.ID[:8],
		ContainerID: containerName,
		ContainerIP: containerIP,
		TemplateID:  ex.TemplateID,
		Password:    sandboxPassword,
		Status:      "running",
		LastActive:  o.now(),
		CreatedAt:   o.now(),
	}
	if err := o.store.CreateSandbox(sb); err != nil {
		o.manager.StopContainer(containerName)
		return "", "", "", fmt.Errorf("save continuation sandbox: %w", err)
	}

	go func() {
		defer o.notifyResumeDone(ex.ID)
		if relayReady != nil {
			<-relayReady
		}
		bgCtx := context.Background()
		resp, err := oc.SendMessage(bgCtx, containerAddr, sessionID, fullPrompt)
		if err != nil {
			log.Printf("replay %s: send message: %v", ex.ID[:8], err)
			o.noteResumeErr(ex.ID, err)
			o.manager.StopContainer(containerName)
			if o.chatRelay != nil {
				o.chatRelay.SendToBrowser(ex.ID, ChatClientEvent{
					Type:    "execution_error",
					Payload: map[string]interface{}{"error": err.Error()},
				})
			}
			return
		}
		newOutput, newChatLog := o.collectOutput(bgCtx, oc, containerAddr, sessionID, resp, nil)
		_ = newOutput
		if len(newChatLog) > 0 {
			var existing []ChatMessage
			if len(ex.ChatLog) > 0 {
				json.Unmarshal(ex.ChatLog, &existing)
			}
			var fresh []ChatMessage
			if err := json.Unmarshal(newChatLog, &fresh); err == nil {
				// Replace the context-injected fullPrompt with just the actual user message.
				for i, m := range fresh {
					if m.Role == "user" {
						fresh[i].Content = message
						break
					}
				}
				existing = append(existing, fresh...)
				ex.ChatLog, _ = json.Marshal(existing)
				ex.Conversation = buildConversationJSONFromMessages(existing)
			}
		}
		if err := o.persistConversation(ex); err != nil {
			log.Printf("replay %s: persist conversation: %v", ex.ID[:8], err)
		}
		if o.chatRelay != nil {
			o.chatRelay.SendToBrowser(ex.ID, ChatClientEvent{
				Type:    "conversation_updated",
				Payload: map[string]interface{}{},
			})
		}
	}()

	return containerAddr, sandboxPassword, sessionID, nil
}
