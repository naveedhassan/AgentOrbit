package internal

import (
	"testing"
)

// finishTask moves a task through in_progress to a final status.
func (w *wsEnv) finishTask(t *testing.T, wsID, taskID, status string) {
	t.Helper()
	inProg := TaskInProgress
	if _, err := w.ws.UpdateTask(wsID, taskID, TaskUpdate{Status: &inProg}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ws.UpdateTask(wsID, taskID, TaskUpdate{Status: &status}); err != nil {
		t.Fatal(err)
	}
}

func (w *wsEnv) wsState(t *testing.T, id string) string {
	t.Helper()
	ws, err := w.store.GetWorkstream(id)
	if err != nil || ws == nil {
		t.Fatalf("workstream %s: %v", id, err)
	}
	return ws.State
}

func newIdleWorkstream(t *testing.T) (*wsEnv, *Workstream, *Execution) {
	t.Helper()
	w := newWSEnv(t)
	ws, err := w.ws.CreateWorkstream("", "Ship it", "", "goal")
	if err != nil {
		t.Fatal(err)
	}
	lead := w.get(t, ws.LeadExecutionID)
	w.setState(t, lead, StateCompleted, map[string]any{"session_path": "/backup/lead"})
	return w, ws, w.get(t, lead.ID)
}

func TestWorkstreamCompletesWhenEveryTaskIsFinishedAndTheLeadIsIdle(t *testing.T) {
	w, ws, _ := newIdleWorkstream(t)
	w.ws.CreateTask(ws.ID, "one", "")
	w.ws.CreateTask(ws.ID, "two", "")
	w.finishTask(t, ws.ID, "TASK-1", TaskDone)
	if got := w.wsState(t, ws.ID); got != WorkstreamActive {
		t.Fatalf("state = %s with TASK-2 still open, want active", got)
	}
	w.finishTask(t, ws.ID, "TASK-2", TaskCanceled)
	if got := w.wsState(t, ws.ID); got != WorkstreamCompleted {
		t.Errorf("state = %s, want completed (one done, one canceled, lead idle)", got)
	}
}

// The usual ending: the lead marks the last task done during its turn, and
// the workstream completes when that turn ends.
func TestWorkstreamCompletesWhenTheLeadsLastTurnEnds(t *testing.T) {
	w := newWSEnv(t)
	ws, _ := w.ws.CreateWorkstream("", "Ship it", "", "goal")
	lead := w.get(t, ws.LeadExecutionID)
	w.setState(t, lead, StateExecuting, nil)
	w.ws.CreateTask(ws.ID, "one", "")
	w.finishTask(t, ws.ID, "TASK-1", TaskDone)
	if got := w.wsState(t, ws.ID); got != WorkstreamActive {
		t.Fatalf("state = %s while the lead is still running its turn, want active", got)
	}
	if err := w.o.transition(w.get(t, lead.ID), StateCompleted, "done", nil); err != nil {
		t.Fatal(err)
	}
	if got := w.wsState(t, ws.ID); got != WorkstreamCompleted {
		t.Errorf("state = %s after the lead's turn ended, want completed", got)
	}
}

func TestWorkstreamStaysActiveWhileWorkIsOutstanding(t *testing.T) {
	t.Run("no tasks", func(t *testing.T) {
		w, ws, _ := newIdleWorkstream(t)
		w.ws.settleCompletion(ws.ID)
		if got := w.wsState(t, ws.ID); got != WorkstreamActive {
			t.Errorf("state = %s", got)
		}
	})
	t.Run("a task in review", func(t *testing.T) {
		w, ws, _ := newIdleWorkstream(t)
		w.ws.CreateTask(ws.ID, "one", "")
		w.finishTask(t, ws.ID, "TASK-1", TaskInReview)
		if got := w.wsState(t, ws.ID); got != WorkstreamActive {
			t.Errorf("state = %s", got)
		}
	})
	t.Run("a worker still running", func(t *testing.T) {
		w, ws, _ := newIdleWorkstream(t)
		w.ws.CreateTask(ws.ID, "one", "")
		w.ws.CreateTask(ws.ID, "two", "")
		worker := w.newExec(t, RoleWorker, StateExecuting)
		w.store.SetExecutionWorkstream(worker.ID, ws.ID, RoleWorker, "TASK-2")
		w.finishTask(t, ws.ID, "TASK-1", TaskDone)
		w.finishTask(t, ws.ID, "TASK-2", TaskCanceled)
		if got := w.wsState(t, ws.ID); got != WorkstreamActive {
			t.Errorf("state = %s with a worker still executing", got)
		}
		if err := w.o.transition(worker, StateCompleted, "done", nil); err != nil {
			t.Fatal(err)
		}
		// The worker ended without a report, which the lead has yet to read.
		if got := w.wsState(t, ws.ID); got != WorkstreamActive {
			t.Errorf("state = %s with the worker's closing event unread, want active", got)
		}
		pending, _ := w.store.UndeliveredEvents(ws.ID)
		var ids []int64
		for _, e := range pending {
			ids = append(ids, e.ID)
		}
		w.store.MarkEventsDelivered(ids, w.clock.Now())
		w.ws.settleCompletion(ws.ID)
		if got := w.wsState(t, ws.ID); got != WorkstreamCompleted {
			t.Errorf("state = %s once the lead has read everything, want completed", got)
		}
	})
	t.Run("events the lead has not seen", func(t *testing.T) {
		w, ws, _ := newIdleWorkstream(t)
		w.ws.CreateTask(ws.ID, "one", "")
		w.store.InsertEvent(ws.ID, EventProgress, `{"task_id":"TASK-1","summary":"late"}`, w.clock.Now())
		w.finishTask(t, ws.ID, "TASK-1", TaskDone)
		if got := w.wsState(t, ws.ID); got != WorkstreamActive {
			t.Errorf("state = %s with an undelivered event", got)
		}
	})
	t.Run("paused is left paused", func(t *testing.T) {
		w, ws, _ := newIdleWorkstream(t)
		w.ws.CreateTask(ws.ID, "one", "")
		w.ws.SetState(ws.ID, WorkstreamPaused)
		w.finishTask(t, ws.ID, "TASK-1", TaskDone)
		if got := w.wsState(t, ws.ID); got != WorkstreamPaused {
			t.Errorf("state = %s, a paused workstream must stay paused", got)
		}
	})
}

func TestCompletedWorkstreamReopensWhenATaskIsAdded(t *testing.T) {
	w, ws, _ := newIdleWorkstream(t)
	w.ws.CreateTask(ws.ID, "one", "")
	w.finishTask(t, ws.ID, "TASK-1", TaskDone)
	if got := w.wsState(t, ws.ID); got != WorkstreamCompleted {
		t.Fatalf("state = %s", got)
	}
	if _, err := w.ws.CreateTask(ws.ID, "follow-up", ""); err != nil {
		t.Fatal(err)
	}
	if got := w.wsState(t, ws.ID); got != WorkstreamActive {
		t.Errorf("state = %s after a new task, want active", got)
	}
}

func TestSettleAllCompletesFinishedWorkstreamsAtStartup(t *testing.T) {
	w := newWSEnv(t)
	user := newTestAccount(t, w.store, "alice", "tok-a", false) // owned, like real workstreams
	done, err := w.ws.CreateWorkstream(user.ID, "Finished", "", "goal")
	if err != nil {
		t.Fatal(err)
	}
	w.setState(t, w.get(t, done.LeadExecutionID), StateCompleted, nil)
	w.ws.CreateTask(done.ID, "one", "")
	// Finished before the rule existed: force the state back to active.
	w.finishTask(t, done.ID, "TASK-1", TaskDone)
	w.store.UpdateWorkstreamState(done.ID, WorkstreamActive)

	open, err := w.ws.CreateWorkstream(user.ID, "Still going", "", "goal")
	if err != nil {
		t.Fatal(err)
	}
	w.ws.CreateTask(open.ID, "todo", "")

	w.ws.SettleAll()

	if got := w.wsState(t, done.ID); got != WorkstreamCompleted {
		t.Errorf("finished workstream = %s, want completed", got)
	}
	if got := w.wsState(t, open.ID); got != WorkstreamActive {
		t.Errorf("unfinished workstream = %s, want active", got)
	}
}
