package internal

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	f, err := os.CreateTemp("", "af-test-*.db")
	if err != nil {
		t.Fatalf("temp file: %v", err)
	}
	f.Close()
	store, err := NewStore(f.Name())
	if err != nil {
		os.Remove(f.Name())
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() {
		store.Close()
		os.Remove(f.Name())
	})
	return store
}

func testExecution() *Execution {
	now := now()
	return &Execution{
		ID:            uuid.New().String(),
		EventID:       uuid.New().String(),
		TriggerType:   "api",
		TriggerSource: "test",
		TemplateID:    "explorer",
		State:         StateReceived,
		Attempt:       1,
		MaxAttempts:   3,
		Params:        json.RawMessage(`{"key":"value"}`),
		CreatedAt:     now,
		UpdatedAt:     now,
	}
}

func TestExecutionDedup(t *testing.T) {
	s := newTestStore(t)
	ex := testExecution()

	if err := s.CreateExecution(ex); err != nil {
		t.Fatalf("first create: %v", err)
	}

	dup := testExecution()
	dup.EventID = ex.EventID
	if err := s.CreateExecution(dup); err != ErrDuplicateEventID {
		t.Fatalf("expected ErrDuplicateEventID, got: %v", err)
	}
}

func TestGetByStateQueued(t *testing.T) {
	s := newTestStore(t)
	ex := testExecution()
	ex.State = StateQueued
	if err := s.CreateExecution(ex); err != nil {
		t.Fatalf("create: %v", err)
	}

	execs, err := s.GetByState(StateQueued, "")
	if err != nil {
		t.Fatalf("get by state: %v", err)
	}
	if len(execs) != 1 {
		t.Fatalf("expected 1 queued execution, got %d", len(execs))
	}
}

func TestGetByStateRetryingWithElapsedBackoff(t *testing.T) {
	s := newTestStore(t)
	ex := testExecution()
	ex.State = StateRetrying

	past := now().Add(-10 * time.Minute)
	ex.NextRetryAt = &past
	if err := s.CreateExecution(ex); err != nil {
		t.Fatalf("create: %v", err)
	}

	future := now().Add(10 * time.Minute)
	ex2 := testExecution()
	ex2.State = StateRetrying
	ex2.NextRetryAt = &future
	if err := s.CreateExecution(ex2); err != nil {
		t.Fatalf("create ex2: %v", err)
	}

	nowStr := now().Format(timeFormat)
	execs, err := s.GetByState(StateRetrying, "next_retry_at <= ? AND next_retry_at != ''", nowStr)
	if err != nil {
		t.Fatalf("get retrying: %v", err)
	}
	if len(execs) != 1 {
		t.Fatalf("expected 1 retry with elapsed backoff, got %d", len(execs))
	}
}

func TestGetByStateTimedOutExecuting(t *testing.T) {
	s := newTestStore(t)
	ex := testExecution()
	ex.State = StateExecuting
	ex.UpdatedAt = now().Add(-20 * time.Minute)
	if err := s.CreateExecution(ex); err != nil {
		t.Fatalf("create: %v", err)
	}

	ex2 := testExecution()
	ex2.State = StateExecuting
	ex2.UpdatedAt = now()
	if err := s.CreateExecution(ex2); err != nil {
		t.Fatalf("create ex2: %v", err)
	}

	cutoff := now().Add(-15 * time.Minute).Format(timeFormat)
	execs, err := s.GetByState(StateExecuting, "updated_at <= ?", cutoff)
	if err != nil {
		t.Fatalf("get timed out: %v", err)
	}
	if len(execs) != 1 {
		t.Fatalf("expected 1 timed-out executing, got %d", len(execs))
	}
}

func TestGetNonTerminal(t *testing.T) {
	s := newTestStore(t)

	states := []ExecutionState{
		StateReceived, StateQueued, StateProvisioning, StateExecuting,
		StateCollecting, StateDelivering, StateRetrying,
		StateCompleted, StateFailed, StateDeadLetter,
	}

	var ids []string
	for _, st := range states {
		ex := testExecution()
		ex.State = st
		if err := s.CreateExecution(ex); err != nil {
			t.Fatalf("create %s: %v", st, err)
		}
		ids = append(ids, ex.ID)
	}

	execs, err := s.GetNonTerminal()
	if err != nil {
		t.Fatalf("get non-terminal: %v", err)
	}

	expected := len(states) - 3
	if len(execs) != expected {
		t.Fatalf("expected %d non-terminal, got %d", expected, len(execs))
	}

	for _, ex := range execs {
		if ex.State.IsTerminal() {
			t.Fatalf("non-terminal returned terminal state: %s", ex.State)
		}
	}
}

func TestListIdleSandboxes(t *testing.T) {
	s := newTestStore(t)

	userID := uuid.New().String()
	if err := s.CreateAccount(userID, "user-1", "hash", false); err != nil {
		t.Fatalf("create user: %v", err)
	}

	old := now().Add(-40 * time.Minute)
	recent := now().Add(-5 * time.Minute)

	idleSb := &Sandbox{
		ID:          "sb-idle",
		UserID:      userID,
		Subdomain:   "sx-idle",
		ContainerID: "c-idle",
		TemplateID:  "explorer",
		Password:    "pw",
		Status:      "running",
		LastActive:  old,
		CreatedAt:   old,
	}
	if err := s.CreateSandbox(idleSb); err != nil {
		t.Fatalf("create idle sandbox: %v", err)
	}

	activeSb := &Sandbox{
		ID:          "sb-active",
		UserID:      userID,
		Subdomain:   "sx-active",
		ContainerID: "c-active",
		TemplateID:  "explorer",
		Password:    "pw2",
		Status:      "running",
		LastActive:  recent,
		CreatedAt:   recent,
	}
	if err := s.CreateSandbox(activeSb); err != nil {
		t.Fatalf("create active sandbox: %v", err)
	}

	ex := testExecution()
	ex.State = StateExecuting
	ex.SandboxID = activeSb.ID
	if err := s.CreateExecution(ex); err != nil {
		t.Fatalf("create execution: %v", err)
	}

	idleList, err := s.ListIdleSandboxes(30 * time.Minute)
	if err != nil {
		t.Fatalf("list idle: %v", err)
	}

	if len(idleList) != 1 {
		t.Fatalf("expected 1 idle sandbox, got %d", len(idleList))
	}
	if idleList[0].ID != "sb-idle" {
		t.Fatalf("expected sb-idle, got %s", idleList[0].ID)
	}
}

func TestListIdleSandboxWithNonTerminalExecution(t *testing.T) {
	s := newTestStore(t)

	userID := uuid.New().String()
	if err := s.CreateAccount(userID, "user-2", "hash", false); err != nil {
		t.Fatalf("create user: %v", err)
	}

	old := now().Add(-40 * time.Minute)

	sb := &Sandbox{
		ID:          "sb-protected",
		UserID:      userID,
		Subdomain:   "sx-protected",
		ContainerID: "c-protected",
		TemplateID:  "explorer",
		Password:    "pw",
		Status:      "running",
		LastActive:  old,
		CreatedAt:   old,
	}
	if err := s.CreateSandbox(sb); err != nil {
		t.Fatalf("create: %v", err)
	}

	ex := testExecution()
	ex.State = StateExecuting
	ex.SandboxID = sb.ID
	if err := s.CreateExecution(ex); err != nil {
		t.Fatalf("create execution: %v", err)
	}

	idleList, err := s.ListIdleSandboxes(30 * time.Minute)
	if err != nil {
		t.Fatalf("list idle: %v", err)
	}

	if len(idleList) != 0 {
		t.Fatalf("expected 0 idle (protected by non-terminal exec), got %d", len(idleList))
	}
}

// A resumed lead runs in a restore container that no execution row points at.
// Its sandbox must not be collected as idle while its execution is running.
func TestIdleSandboxCollectionSkipsARunningResumedExecution(t *testing.T) {
	w := newWSEnv(t)
	ex := w.newExec(t, RoleLead, StateExecuting)
	old := now().Add(-40 * time.Minute)
	sb := &Sandbox{ID: "scbox002", Subdomain: "scx-" + ex.ID[:8], ContainerID: "sc-" + ex.ID, ContainerIP: "10.0.0.9",
		TemplateID: RoleLead, Password: "pw", Status: "running", LastActive: old, CreatedAt: old}
	if err := w.store.CreateSandbox(sb); err != nil {
		t.Fatal(err)
	}
	idle := func() bool {
		list, err := w.store.ListIdleSandboxes(30 * time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range list {
			if s.ID == sb.ID {
				return true
			}
		}
		return false
	}
	if idle() {
		t.Fatal("the restore container of an executing lead was collected as idle")
	}
	w.setState(t, ex, StateCompleted, nil)
	if !idle() {
		t.Error("once the turn is over the sandbox is idle and can be collected")
	}
}
