package internal

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func gateEvent(id, tool string) *PermissionEvent {
	return &PermissionEvent{ID: id, ToolType: tool, Title: "Run " + tool}
}

func TestRunAgentWithGatesReturnsGateErrorForUnsafeTool(t *testing.T) {
	e := newTestEnv(t)
	e.agent.gate = gateEvent("perm-1", "bash")
	release := make(chan struct{})
	e.agent.sendFn = func(ctx context.Context, prompt string) (json.RawMessage, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil, ctx.Err()
	}
	defer close(release)
	ex := e.newExec(t, "auto", StateExecuting)

	_, err := e.o.runAgentWithGates(context.Background(), e.agent, "addr:4096", "ses-1", "go", ex)

	var ge *GateError
	if !errors.As(err, &ge) || ge.Gate.ID != "perm-1" {
		t.Fatalf("err = %v, want GateError perm-1", err)
	}
}

func TestRunAgentWithGatesAutoApprovesSafeToolAtHighConfidence(t *testing.T) {
	e := newTestEnv(t)
	e.agent.gate = gateEvent("perm-2", "read")
	done := make(chan struct{})
	e.agent.sendFn = func(ctx context.Context, prompt string) (json.RawMessage, error) {
		<-done
		return json.RawMessage(`{"ok":true}`), nil
	}
	ex := e.newExec(t, "auto", StateExecuting)
	ex.Confidence = 0.95

	go func() {
		// Wait for the auto-approve to be recorded, then let SendMessage finish.
		for i := 0; i < 200; i++ {
			e.agent.mu.Lock()
			n := len(e.agent.permResp)
			e.agent.mu.Unlock()
			if n > 0 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		close(done)
	}()

	if _, err := e.o.runAgentWithGates(context.Background(), e.agent, "addr:4096", "ses-1", "go", ex); err != nil {
		t.Fatal(err)
	}
	if len(e.agent.permResp) != 1 || e.agent.permResp[0] != "perm-2:once" {
		t.Errorf("permission responses = %v", e.agent.permResp)
	}
}

func TestShouldAutoApprove(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateExecuting)
	cases := []struct {
		conf float64
		tool string
		want bool
	}{
		{0.95, "read", true},
		{0.9, "grep", true},
		{0.89, "read", false},
		{0.95, "bash", false},
		{0.95, "edit", false},
	}
	for _, c := range cases {
		ex.Confidence = c.conf
		if got := e.o.shouldAutoApprove(ex, gateEvent("p", c.tool)); got != c.want {
			t.Errorf("conf=%v tool=%s: %v, want %v", c.conf, c.tool, got, c.want)
		}
	}
	ex.TemplateID = "unknown"
	ex.Confidence = 1
	if e.o.shouldAutoApprove(ex, gateEvent("p", "read")) {
		t.Error("unknown template must never auto-approve")
	}
}

func TestHandlePermissionGateParksExecutionFor24h(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateExecuting)

	e.o.handlePermissionGate(ex, gateEvent("perm-9", "bash"))

	got := e.get(t, ex.ID)
	if got.State != StateAwaitingApproval {
		t.Fatalf("state=%s", got.State)
	}
	// permission_id is written by transition but never read back by the
	// store's execution queries, so only pending_action carries it.
	if got.PermissionID != "" {
		t.Errorf("permission_id = %q; characterization expects the store not to return it", got.PermissionID)
	}
	var col string
	if err := e.store.db.QueryRow(`SELECT COALESCE(permission_id,'') FROM executions WHERE id = ?`, ex.ID).Scan(&col); err != nil || col != "perm-9" {
		t.Errorf("permission_id column = %q (%v)", col, err)
	}
	pa := got.PendingAction
	if pa == nil || pa.Tool != "bash" || pa.PermissionID != "perm-9" || !pa.ExpiresAt.Equal(e.clock.Now().Add(24*time.Hour)) {
		t.Errorf("pending action = %+v", pa)
	}
}

func TestApproveSendsShortApprovedMessageNotWholePrompt(t *testing.T) {
	// Regression (base fix 2): after approval the agent gets a short
	// "approved" message, not the original prompt again.
	e := newTestEnv(t)
	e.agent.gate = gateEvent("perm-3", "bash")
	block := make(chan struct{})
	e.agent.sendFn = func(ctx context.Context, prompt string) (json.RawMessage, error) {
		select {
		case <-block:
		case <-ctx.Done():
		}
		return nil, ctx.Err()
	}
	ex := e.newExec(t, "auto", StateQueued)

	e.o.provisionSem <- struct{}{}
	e.o.provisionAndExecute(context.Background(), ex)
	close(block)

	parked := e.get(t, ex.ID)
	if parked.State != StateAwaitingApproval {
		t.Fatalf("state = %s, want awaiting_approval", parked.State)
	}
	if prompts := e.agent.sentPrompts(); len(prompts) != 1 {
		t.Fatalf("prompts before approve = %v", prompts)
	}

	// Approve: the agent now succeeds.
	e.agent.mu.Lock()
	e.agent.sendFn = nil
	e.agent.messages = []SessionMessagesResponse{userMsg("x"), assistantReply("finished")}
	e.agent.mu.Unlock()
	e.o.ContinueAfterGate(context.Background(), parked)

	prompts := e.agent.sentPrompts()
	if len(prompts) != 2 || prompts[1] != approvedResumeMessage {
		t.Errorf("prompts = %v; want the short approved message as the second prompt", prompts)
	}
	if strings.Contains(prompts[1], "do the thing") {
		t.Errorf("approve message must not repeat the original prompt: %q", prompts[1])
	}
	if got := e.get(t, ex.ID).State; got != StateCompleted {
		t.Errorf("state after approve = %s", got)
	}
	if !strings.Contains(string(e.get(t, ex.ID).Output), "finished") {
		t.Errorf("output = %s", e.get(t, ex.ID).Output)
	}
}

func TestContinueAfterGateWithoutSandboxFails(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateAwaitingApproval)
	ex.SandboxID = ""

	// handleExecutionError wraps a nil error here ("%w" of nil), which is not
	// retryable, so the execution fails.
	e.o.ContinueAfterGate(context.Background(), ex)

	if got := e.get(t, ex.ID).State; got != StateFailed {
		t.Errorf("state = %s, want failed", got)
	}
}
