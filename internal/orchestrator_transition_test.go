package internal

import (
	"errors"
	"testing"
	"time"
)

// Characterization tests: they pin what transition and handleExecutionError do today.

func TestTransitionWritesRowAndStateLog(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateReceived)
	sub := e.broker.Subscribe(ex.ID)

	if err := e.o.transition(ex, StateQueued, "accepted", nil); err != nil {
		t.Fatalf("transition: %v", err)
	}

	got := e.get(t, ex.ID)
	if got.State != StateQueued {
		t.Errorf("state = %s, want queued", got.State)
	}
	log, _ := e.store.GetStateLog(ex.ID)
	if len(log) != 1 || log[0].FromState != StateReceived || log[0].ToState != StateQueued || log[0].Reason != "accepted" {
		t.Errorf("state_log = %+v", log)
	}
	select {
	case s := <-sub:
		if s != StateQueued {
			t.Errorf("published %s, want queued", s)
		}
	default:
		t.Error("expected SSE publish")
	}
}

func TestTransitionUsesClockForTimestamps(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateExecuting)
	e.clock.Advance(3 * time.Hour)

	if err := e.o.transition(ex, StateCompleted, "done", nil); err != nil {
		t.Fatal(err)
	}
	got := e.get(t, ex.ID)
	if got.CompletedAt == nil || !got.CompletedAt.Equal(e.clock.Now()) {
		t.Errorf("completed_at = %v, want %v", got.CompletedAt, e.clock.Now())
	}
	if !got.UpdatedAt.Equal(e.clock.Now()) {
		t.Errorf("updated_at = %v, want %v", got.UpdatedAt, e.clock.Now())
	}
}

func TestTransitionCASConflict(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateQueued)
	sub := e.broker.Subscribe(ex.ID)

	// Someone else moves the row first; our in-memory copy is stale.
	e.setState(t, e.get(t, ex.ID), StateProvisioning, nil)

	err := e.o.transition(ex, StateProvisioning, "creating container", nil)
	if !errors.Is(err, ErrStateConflict) {
		t.Fatalf("err = %v, want ErrStateConflict", err)
	}
	if log, _ := e.store.GetStateLog(ex.ID); len(log) != 0 {
		t.Errorf("state_log rows = %d, want 0 on conflict", len(log))
	}
	select {
	case s := <-sub:
		t.Errorf("unexpected publish %s on conflict", s)
	default:
	}
	// Known quirk: the caller's struct is mutated before the CAS check, so it
	// now claims the target state even though the transition was refused.
	if ex.State != StateProvisioning {
		t.Errorf("in-memory state = %s; characterization expects it to be mutated to the target", ex.State)
	}
}

func TestTransitionHasNoTransitionTable(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateCompleted)

	// A terminal execution can be moved anywhere; only the CAS on the current
	// state is enforced.
	if err := e.o.transition(ex, StateQueued, "illegal on paper", nil); err != nil {
		t.Fatalf("transition out of terminal state: %v", err)
	}
	if got := e.get(t, ex.ID).State; got != StateQueued {
		t.Errorf("state = %s", got)
	}
}

func TestTransitionAppliesOptionsAndKeepsEmptyOnes(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateExecuting)
	ex.Output = []byte(`{"keep":"me"}`)
	retry := e.clock.Now().Add(time.Minute)

	err := e.o.transition(ex, StateRetrying, "retry", &Execution{
		Attempt:     2,
		Error:       "boom",
		NextRetryAt: &retry,
		SessionID:   "ses-9",
	})
	if err != nil {
		t.Fatal(err)
	}
	got := e.get(t, ex.ID)
	if got.Attempt != 2 || got.Error != "boom" || got.SessionID != "ses-9" {
		t.Errorf("opts not applied: %+v", got)
	}
	if got.NextRetryAt == nil || !got.NextRetryAt.Equal(retry) {
		t.Errorf("next_retry_at = %v", got.NextRetryAt)
	}
	if string(got.Output) != `{"keep":"me"}` {
		t.Errorf("empty opts.Output must not clobber output, got %q", got.Output)
	}
}

func TestSubmitExecutionQueuesIt(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateReceived)
	ex2 := *ex
	ex2.ID, ex2.EventID = "other-id-1234", "other-event"
	if err := e.o.SubmitExecution(&ex2); err != nil {
		t.Fatal(err)
	}
	if got := e.get(t, "other-id-1234").State; got != StateQueued {
		t.Errorf("state = %s, want queued", got)
	}
}

func TestHandleExecutionErrorRetryable(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateExecuting)
	ex.Attempt = 1
	e.setState(t, ex, StateExecuting, map[string]any{"attempt": 1})

	e.o.handleExecutionError(ex, errors.New("docker: daemon down"))

	got := e.get(t, ex.ID)
	if got.State != StateRetrying || got.Attempt != 2 {
		t.Fatalf("state=%s attempt=%d, want retrying/2", got.State, got.Attempt)
	}
	want := e.clock.Now().Add(15 * time.Second) // 5s * 3^(2-1)
	if got.NextRetryAt == nil || !got.NextRetryAt.Equal(want) {
		t.Errorf("next_retry_at = %v, want %v", got.NextRetryAt, want)
	}
}

func TestHandleExecutionErrorNonRetryableFails(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateExecuting)

	e.o.handleExecutionError(ex, errors.New("template not found: nope"))

	got := e.get(t, ex.ID)
	if got.State != StateFailed || got.Error != "template not found: nope" {
		t.Errorf("state=%s error=%q", got.State, got.Error)
	}
	if got.CompletedAt == nil {
		t.Error("terminal state should set completed_at")
	}
}

func TestHandleExecutionErrorRetryableAtMaxAttemptsDeadLetters(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateExecuting)
	ex.Attempt = ex.MaxAttempts

	e.o.handleExecutionError(ex, errors.New("connection refused"))

	if got := e.get(t, ex.ID).State; got != StateDeadLetter {
		t.Errorf("state = %s, want dead_letter", got)
	}
}

func TestCleanupContainerStopsAndDeletesSandbox(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateExecuting)
	sb := e.newSandbox(t, ex, "10.9.0.1")
	ex.SandboxID = sb.ID
	e.rt.setLive("sb-" + ex.ID)

	e.o.cleanupContainer(ex)

	if got := e.rt.stoppedList(); len(got) != 1 || got[0] != "sb-"+ex.ID {
		t.Errorf("stopped = %v", got)
	}
	if s, _ := e.store.GetSandbox(sb.ID); s != nil {
		t.Error("sandbox row should be deleted")
	}
	if ex.SandboxID != "" {
		t.Error("ex.SandboxID should be cleared")
	}
}

func TestBackoffUsesConfig(t *testing.T) {
	e := newTestEnv(t)
	for attempt, want := range map[int]time.Duration{1: 5 * time.Second, 2: 15 * time.Second, 5: 5 * time.Minute} {
		if got := e.o.backoffDuration(attempt); got != want {
			t.Errorf("attempt %d: %v, want %v", attempt, got, want)
		}
	}
}
