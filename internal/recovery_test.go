package internal

import (
	"context"
	"testing"
	"time"
)

// Table of what RecoverOnStartup does to an execution found in each state.

func TestRecoverExecutionByState(t *testing.T) {
	type tc struct {
		name  string
		state ExecutionState
		setup func(t *testing.T, e *testEnv, ex *Execution)
		want  ExecutionState
		check func(t *testing.T, e *testEnv, ex *Execution)
	}
	cases := []tc{
		{name: "received is left alone", state: StateReceived, want: StateReceived},
		{name: "queued is left alone", state: StateQueued, want: StateQueued},
		{name: "retrying is left alone", state: StateRetrying, want: StateRetrying},
		{
			name: "provisioning requeues and force-removes the container", state: StateProvisioning,
			setup: func(t *testing.T, e *testEnv, ex *Execution) {
				// A crash between CreateSandbox and the executing transition leaves
				// a sandbox row that the execution does not reference yet.
				e.newSandbox(t, ex, "10.9.0.1")
				e.rt.setLive("sb-" + ex.ID)
			},
			want: StateQueued,
			check: func(t *testing.T, e *testEnv, ex *Execution) {
				if got := e.rt.removedList(); len(got) != 1 || got[0] != "sb-"+ex.ID {
					t.Errorf("removed = %v", got)
				}
				// Known gap: recovery only deletes the sandbox row through
				// ex.SandboxID, which is unset here, so the row leaks.
				if sbs, _ := e.store.ListSandboxes(nil); len(sbs) != 1 {
					t.Errorf("sandboxes = %d, characterization expects the orphan row to remain", len(sbs))
				}
			},
		},
		{
			name: "executing without sandbox or session requeues", state: StateExecuting,
			want: StateQueued,
		},
		{
			// Regression: recoverProvisioning deletes the sandbox row, so the requeue
			// must clear sandbox_id instead of rewriting the deleted id (FK violation).
			name: "executing whose container is gone is requeued without the dead sandbox", state: StateExecuting,
			setup: func(t *testing.T, e *testEnv, ex *Execution) {
				sb := e.newSandbox(t, ex, "10.9.0.1")
				e.setState(t, ex, StateExecuting, map[string]any{"sandbox_id": sb.ID, "session_id": "ses-1"})
			},
			want: StateQueued,
			check: func(t *testing.T, e *testEnv, ex *Execution) {
				if sbs, _ := e.store.ListSandboxes(nil); len(sbs) != 0 {
					t.Errorf("sandbox row should have been deleted, got %d", len(sbs))
				}
				got := e.get(t, ex.ID)
				if got.SandboxID != "" || got.SessionID != "" {
					t.Errorf("sandbox_id=%q session_id=%q, want both cleared", got.SandboxID, got.SessionID)
				}
			},
		},
		{
			name: "executing with live container but agent not ready stays executing", state: StateExecuting,
			setup: func(t *testing.T, e *testEnv, ex *Execution) {
				sb := e.newSandbox(t, ex, "10.9.0.1")
				e.setState(t, ex, StateExecuting, map[string]any{"sandbox_id": sb.ID, "session_id": "ses-1"})
				e.rt.setLive(sb.ContainerID)
				e.agent.readyErr = errString("still booting")
			},
			want: StateExecuting,
		},
		{
			name: "parked UI chat with live container stays executing", state: StateExecuting,
			setup: func(t *testing.T, e *testEnv, ex *Execution) {
				sb := e.newSandbox(t, ex, "10.9.0.1")
				e.setState(t, ex, StateExecuting, map[string]any{"sandbox_id": sb.ID, "session_id": "ses-1", "trigger_source": "invoke"})
				e.rt.setLive(sb.ContainerID)
			},
			want: StateExecuting,
		},
		{
			name: "parked UI chat whose container is gone fails", state: StateExecuting,
			setup: func(t *testing.T, e *testEnv, ex *Execution) {
				sb := e.newSandbox(t, ex, "10.9.0.1")
				e.setState(t, ex, StateExecuting, map[string]any{"sandbox_id": sb.ID, "session_id": "ses-1", "trigger_source": "invoke"})
			},
			want: StateFailed,
			check: func(t *testing.T, e *testEnv, ex *Execution) {
				if got := e.get(t, ex.ID).Error; got != "chat session lost on restart" {
					t.Errorf("error = %q", got)
				}
			},
		},
		{
			name: "collecting moves on to delivery and completes", state: StateCollecting,
			want: StateCompleted,
			check: func(t *testing.T, e *testEnv, ex *Execution) {
				want := []ExecutionState{StateDelivering, StateCompleted}
				got := e.states(t, ex.ID)
				if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
					t.Errorf("states = %v", got)
				}
			},
		},
		{name: "delivering completes", state: StateDelivering, want: StateCompleted},
		{name: "delivery_retrying completes", state: StateDeliveryRetrying, want: StateCompleted},
		{
			name: "timed_out with attempts left retries", state: StateTimedOut,
			want: StateRetrying,
			check: func(t *testing.T, e *testEnv, ex *Execution) {
				got := e.get(t, ex.ID)
				if got.Attempt != 2 || got.NextRetryAt == nil || !got.NextRetryAt.Equal(e.clock.Now().Add(15*time.Second)) {
					t.Errorf("attempt=%d next_retry=%v", got.Attempt, got.NextRetryAt)
				}
			},
		},
		{
			name: "timed_out at max attempts dead-letters", state: StateTimedOut,
			setup: func(t *testing.T, e *testEnv, ex *Execution) {
				e.setState(t, ex, StateTimedOut, map[string]any{"attempt": 3})
			},
			want: StateDeadLetter,
		},
		{
			name: "awaiting_approval with expired gate dead-letters", state: StateAwaitingApproval,
			setup: func(t *testing.T, e *testEnv, ex *Execution) {
				pa := &PendingAction{Tool: "bash", GatedAt: e.clock.Now().Add(-25 * time.Hour), ExpiresAt: e.clock.Now().Add(-time.Hour)}
				e.setState(t, ex, StateAwaitingApproval, map[string]any{"pending_action": pendingActionJSON(pa)})
			},
			want: StateDeadLetter,
		},
		{
			name: "awaiting_approval with valid gate is left alone", state: StateAwaitingApproval,
			setup: func(t *testing.T, e *testEnv, ex *Execution) {
				pa := &PendingAction{Tool: "bash", GatedAt: e.clock.Now(), ExpiresAt: e.clock.Now().Add(time.Hour)}
				e.setState(t, ex, StateAwaitingApproval, map[string]any{"pending_action": pendingActionJSON(pa)})
			},
			want: StateAwaitingApproval,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newTestEnv(t)
			ex := e.newExec(t, "auto", c.state)
			if c.setup != nil {
				c.setup(t, e, ex)
			}
			if err := e.o.RecoverOnStartup(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := e.get(t, ex.ID).State; got != c.want {
				t.Fatalf("state = %s, want %s", got, c.want)
			}
			if c.check != nil {
				c.check(t, e, ex)
			}
		})
	}
}

func TestRecoverOnStartupSkipsTerminalExecutions(t *testing.T) {
	e := newTestEnv(t)
	done := e.newExec(t, "auto", StateCompleted)
	dead := e.newExec(t, "auto", StateDeadLetter)

	if err := e.o.RecoverOnStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.get(t, done.ID).State != StateCompleted || e.get(t, dead.ID).State != StateDeadLetter {
		t.Error("terminal executions must not be touched")
	}
	if log, _ := e.store.GetStateLog(done.ID); len(log) != 0 {
		t.Errorf("state_log = %v", log)
	}
}

func TestRecoverExecutingMarksHalfDoneRunCompleteWithTwoMessages(t *testing.T) {
	t.Parallel()
	// KNOWN BUG: recovery treats any session with >= 2 messages as finished,
	// so a run that was still mid-turn is marked completed with a partial answer.
	e := newTestEnv(t)
	e.agent.messages = []SessionMessagesResponse{userMsg("go"), assistantReply("partial thought...")}
	ex := e.newExec(t, "auto", StateExecuting)
	sb := e.newSandbox(t, ex, "10.9.0.1")
	e.setState(t, ex, StateExecuting, map[string]any{"sandbox_id": sb.ID, "session_id": "ses-1"})
	e.rt.setLive(sb.ContainerID)

	done := make(chan struct{})
	go func() {
		e.o.recoverExecuting(context.Background(), e.get(t, ex.ID))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("recoverExecuting did not return")
	}

	got := e.get(t, ex.ID)
	if got.State != StateCompleted {
		t.Fatalf("state = %s, want completed", got.State)
	}
	if len(got.Output) == 0 || len(got.ChatLog) == 0 {
		t.Errorf("output/chat log not stored: %s / %s", got.Output, got.ChatLog)
	}
	if got := e.rt.stoppedList(); len(got) != 1 {
		t.Errorf("container should be cleaned up, stopped = %v", got)
	}
}

func TestRecoverExecutingSessionLostFails(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	e.agent.messagesFn = func() ([]SessionMessagesResponse, error) {
		return nil, errString("get messages: status 404: not found")
	}
	ex := e.newExec(t, "auto", StateExecuting)
	sb := e.newSandbox(t, ex, "10.9.0.1")
	e.setState(t, ex, StateExecuting, map[string]any{"sandbox_id": sb.ID, "session_id": "ses-1"})
	e.rt.setLive(sb.ContainerID)

	e.o.recoverExecuting(context.Background(), e.get(t, ex.ID))

	got := e.get(t, ex.ID)
	if got.State != StateFailed {
		t.Errorf("state = %s, want failed", got.State)
	}
}
