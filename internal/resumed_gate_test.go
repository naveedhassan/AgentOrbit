package internal

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// A worker whose answered turn asks for a tool permission parks in
// awaiting_approval with the container left up; approving replies to that
// container and the turn finishes.
func TestResumedWorkerTurnParksOnPermissionGateAndApprovalContinuesIt(t *testing.T) {
	w := newWSEnv(t)
	user := newTestAccount(t, w.store, "alice", "tok-a", false)
	ws, err := w.ws.CreateWorkstream(user.ID, "Ship it", "", "goal")
	if err != nil {
		t.Fatal(err)
	}
	w.ws.CreateTask(ws.ID, "one", "")
	ex, err := w.ws.StartWorker(ws.ID, "TASK-1", "brief", "")
	if err != nil {
		t.Fatal(err)
	}
	w.setState(t, ex, StateExecuting, map[string]any{
		"session_id": "ses-old", "session_path": "/backup/TASK-1",
		"chat_log": string(chatLogJSON(t, ChatMessage{Role: "user", Content: "t"}, ChatMessage{Role: "assistant", Content: "asking"})),
	})
	if err := w.o.askUser(ex.ID, "which word?"); err != nil {
		t.Fatal(err)
	}
	parked := w.get(t, ex.ID)

	// The resumed turn asks to run a command before it can finish.
	w.agent.asyncFn = func(ctx context.Context) error { return nil }
	w.agent.gate = &PermissionEvent{ID: "per_1", ToolType: "bash", Title: "echo pear > word.txt"}
	if err := w.o.AnswerExecution(context.Background(), parked, "pear", true); err != nil {
		t.Fatal(err)
	}

	gated := waitForState(t, w.testEnv, ex.ID, StateAwaitingApproval)
	if gated.PendingAction == nil || gated.PendingAction.Tool != "bash" || gated.PendingAction.PermissionID != "per_1" {
		t.Fatalf("pending action = %+v", gated.PendingAction)
	}
	sb, err := w.store.GetSandbox(gated.SandboxID)
	if err != nil || sb == nil || !strings.HasPrefix(sb.ContainerID, "sc-") {
		t.Fatalf("execution points at sandbox %+v (err %v), want the sc- continuation container", sb, err)
	}
	if gated.SessionID == "ses-old" {
		t.Error("the gated execution still points at the old session")
	}
	for _, name := range w.rt.stoppedList() {
		if name == sb.ContainerID {
			t.Fatalf("container %s was stopped while its gate is pending", name)
		}
	}
	if got := containerNameFrom(gated, sb); got != sb.ContainerID {
		t.Errorf("approval would address %s, want %s", got, sb.ContainerID)
	}

	// Approve: the permission reply goes out and the turn finishes.
	w.agent.mu.Lock() // the gated turn's event subscription may still be reading
	w.agent.idleOnSub = true
	w.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("wrote it")}
	w.agent.mu.Unlock()
	if err := w.o.AnswerExecution(context.Background(), gated, "", true); err != nil {
		t.Fatal(err)
	}
	waitForState(t, w.testEnv, ex.ID, StateCompleted)
	w.agent.mu.Lock()
	resp := append([]string(nil), w.agent.permResp...)
	w.agent.mu.Unlock()
	if len(resp) != 1 || resp[0] != "per_1:once" {
		t.Errorf("permission replies = %v", resp)
	}
}

// A long resumed turn is not cut off by a blocking request's timeout: workstream
// agents resume through prompt_async, never the blocking send.
func TestResumedWorkerTurnUsesPromptAsync(t *testing.T) {
	w := newWSEnv(t)
	user := newTestAccount(t, w.store, "alice", "tok-a", false)
	ws, _ := w.ws.CreateWorkstream(user.ID, "Ship it", "", "goal")
	w.ws.CreateTask(ws.ID, "one", "")
	ex, _ := w.ws.StartWorker(ws.ID, "TASK-1", "brief", "")
	w.setState(t, ex, StateExecuting, map[string]any{
		"session_id": "ses-old", "session_path": "/backup/TASK-1",
		"chat_log": string(chatLogJSON(t, ChatMessage{Role: "user", Content: "t"}, ChatMessage{Role: "assistant", Content: "asking"})),
	})
	if err := w.o.askUser(ex.ID, "q?"); err != nil {
		t.Fatal(err)
	}
	w.agent.asyncFn = func(ctx context.Context) error { return nil }
	w.agent.idleOnSub = true
	w.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("done")}
	w.agent.sendFn = nil
	before := w.agent.asyncCalls
	if err := w.o.AnswerExecution(context.Background(), w.get(t, ex.ID), "a", true); err != nil {
		t.Fatal(err)
	}
	waitForState(t, w.testEnv, ex.ID, StateCompleted)
	w.agent.mu.Lock()
	calls := w.agent.asyncCalls - before
	w.agent.mu.Unlock()
	if calls != 1 {
		t.Errorf("PromptAsync calls = %d, want 1", calls)
	}
}

// A lead woken by workstream events is completed between turns. If its turn
// asks for a tool permission it must park like any other gate, not be
// refused: it runs as executing for the turn, parks in awaiting_approval, and
// approving lets it finish and settle back to completed.
func TestWokenLeadTurnParksOnPermissionGateAndApprovalCompletesIt(t *testing.T) {
	w := newWSEnv(t)
	user := newTestAccount(t, w.store, "alice", "tok-a", false)
	ws, err := w.ws.CreateWorkstream(user.ID, "Ship it", "", "goal")
	if err != nil {
		t.Fatal(err)
	}
	lead := w.get(t, ws.LeadExecutionID)
	w.setState(t, lead, StateCompleted, map[string]any{
		"session_id": "ses-old", "session_path": "/backup/lead",
		"started_at": w.clock.Now().Add(-3 * time.Hour).Format(timeFormat),
		"chat_log":   string(chatLogJSON(t, ChatMessage{Role: "user", Content: "t"}, ChatMessage{Role: "assistant", Content: "started a worker"})),
	})
	lead = w.get(t, lead.ID)

	w.agent.asyncFn = func(ctx context.Context) error { return nil }
	w.agent.gate = &PermissionEvent{ID: "per_L", ToolType: "bash", Title: "git status"}
	if _, err := w.o.resumeExecution(context.Background(), lead, "1 update(s) from your workstream"); err != nil {
		t.Fatal(err)
	}

	gated := waitForState(t, w.testEnv, lead.ID, StateAwaitingApproval)
	if gated.PendingAction == nil || gated.PendingAction.Tool != "bash" || gated.PendingAction.PermissionID != "per_L" {
		t.Fatalf("pending action = %+v", gated.PendingAction)
	}
	if gated.StartedAt == nil || w.clock.Now().Sub(*gated.StartedAt) > time.Minute {
		t.Errorf("a woken lead's clock still runs from its first turn (started_at %v): the 1h ceiling would kill it", gated.StartedAt)
	}

	w.agent.mu.Lock() // the gated turn's event subscription may still be reading
	w.agent.idleOnSub = true
	w.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("checked")}
	w.agent.mu.Unlock()
	if err := w.o.AnswerExecution(context.Background(), gated, "", true); err != nil {
		t.Fatal(err)
	}
	waitForState(t, w.testEnv, lead.ID, StateCompleted)
}

// A woken lead with no gate runs as executing for its turn and ends completed.
func TestWokenLeadTurnRunsAsExecutingAndSettlesCompleted(t *testing.T) {
	w := newWSEnv(t)
	user := newTestAccount(t, w.store, "alice", "tok-a", false)
	ws, _ := w.ws.CreateWorkstream(user.ID, "Ship it", "", "goal")
	lead := w.get(t, ws.LeadExecutionID)
	w.setState(t, lead, StateCompleted, map[string]any{
		"session_id": "ses-old", "session_path": "/backup/lead",
		"chat_log": string(chatLogJSON(t, ChatMessage{Role: "user", Content: "t"}, ChatMessage{Role: "assistant", Content: "ok"})),
	})
	lead = w.get(t, lead.ID)
	w.agent.asyncFn = func(ctx context.Context) error { return nil }
	w.agent.idleOnSub = true
	w.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("reviewed")}

	if _, err := w.o.resumeExecution(context.Background(), lead, "update"); err != nil {
		t.Fatal(err)
	}
	waitForState(t, w.testEnv, lead.ID, StateCompleted)
	states := w.states(t, lead.ID)
	if !containsState(states, StateExecuting) {
		t.Errorf("transitions %v never went through executing", states)
	}
}

func containsState(ss []ExecutionState, want ExecutionState) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

// A woken lead whose turn fails goes back to completed so later events can
// wake it again; it is not retried from scratch like a failed first run.
func TestWokenLeadTurnErrorSettlesCompletedNotRetried(t *testing.T) {
	w := newWSEnv(t)
	user := newTestAccount(t, w.store, "alice", "tok-a", false)
	ws, _ := w.ws.CreateWorkstream(user.ID, "Ship it", "", "goal")
	lead := w.get(t, ws.LeadExecutionID)
	w.setState(t, lead, StateCompleted, map[string]any{
		"session_id": "ses-old", "session_path": "/backup/lead",
		"chat_log": string(chatLogJSON(t, ChatMessage{Role: "user", Content: "t"}, ChatMessage{Role: "assistant", Content: "ok"})),
	})
	lead = w.get(t, lead.ID)
	w.agent.asyncFn = func(ctx context.Context) error { return errors.New("model unavailable") }

	if _, err := w.o.resumeExecution(context.Background(), lead, "update"); err != nil {
		t.Fatal(err)
	}
	got := waitForState(t, w.testEnv, lead.ID, StateCompleted)
	if got.Attempt != 1 {
		t.Errorf("attempt = %d: the failed wake restarted the lead", got.Attempt)
	}
	for _, s := range w.states(t, lead.ID) {
		if s == StateRetrying || s == StateFailed {
			t.Errorf("failed wake went through %s", s)
		}
	}
}

// The run page follows a resumed lead live only if the chat relay is running
// for the resumed turn, as it is for the first one. A plain (non-workstream)
// resume is left as it was.
func TestResumedWorkstreamLeadStartsTheRunPageRelay(t *testing.T) {
	w := newWSEnv(t)
	w.o.chatRelay = NewChatRelay(w.store, NewSSEBroker())
	user := newTestAccount(t, w.store, "alice", "tok-a", false)
	ws, _ := w.ws.CreateWorkstream(user.ID, "Ship it", "", "goal")
	lead := w.get(t, ws.LeadExecutionID)
	w.setState(t, lead, StateCompleted, map[string]any{
		"session_id": "ses-old", "session_path": "/backup/lead",
		"chat_log": string(chatLogJSON(t, ChatMessage{Role: "user", Content: "t"}, ChatMessage{Role: "assistant", Content: "ok"})),
	})
	lead = w.get(t, lead.ID)
	w.agent.asyncFn = func(ctx context.Context) error { return nil }
	w.agent.idleOnSub = true
	w.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("done")}

	if _, err := w.o.resumeExecution(context.Background(), lead, "1 update(s) from your workstream"); err != nil {
		t.Fatal(err)
	}
	waitForState(t, w.testEnv, lead.ID, StateCompleted)
	w.o.chatRelay.mu.RLock()
	_, ok := w.o.chatRelay.relays[lead.ID]
	w.o.chatRelay.mu.RUnlock()
	if !ok {
		t.Error("no relay for the resumed lead: the run page would show nothing until the turn ends")
	}
}

// A resumed turn runs in a new sc-<execution> container with a new session.
// While it runs, the execution must point at them, so interrupting it and
// agent_status reach this turn rather than the first turn's stopped sandbox,
// and the proxies must attribute the container's calls (token spend, audit)
// to the execution.
func TestResumedTurnIsLiveForInterruptAndAttributedToItsExecution(t *testing.T) {
	w := newWSEnv(t)
	user := newTestAccount(t, w.store, "alice", "tok-a", false)
	ws, err := w.ws.CreateWorkstream(user.ID, "Ship it", "", "goal")
	if err != nil {
		t.Fatal(err)
	}
	w.ws.CreateTask(ws.ID, "one", "")
	ex, err := w.ws.StartWorker(ws.ID, "TASK-1", "brief", "")
	if err != nil {
		t.Fatal(err)
	}
	w.setState(t, ex, StateExecuting, map[string]any{
		"session_id": "ses-old", "session_path": "/backup/TASK-1",
		"chat_log": string(chatLogJSON(t, ChatMessage{Role: "user", Content: "t"}, ChatMessage{Role: "assistant", Content: "asking"})),
	})
	if err := w.o.askUser(ex.ID, "which word?"); err != nil {
		t.Fatal(err)
	}
	parked := w.get(t, ex.ID)

	// The resumed turn is accepted and keeps running (no idle event).
	w.agent.asyncFn = func(ctx context.Context) error { return nil }
	if err := w.o.AnswerExecution(context.Background(), parked, "pear", true); err != nil {
		t.Fatal(err)
	}
	var live *Execution
	waitFor(t, "the resumed turn to be recorded on the execution", func() bool {
		live = w.get(t, ex.ID)
		return live.State == StateExecuting && live.SessionID != "ses-old" && live.SessionID != ""
	})
	sb, err := w.store.GetSandbox(live.SandboxID)
	if err != nil || sb == nil || sb.ContainerID != "sc-"+ex.ID {
		t.Fatalf("execution points at sandbox %+v (err %v), want sc-%s", sb, err, ex.ID)
	}

	if err := w.o.interruptExecution(context.Background(), ex.ID); err != nil {
		t.Fatalf("interrupt the resumed turn: %v", err)
	}
	if ab := w.agent.abortList(); len(ab) != 1 || ab[0].SessionID != live.SessionID {
		t.Errorf("aborts = %+v, want the resumed session %s", ab, live.SessionID)
	}

	// Calls from the continuation container count for the execution, even
	// once the row has settled (the container still runs).
	llm := &LLMProxy{store: w.store}
	mcp := &MCPProxy{store: w.store}
	if got := llm.resolveExecutionID(sb.ID); got != ex.ID {
		t.Errorf("LLM proxy attributes %s's calls to %q, want %s", sb.ID, got, ex.ID)
	}
	w.setState(t, live, StateCompleted, nil)
	if got := mcp.resolveExecutionID(sb.ID); got != ex.ID {
		t.Errorf("MCP proxy attributes a settled execution's continuation to %q, want %s", got, ex.ID)
	}
	// A stopped continuation is attributed to nobody.
	if err := w.store.UpdateSandboxStatus(sb.ID, "stopped"); err != nil {
		t.Fatal(err)
	}
	if got := w.store.ExecutionForSandbox(sb.ID); got != "" {
		t.Errorf("stopped continuation attributed to %q", got)
	}
}
