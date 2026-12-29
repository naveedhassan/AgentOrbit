package internal

import (
	"strings"
	"testing"
	"time"
)

// startedTask makes a workstream with TASK-1 handed to a worker, and returns
// the lead's sandbox for tool calls.
func startedTask(t *testing.T) (*wsEnv, *Workstream, *Sandbox, *Execution) {
	t.Helper()
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.5")
	if _, err := w.ws.CreateTask(ws.ID, "one", ""); err != nil {
		t.Fatal(err)
	}
	worker, err := w.ws.StartWorker(ws.ID, "TASK-1", "brief", "")
	if err != nil {
		t.Fatal(err)
	}
	return w, ws, lead, worker
}

func (w *wsEnv) taskStatus(t *testing.T, wsID, id string) string {
	t.Helper()
	task, err := w.ws.GetTask(wsID, id)
	if err != nil {
		t.Fatal(err)
	}
	return task.Status
}

func TestLeadCannotMarkDoneWhileTheTasksWorkerIsStillRunning(t *testing.T) {
	w, ws, lead, worker := startedTask(t)
	w.setState(t, worker, StateExecuting, nil)

	for _, status := range []string{"done", "in_review"} {
		_, err := w.call(t, lead, "update_task", `{"id":"TASK-1","status":"`+status+`"}`)
		if err == nil || !strings.Contains(err.Error(), "still running") {
			t.Errorf("%s while the worker runs: err = %v, want a 'still running' refusal", status, err)
		}
	}
	if got := w.taskStatus(t, ws.ID, "TASK-1"); got != TaskInProgress {
		t.Errorf("task = %s, want unchanged in_progress", got)
	}
	if _, err := w.call(t, lead, "update_task", `{"id":"TASK-1","status":"canceled"}`); err != nil {
		t.Errorf("canceling a task with a running worker must stay possible: %v", err)
	}
}

func TestLeadCanMarkDoneOnceTheWorkerReportedDone(t *testing.T) {
	w, ws, lead, worker := startedTask(t)
	w.setState(t, worker, StateExecuting, nil)
	if err := w.ws.ReportStatus(ws.ID, worker.ID, "TASK-1", "done", "shipped"); err != nil {
		t.Fatal(err)
	}
	w.setState(t, worker, StateCompleted, nil)
	if got := w.taskStatus(t, ws.ID, "TASK-1"); got != TaskInReview {
		t.Fatalf("after the worker's report the task is %s, want in_review", got)
	}
	if _, err := w.call(t, lead, "update_task", `{"id":"TASK-1","status":"done"}`); err != nil {
		t.Errorf("done after a worker's done report: %v", err)
	}
}

// The done report wakes the lead while the worker is still winding down (its
// turn ending, output being collected). That must not make the lead's close
// fail: nothing wakes the lead again when the worker ends, so the workstream
// stalled with the task in review. Seen live on the verify stack.
func TestLeadCanMarkDoneWhileAWorkerThatReportedDoneWindsDown(t *testing.T) {
	w, ws, lead, worker := startedTask(t)
	turn := w.clock.Now().Add(-time.Minute).UTC().Format(timeFormat)
	w.setState(t, worker, StateExecuting, map[string]any{"started_at": turn})
	if err := w.ws.ReportStatus(ws.ID, worker.ID, "TASK-1", "done", "counted 1 file"); err != nil {
		t.Fatal(err)
	}
	for _, st := range []ExecutionState{StateExecuting, StateCollecting} {
		w.setState(t, worker, st, nil)
		if err := w.ws.CheckLeadMayClose(ws.ID, "TASK-1", TaskDone); err != nil {
			t.Errorf("worker %s after its done report: %v", st, err)
		}
	}
	if _, err := w.call(t, lead, "update_task", `{"id":"TASK-1","status":"done"}`); err != nil {
		t.Fatalf("done while the reporting worker winds down: %v", err)
	}
	if got := w.taskStatus(t, ws.ID, "TASK-1"); got != TaskDone {
		t.Errorf("task = %s, want done", got)
	}
}

// A done report from an earlier turn does not count: a worker resumed since
// (a message, a PR fix) is working again, even with the task still in review.
func TestLeadCannotCloseWhileAResumedWorkerRuns(t *testing.T) {
	w, ws, lead, worker := startedTask(t)
	w.setState(t, worker, StateExecuting, map[string]any{"started_at": w.clock.Now().Add(-time.Hour).UTC().Format(timeFormat)})
	if err := w.ws.ReportStatus(ws.ID, worker.ID, "TASK-1", "done", "first pass"); err != nil {
		t.Fatal(err)
	}
	w.setState(t, worker, StateExecuting, map[string]any{"started_at": w.clock.Now().Add(time.Minute).UTC().Format(timeFormat)})
	_, err := w.call(t, lead, "update_task", `{"id":"TASK-1","status":"done"}`)
	if err == nil || !strings.Contains(err.Error(), "still running") {
		t.Errorf("done while a resumed worker runs: err = %v, want a 'still running' refusal", err)
	}
}

// A worker that ended without reporting done (failed, blocked) has not
// finished the task; the lead must say so deliberately, not mark it done.
func TestLeadCannotMarkDoneForAWorkerThatNeverReportedDone(t *testing.T) {
	w, ws, lead, worker := startedTask(t)
	w.setState(t, worker, StateDeadLetter, nil)

	_, err := w.call(t, lead, "update_task", `{"id":"TASK-1","status":"done"}`)
	if err == nil || !strings.Contains(err.Error(), "did not report") {
		t.Fatalf("done for a dead worker: err = %v, want a 'did not report' refusal", err)
	}
	if got := w.taskStatus(t, ws.ID, "TASK-1"); got != TaskInProgress {
		t.Errorf("task = %s, want unchanged", got)
	}
	// The explicit route: the lead took the work over and sends it to review.
	if _, err := w.call(t, lead, "update_task", `{"id":"TASK-1","status":"in_review"}`); err != nil {
		t.Fatalf("in_review after the worker ended: %v", err)
	}
	if _, err := w.call(t, lead, "update_task", `{"id":"TASK-1","status":"done"}`); err != nil {
		t.Errorf("done after review: %v", err)
	}
}

// A task nobody was assigned to is the lead's own work.
func TestLeadCanMarkItsOwnTaskDone(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.5")
	w.ws.CreateTask(ws.ID, "mine", "")
	for _, status := range []string{"in_progress", "done"} {
		if _, err := w.call(t, lead, "update_task", `{"id":"TASK-1","status":"`+status+`"}`); err != nil {
			t.Fatalf("%s: %v", status, err)
		}
	}
}

// The operator's own REST route is not limited by the lead's rule.
func TestOperatorCanStillForceATaskDone(t *testing.T) {
	w, ws, _, worker := startedTask(t)
	w.setState(t, worker, StateExecuting, nil)
	done := TaskDone
	if _, err := w.ws.UpdateTask(ws.ID, "TASK-1", TaskUpdate{Status: &done}); err != nil {
		t.Errorf("operator update: %v", err)
	}
}
