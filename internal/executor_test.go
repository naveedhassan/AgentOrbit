package internal

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestExecutor(e *testEnv) *Executor {
	ex := NewExecutor(e.o, e.store, e.cfg, e.tmpls)
	ex.lastGC = e.clock.Now()
	return ex
}

// ---- queue -> provision -> run ----

func TestProcessQueuedProvisionsAndRunsToCompletion(t *testing.T) {
	e := newTestEnv(t)
	e.agent.messages = []SessionMessagesResponse{userMsg("do the thing"), assistantReply("all done")}
	ex := e.newExec(t, "auto", StateReceived)
	if err := e.o.transition(ex, StateQueued, "accepted", nil); err != nil {
		t.Fatal(err)
	}

	newTestExecutor(e).processQueued(context.Background())

	got := waitForState(t, e, ex.ID, StateCompleted)
	want := []ExecutionState{StateQueued, StateProvisioning, StateExecuting, StateExecuting, StateCollecting, StateDelivering, StateCompleted}
	gotStates := e.states(t, ex.ID)
	if strings.Join(statesToStrings(gotStates), ",") != strings.Join(statesToStrings(want), ",") {
		t.Errorf("states = %v, want %v", gotStates, want)
	}
	if got.SessionID != "ses-1" {
		t.Errorf("session id = %q", got.SessionID)
	}
	if prompts := e.agent.sentPrompts(); len(prompts) != 1 || prompts[0] != "do the thing" {
		t.Errorf("prompts = %v", prompts)
	}
	if len(e.rt.created) != 1 || e.rt.created[0] != "sb-"+ex.ID {
		t.Errorf("created = %v", e.rt.created)
	}
	// 2s opencode warm-up wait goes through the clock, not time.Sleep.
	if w := e.clock.Waits(); len(w) == 0 || w[0] != 2*time.Second {
		t.Errorf("clock waits = %v", w)
	}
	if !strings.Contains(string(got.Output), "all done") {
		t.Errorf("output = %s", got.Output)
	}
}

func TestProvisionWithoutConfidenceKeyRoutesToAwaitingApproval(t *testing.T) {
	// No _confidence in the output => 0 => ReviewFlagged => human gate,
	// unless the template sets bypass_review.
	e := newTestEnv(t)
	e.agent.messages = []SessionMessagesResponse{userMsg("x"), assistantReply("plain text")}
	ex := e.newExec(t, "gated", StateQueued)

	e.o.provisionSem <- struct{}{}
	e.o.provisionAndExecute(context.Background(), ex)

	got := e.get(t, ex.ID)
	if got.State != StateAwaitingApproval {
		t.Fatalf("state = %s, want awaiting_approval", got.State)
	}
	if got.PendingAction == nil || got.PendingAction.Tool != "confidence_review" {
		t.Errorf("pending action = %+v", got.PendingAction)
	}
	if want := e.clock.Now().Add(24 * time.Hour); !got.PendingAction.ExpiresAt.Equal(want) {
		t.Errorf("expires_at = %v, want %v", got.PendingAction.ExpiresAt, want)
	}
}

func TestProvisionTemplateNotFoundFails(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "missing", StateQueued)

	e.o.provisionSem <- struct{}{}
	e.o.provisionAndExecute(context.Background(), ex)

	got := e.get(t, ex.ID)
	if got.State != StateFailed || !strings.Contains(got.Error, "template not found") {
		t.Errorf("state=%s error=%q", got.State, got.Error)
	}
	if len(e.o.provisionSem) != 0 {
		t.Error("provision semaphore slot must be released")
	}
}

func TestProvisionContainerFailureRetries(t *testing.T) {
	e := newTestEnv(t)
	e.rt.createErr = errString("daemon unreachable")
	ex := e.newExec(t, "auto", StateQueued)

	e.o.provisionSem <- struct{}{}
	e.o.provisionAndExecute(context.Background(), ex)

	got := e.get(t, ex.ID)
	if got.State != StateRetrying || got.Attempt != 2 {
		t.Errorf("state=%s attempt=%d", got.State, got.Attempt)
	}
	if !strings.Contains(got.Error, "docker: daemon unreachable") {
		t.Errorf("error = %q", got.Error)
	}
}

func TestProvisionOpenCodeNotReadyRetriesOnlyIfMessageLooksRetryable(t *testing.T) {
	e := newTestEnv(t)
	e.agent.readyErr = errString("not ready")
	ex := e.newExec(t, "auto", StateQueued)

	e.o.provisionSem <- struct{}{}
	e.o.provisionAndExecute(context.Background(), ex)

	// "opencode ready: not ready" contains none of the retryable substrings.
	if got := e.get(t, ex.ID).State; got != StateFailed {
		t.Errorf("state = %s, want failed", got)
	}
}

func TestProvisionSendRetriesThreeTimesWithBackoffThenErrors(t *testing.T) {
	e := newTestEnv(t)
	e.agent.sendFn = func(ctx context.Context, prompt string) (json.RawMessage, error) { return nil, errString("boom") }
	ex := e.newExec(t, "auto", StateQueued)

	e.o.provisionSem <- struct{}{}
	e.o.provisionAndExecute(context.Background(), ex)

	if n := len(e.agent.sentPrompts()); n != 3 {
		t.Errorf("send attempts = %d, want 3", n)
	}
	if w := e.clock.Waits(); len(w) != 3 || w[1] != 500*time.Millisecond || w[2] != time.Second {
		t.Errorf("clock waits = %v", w)
	}
	if got := e.get(t, ex.ID).State; got != StateFailed {
		t.Errorf("state = %s", got)
	}
}

func TestProvisionInvokeWithNoParamsParksAsChat(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateQueued)
	ex.TriggerSource = "invoke"
	ex.Params = nil

	e.o.provisionSem <- struct{}{}
	e.o.provisionAndExecute(context.Background(), ex)

	if got := e.get(t, ex.ID); got.State != StateExecuting || got.SessionID == "" {
		t.Errorf("state=%s session=%q, want parked executing with a session", got.State, got.SessionID)
	}
	if n := len(e.agent.sentPrompts()); n != 0 {
		t.Errorf("sent %d prompts, want 0", n)
	}
}

func TestProvisionArtifactPathMismatchBug(t *testing.T) {
	// KNOWN BUG (research 1.5): files are mounted/written under artifacts/<exec id>
	// but collectArtifacts looks under artifacts/<sandbox id>. Phase 3 flips this.
	e := newTestEnv(t)
	e.agent.messages = []SessionMessagesResponse{userMsg("x"), assistantReply("done")}
	ex := e.newExec(t, "auto", StateQueued)
	dir := filepath.Join(e.dataDir, "artifacts", ex.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "report.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	e.o.provisionSem <- struct{}{}
	e.o.provisionAndExecute(context.Background(), ex)

	got := e.get(t, ex.ID)
	if got.State != StateCompleted {
		t.Fatalf("state = %s", got.State)
	}
	if len(got.Artifacts) != 0 {
		t.Errorf("artifacts = %v; characterization expects none because of the path mismatch", got.Artifacts)
	}
	if arts := e.o.collectArtifacts(ex.ID); len(arts) != 1 {
		t.Errorf("collectArtifacts(execID) = %v, want the file", arts)
	}
}

func TestProcessQueuedRespectsProvisionSemaphore(t *testing.T) {
	e := newTestEnv(t)
	e.o.provisionSem = make(chan struct{}, 1)
	e.o.provisionSem <- struct{}{} // full
	ex := e.newExec(t, "auto", StateQueued)

	newTestExecutor(e).processQueued(context.Background())
	time.Sleep(50 * time.Millisecond)

	if got := e.get(t, ex.ID).State; got != StateQueued {
		t.Errorf("state = %s, want still queued when the semaphore is full", got)
	}
	if len(e.rt.created) != 0 {
		t.Errorf("created = %v", e.rt.created)
	}
}

// ---- retry backoff ----

func TestProcessRetryingRequeuesOnlyAfterBackoff(t *testing.T) {
	e := newTestEnv(t)
	due := e.newExec(t, "auto", StateRetrying)
	notDue := e.newExec(t, "auto", StateRetrying)
	e.setState(t, due, StateRetrying, map[string]any{"next_retry_at": e.clock.Now().Add(-time.Second).Format(timeFormat)})
	e.setState(t, notDue, StateRetrying, map[string]any{"next_retry_at": e.clock.Now().Add(time.Minute).Format(timeFormat)})

	x := newTestExecutor(e)
	x.processRetrying(context.Background())

	if got := e.get(t, due.ID).State; got != StateQueued {
		t.Errorf("due: %s, want queued", got)
	}
	if got := e.get(t, notDue.ID).State; got != StateRetrying {
		t.Errorf("not due: %s, want retrying", got)
	}

	e.clock.Advance(2 * time.Minute)
	x.processRetrying(context.Background())
	if got := e.get(t, notDue.ID).State; got != StateQueued {
		t.Errorf("after advancing the clock: %s, want queued", got)
	}
}

// ---- timeout ----

func TestProcessTimedOutRetriesThenDeadLetters(t *testing.T) {
	e := newTestEnv(t)
	retry := e.newExec(t, "auto", StateExecuting)
	last := e.newExec(t, "auto", StateExecuting)
	started := e.clock.Now().Add(-16 * time.Minute).Format(timeFormat)
	e.setState(t, retry, StateExecuting, map[string]any{"started_at": started})
	e.setState(t, last, StateExecuting, map[string]any{"started_at": started, "attempt": 3})
	fresh := e.newExec(t, "auto", StateExecuting)
	e.setState(t, fresh, StateExecuting, map[string]any{"started_at": e.clock.Now().Add(-14 * time.Minute).Format(timeFormat)})

	newTestExecutor(e).processTimedOut(context.Background())

	if got := e.get(t, retry.ID); got.State != StateRetrying || got.Attempt != 2 || !strings.Contains(got.Error, "timed out after 15m0s") {
		t.Errorf("retry: state=%s attempt=%d error=%q", got.State, got.Attempt, got.Error)
	}
	if got := e.get(t, last.ID).State; got != StateDeadLetter {
		t.Errorf("last attempt: %s, want dead_letter", got)
	}
	if got := e.get(t, fresh.ID).State; got != StateExecuting {
		t.Errorf("fresh: %s, want untouched", got)
	}
	// executing -> timed_out -> retrying, with the timeout reason logged
	if s := e.states(t, retry.ID); len(s) != 2 || s[0] != StateTimedOut || s[1] != StateRetrying {
		t.Errorf("states = %v", s)
	}
}

func TestProcessTimedOutFallsBackToUpdatedAtAndCountsFromStart(t *testing.T) {
	// The timeout clock is started_at (or updated_at when unset), so a run that
	// parked in awaiting_approval and resumed keeps its original start time.
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateExecuting)
	e.setState(t, ex, StateExecuting, map[string]any{
		"started_at": "",
		"updated_at": e.clock.Now().Add(-20 * time.Minute).Format(timeFormat),
	})

	newTestExecutor(e).processTimedOut(context.Background())

	if got := e.get(t, ex.ID).State; got != StateRetrying {
		t.Errorf("state = %s, want retrying", got)
	}
}

// ---- approval expiry, stale delivery, GC ----

func TestProcessAwaitingApprovalExpiryDeadLettersAfter24h(t *testing.T) {
	e := newTestEnv(t)
	old := e.newExec(t, "auto", StateAwaitingApproval)
	recent := e.newExec(t, "auto", StateAwaitingApproval)
	e.setState(t, old, StateAwaitingApproval, map[string]any{"updated_at": e.clock.Now().Add(-25 * time.Hour).Format(timeFormat)})
	e.setState(t, recent, StateAwaitingApproval, map[string]any{"updated_at": e.clock.Now().Add(-23 * time.Hour).Format(timeFormat)})

	newTestExecutor(e).processAwaitingApprovalExpiry(context.Background())

	if got := e.get(t, old.ID); got.State != StateDeadLetter || got.Error != "approval timed out after 24h" {
		t.Errorf("old: state=%s error=%q", got.State, got.Error)
	}
	if s := e.states(t, old.ID); len(s) != 2 || s[0] != StateTimedOut || s[1] != StateDeadLetter {
		t.Errorf("states = %v", s)
	}
	if got := e.get(t, recent.ID).State; got != StateAwaitingApproval {
		t.Errorf("recent: %s", got)
	}
}

func TestProcessStaleDeliveringCompletesWhenNoAdapter(t *testing.T) {
	e := newTestEnv(t)
	stale := e.newExec(t, "auto", StateDelivering)
	e.setState(t, stale, StateDelivering, map[string]any{"updated_at": e.clock.Now().Add(-6 * time.Minute).Format(timeFormat)})

	newTestExecutor(e).processStaleDelivering(context.Background())

	if got := e.get(t, stale.ID).State; got != StateCompleted {
		t.Errorf("state = %s", got)
	}
}

func TestProcessGCStopsIdleSandboxesNotInUse(t *testing.T) {
	e := newTestEnv(t)
	idle := e.newExec(t, "auto", StateCompleted)
	busy := e.newExec(t, "auto", StateExecuting)
	idleSB := e.newSandbox(t, idle, "10.9.0.1")
	busySB := e.newSandbox(t, busy, "10.9.0.2")
	e.setState(t, busy, StateExecuting, map[string]any{"sandbox_id": busySB.ID})
	// ListIdleSandboxes compares against the real wall clock.
	old := time.Now().Add(-2 * time.Hour).UTC().Format(timeFormat)
	for _, id := range []string{idleSB.ID, busySB.ID} {
		if _, err := e.store.db.Exec(`UPDATE sandboxes SET last_active = ? WHERE id = ?`, old, id); err != nil {
			t.Fatal(err)
		}
	}

	x := newTestExecutor(e)
	x.processGC(context.Background()) // interval not elapsed yet
	if len(e.rt.stoppedList()) != 0 {
		t.Fatalf("GC ran before GCInterval elapsed: %v", e.rt.stoppedList())
	}

	e.clock.Advance(61 * time.Second)
	x.processGC(context.Background())

	if got := e.rt.stoppedList(); len(got) != 1 || got[0] != idleSB.ContainerID {
		t.Errorf("stopped = %v, want only %s", got, idleSB.ContainerID)
	}
	if s, _ := e.store.GetSandbox(idleSB.ID); s == nil || s.Status != "stopped" {
		t.Errorf("idle sandbox = %+v, want status stopped", s)
	}
	if s, _ := e.store.GetSandbox(busySB.ID); s == nil || s.Status != "running" {
		t.Errorf("busy sandbox = %+v, want untouched", s)
	}
}

func TestTickRunsSweepsInOrder(t *testing.T) {
	// One tick requeues a due retry and times out a stale run.
	e := newTestEnv(t)
	r := e.newExec(t, "auto", StateRetrying)
	e.setState(t, r, StateRetrying, map[string]any{"next_retry_at": e.clock.Now().Add(-time.Second).Format(timeFormat)})
	s := e.newExec(t, "auto", StateExecuting)
	e.setState(t, s, StateExecuting, map[string]any{"started_at": e.clock.Now().Add(-time.Hour).Format(timeFormat)})
	e.o.provisionSem = make(chan struct{}, 1)
	e.o.provisionSem <- struct{}{} // keep processQueued from provisioning

	newTestExecutor(e).tick(context.Background())

	if got := e.get(t, r.ID).State; got != StateQueued {
		t.Errorf("retry: %s", got)
	}
	if got := e.get(t, s.ID).State; got != StateRetrying {
		t.Errorf("stale: %s", got)
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func statesToStrings(in []ExecutionState) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = string(s)
	}
	return out
}
