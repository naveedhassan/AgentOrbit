package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- fakes ----

// holdClock is a fakeClock whose After blocks until release, so a test can
// queue several events inside one debounce window.
type holdClock struct {
	*fakeClock
	ch chan time.Time
}

func newHoldClock() *holdClock {
	return &holdClock{fakeClock: newFakeClock(), ch: make(chan time.Time)}
}

func (c *holdClock) After(d time.Duration) <-chan time.Time {
	c.fakeClock.After(d) // record the wait
	return c.ch
}

func (c *holdClock) release() { close(c.ch) }

// callbackClock fires every wait at once and tells the test which wait it was.
type callbackClock struct {
	*fakeClock
	n  int
	fn func(n int)
}

func (c *callbackClock) After(d time.Duration) <-chan time.Time {
	c.n++
	c.fn(c.n)
	return c.fakeClock.After(d)
}

type fakeResumer struct {
	mu   sync.Mutex
	msgs []string
	ids  []string
	err  error
	// failTimes makes the next N resumes fail, then lets them succeed.
	failTimes int
}

func (r *fakeResumer) resumeExecution(ctx context.Context, ex *Execution, message string) (ResumeTarget, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return ResumeTarget{}, r.err
	}
	if r.failTimes > 0 {
		r.failTimes--
		return ResumeTarget{}, fmt.Errorf("opencode ready: %w", context.DeadlineExceeded)
	}
	r.msgs = append(r.msgs, message)
	r.ids = append(r.ids, ex.ID)
	return ResumeTarget{}, nil
}

func (r *fakeResumer) messages() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.msgs...)
}

// wakeEnv is a workstream whose lead has finished its first turn (completed
// with a saved session), with a fake resumer and a held debounce clock.
type wakeEnv struct {
	*wsEnv
	wsID    string
	lead    *Execution
	resumer *fakeResumer
	clock   *holdClock
}

func newWakeEnv(t *testing.T) *wakeEnv {
	t.Helper()
	w := newWSEnv(t)
	ws, err := w.ws.CreateWorkstream("", "Ship it", "", "goal")
	if err != nil {
		t.Fatal(err)
	}
	lead := w.get(t, ws.LeadExecutionID)
	w.setState(t, lead, StateCompleted, map[string]any{"session_path": "/data/sessions/lead.db"})
	lead.SessionPath = "/data/sessions/lead.db"
	r := &fakeResumer{}
	hc := newHoldClock()
	w.ws.resumer = r
	w.ws.clock = hc
	return &wakeEnv{wsEnv: w, wsID: ws.ID, lead: lead, resumer: r, clock: hc}
}

func (w *wakeEnv) report(t *testing.T, kind, task, summary string) {
	t.Helper()
	if err := w.ws.ReportStatus(w.wsID, "exec-"+task+"-xxxxxxxx", task, kind, summary); err != nil {
		t.Fatal(err)
	}
}

// ---- batching ----

func TestWakeBatchOfThreeEventsResumesLeadOnce(t *testing.T) {
	w := newWakeEnv(t)
	w.report(t, "done", "TASK-1", "login page built")
	w.report(t, "done", "TASK-2", "api built")
	w.report(t, "blocked", "TASK-3", "needs a database url")

	if got := w.resumer.messages(); len(got) != 0 {
		t.Fatalf("resumed before the debounce elapsed: %v", got)
	}
	w.clock.release()
	waitFor(t, "one resume", func() bool { return len(w.resumer.messages()) == 1 })

	msg := w.resumer.messages()[0]
	for _, want := range []string{"3 update(s)", "TASK-1 done", "login page built", "TASK-2 done", "TASK-3 blocked", "needs a database url"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
	if pending, _ := w.store.UndeliveredEvents(w.wsID); len(pending) != 0 {
		t.Errorf("%d events still undelivered", len(pending))
	}
	// the debounce was waited for exactly once
	if waits := w.clock.Waits(); len(waits) != 1 || waits[0] != DefaultWakeDebounce {
		t.Errorf("debounce waits = %v", waits)
	}
	time.Sleep(20 * time.Millisecond)
	if n := len(w.resumer.messages()); n != 1 {
		t.Errorf("resumes = %d, want 1", n)
	}
}

func TestWakeNeverRunsTwoLeadsAndLeftoversWakeOnTurnEnd(t *testing.T) {
	w := newWakeEnv(t)
	w.clock.release() // no debounce hold in this test
	w.report(t, "done", "TASK-1", "first")
	waitFor(t, "first resume", func() bool { return len(w.resumer.messages()) == 1 })

	// the lead's resumed turn is running: new events wait
	w.report(t, "done", "TASK-2", "second")
	time.Sleep(30 * time.Millisecond)
	if n := len(w.resumer.messages()); n != 1 {
		t.Fatalf("a second lead was resumed while the first runs (%d resumes)", n)
	}

	// when its turn ends, the leftovers trigger exactly one more resume
	w.ws.onResumeDone(w.lead.ID)
	waitFor(t, "second resume", func() bool { return len(w.resumer.messages()) == 2 })
	if msg := w.resumer.messages()[1]; !strings.Contains(msg, "TASK-2") || strings.Contains(msg, "TASK-1") {
		t.Errorf("second message = %s", msg)
	}
	w.ws.onResumeDone(w.lead.ID)
	time.Sleep(30 * time.Millisecond)
	if n := len(w.resumer.messages()); n != 2 {
		t.Errorf("resumes = %d, want 2", n)
	}
}

func TestWakeWaitsForLeadFirstTurnThenFiresOnCompletion(t *testing.T) {
	w := newWSEnv(t)
	ws, err := w.ws.CreateWorkstream("", "Ship it", "", "goal")
	if err != nil {
		t.Fatal(err)
	}
	r := &fakeResumer{}
	w.ws.resumer = r
	hc := newHoldClock()
	hc.release()
	w.ws.clock = hc
	lead := w.get(t, ws.LeadExecutionID)
	w.setState(t, lead, StateExecuting, nil)

	if err := w.ws.ReportStatus(ws.ID, "e1", "TASK-1", "done", "built"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	if n := len(r.messages()); n != 0 {
		t.Fatalf("lead resumed during its first turn (%d)", n)
	}

	// first turn ends: the lead completes and the session is saved
	lead.SessionPath = "/data/sessions/lead.db"
	if err := w.o.transition(lead, StateCompleted, "done", nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "wake after the first turn", func() bool { return len(r.messages()) == 1 })
}

func TestWakeRetriesWhileLeadSessionIsBeingSaved(t *testing.T) {
	w := newWakeEnv(t)
	w.store.db.Exec(`UPDATE executions SET session_path = '' WHERE id = ?`, w.lead.ID)
	// every debounce wait fires at once; the session appears on the third
	calls := 0
	w.ws.clock = &callbackClock{fakeClock: w.clock.fakeClock, fn: func(n int) {
		calls = n
		if n == 3 {
			w.store.db.Exec(`UPDATE executions SET session_path = '/data/sessions/lead.db' WHERE id = ?`, w.lead.ID)
		}
	}}
	w.report(t, "done", "TASK-1", "x")
	waitFor(t, "resume once the session exists", func() bool { return len(w.resumer.messages()) == 1 })
	if calls != 3 {
		t.Errorf("debounce waits = %d, want 3", calls)
	}
}

func TestWakeResumeFailureKeepsEventsPending(t *testing.T) {
	w := newWakeEnv(t)
	w.clock.release()
	w.resumer.err = context.DeadlineExceeded
	w.report(t, "done", "TASK-1", "x")
	waitFor(t, "failed attempt", func() bool {
		w.ws.wakeMu.Lock()
		defer w.ws.wakeMu.Unlock()
		return !w.ws.leadBusy[w.wsID] && !w.ws.scheduled[w.wsID]
	})
	time.Sleep(20 * time.Millisecond)
	if pending, _ := w.store.UndeliveredEvents(w.wsID); len(pending) != 1 {
		t.Errorf("pending = %d, want 1", len(pending))
	}
}

func TestWakeRecoverySchedulesPendingInbox(t *testing.T) {
	w := newWakeEnv(t)
	w.clock.release()
	w.store.InsertEvent(w.wsID, "done", `{"task_id":"TASK-1","summary":"s"}`, w.clock.Now())
	w.ws.RecoverWakes()
	waitFor(t, "recovered wake", func() bool { return len(w.resumer.messages()) == 1 })
}

func TestWakeWorkerEndingWithoutReportIsReportedForIt(t *testing.T) {
	w := newWakeEnv(t)
	w.clock.release()
	ws := w.wsID
	mk := func(taskID string) *Execution {
		ex := w.newExec(t, RoleWorker, StateExecuting)
		w.store.SetExecutionWorkstream(ex.ID, ws, RoleWorker, taskID)
		return ex
	}
	silent, reported, dead := mk("TASK-1"), mk("TASK-2"), mk("TASK-3")

	w.ws.ctl = nil // this test ends the workers itself; no ending after the done report
	w.ws.ReportStatus(ws, reported.ID, "TASK-2", "done", "said so")
	waitFor(t, "first resume", func() bool { return len(w.resumer.messages()) == 1 })
	hold := newHoldClock() // keep the next three events in one batch
	w.ws.clock = hold
	w.ws.onResumeDone(w.lead.ID)

	if err := w.o.transition(silent, StateCompleted, "done", nil); err != nil {
		t.Fatal(err)
	}
	if err := w.o.transition(reported, StateCompleted, "done", nil); err != nil {
		t.Fatal(err)
	}
	if err := w.o.transition(dead, StateDeadLetter, "gave up", &Execution{Error: "boom"}); err != nil {
		t.Fatal(err)
	}
	hold.release()
	waitFor(t, "second resume", func() bool { return len(w.resumer.messages()) == 2 })
	msg := w.resumer.messages()[1]
	if !strings.Contains(msg, "TASK-1 done") || !strings.Contains(msg, "without a status report") {
		t.Errorf("silent worker not reported: %s", msg)
	}
	if !strings.Contains(msg, "TASK-3 failed") || !strings.Contains(msg, "boom") {
		t.Errorf("dead worker not reported: %s", msg)
	}
	if strings.Contains(msg, "TASK-2") {
		t.Errorf("a worker that already reported done was reported twice: %s", msg)
	}
}

// A worker that reported itself blocked and then ended has already told the
// lead where it stands; a synthetic "done" on top would contradict it.
func TestWakeBlockedWorkerEndingIsNotAlsoReportedDone(t *testing.T) {
	w := newWakeEnv(t)
	w.clock.release()
	ws := w.wsID
	mk := func(taskID string) *Execution {
		ex := w.newExec(t, RoleWorker, StateExecuting)
		w.store.SetExecutionWorkstream(ex.ID, ws, RoleWorker, taskID)
		return ex
	}
	blocked, silent := mk("TASK-1"), mk("TASK-2")

	w.ws.ReportStatus(ws, blocked.ID, "TASK-1", "blocked", "cannot clone")
	waitFor(t, "first resume", func() bool { return len(w.resumer.messages()) == 1 })
	hold := newHoldClock()
	w.ws.clock = hold
	w.ws.onResumeDone(w.lead.ID)

	if err := w.o.transition(blocked, StateCompleted, "done", nil); err != nil {
		t.Fatal(err)
	}
	if err := w.o.transition(silent, StateCompleted, "done", nil); err != nil {
		t.Fatal(err)
	}
	hold.release()
	waitFor(t, "second resume", func() bool { return len(w.resumer.messages()) == 2 })
	msg := w.resumer.messages()[1]
	if !strings.Contains(msg, "TASK-2 done") {
		t.Errorf("silent worker not reported: %s", msg)
	}
	if strings.Contains(msg, "TASK-1") {
		t.Errorf("a worker that reported blocked was also reported done: %s", msg)
	}
}

// A completed workstream is not closed to its lead: a late event wakes it and
// puts the workstream back to active while it deals with it.
func TestWakeReopensACompletedWorkstream(t *testing.T) {
	w := newWakeEnv(t)
	w.clock.release()
	if err := w.ws.SetState(w.wsID, WorkstreamCompleted); err != nil {
		t.Fatal(err)
	}
	w.report(t, "progress", "TASK-1", "a late note")
	waitFor(t, "lead woken", func() bool { return len(w.resumer.messages()) == 1 })
	if got := w.wsState(t, w.wsID); got != WorkstreamActive {
		t.Errorf("state = %s after waking the lead, want active", got)
	}
}

func TestWakeRejectedWorkerIsReportedToTheLead(t *testing.T) {
	w := newWakeEnv(t)
	w.clock.release()
	ex := w.newExec(t, RoleWorker, StateAwaitingApproval)
	w.store.SetExecutionWorkstream(ex.ID, w.wsID, RoleWorker, "TASK-1")

	if err := w.o.transition(ex, StateRejected, "operator rejected", nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "lead told", func() bool { return len(w.resumer.messages()) == 1 })
	msg := w.resumer.messages()[0]
	if !strings.Contains(msg, "TASK-1 failed") || !strings.Contains(msg, "rejected") {
		t.Errorf("rejection not reported to the lead: %s", msg)
	}
}

// ---- report_status tool ----

func TestBuiltinMCPReportStatusMovesTaskToReviewAndWakes(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	_, worker := w.addWorkerSandbox(t, ws, lead, "10.0.0.3")

	if _, err := w.call(t, lead, "report_status", `{"kind":"done","summary":"x"}`); err == nil || !strings.Contains(err.Error(), "not available to a lead") {
		t.Errorf("lead report_status = %v", err)
	}
	for _, bad := range []string{`{"kind":"nope","summary":"x"}`, `{"kind":"done","summary":""}`} {
		if _, err := w.call(t, worker, "report_status", bad); err == nil {
			t.Errorf("report_status %s should fail", bad)
		}
	}
	if _, err := w.call(t, worker, "report_status", `{"kind":"progress","summary":"halfway"}`); err != nil {
		t.Fatal(err)
	}
	if task, _ := w.ws.GetTask(ws.ID, "TASK-1"); task.Status != TaskInProgress {
		t.Errorf("progress changed the task to %s", task.Status)
	}
	if _, err := w.call(t, worker, "report_status", `{"kind":"done","summary":"shipped"}`); err != nil {
		t.Fatal(err)
	}
	if task, _ := w.ws.GetTask(ws.ID, "TASK-1"); task.Status != TaskInReview {
		t.Errorf("task = %s, want in_review", task.Status)
	}
	events, _ := w.store.UndeliveredEvents(ws.ID)
	if len(events) != 2 || events[1].Kind != "done" || !strings.Contains(events[1].Payload, "shipped") {
		t.Errorf("events = %+v", events)
	}
}

func TestWakeResumedLeadCanCallTools(t *testing.T) {
	// A resumed lead runs in an sc-<execution> container while its execution
	// row is completed; the orchestrator MCP service must still recognise it.
	w := newWSEnv(t)
	ws, err := w.ws.CreateWorkstream("", "Ship it", "", "goal")
	if err != nil {
		t.Fatal(err)
	}
	lead := w.get(t, ws.LeadExecutionID)
	w.setState(t, lead, StateCompleted, nil)
	sb := &Sandbox{ID: "scbox001", Subdomain: "scx-" + lead.ID[:8], ContainerID: "sc-" + lead.ID, ContainerIP: "10.0.0.9",
		TemplateID: RoleLead, Password: "pw", Status: "running", LastActive: w.clock.Now(), CreatedAt: w.clock.Now()}
	if err := w.store.CreateSandbox(sb); err != nil {
		t.Fatal(err)
	}
	if _, err := w.call(t, sb, "create_task", `{"title":"follow-up"}`); err != nil {
		t.Fatalf("resumed lead create_task: %v", err)
	}
}

// ---- timeouts ----

func (w *wsEnv) timedOutExec(t *testing.T, tmpl, role string, started, lastActivity time.Duration) *Execution {
	t.Helper()
	ex := w.newExec(t, tmpl, StateExecuting)
	w.store.SetExecutionWorkstream(ex.ID, "ws-1", role, "")
	cols := map[string]any{"started_at": w.clock.Now().Add(-started).Format(timeFormat)}
	if lastActivity >= 0 {
		cols["last_activity_at"] = w.clock.Now().Add(-lastActivity).Format(timeFormat)
	}
	w.setState(t, ex, StateExecuting, cols)
	return ex
}

func TestTimeoutSilentWorkerAt30MinutesButNotBefore(t *testing.T) {
	w := newWSEnv(t)
	silent := w.timedOutExec(t, RoleWorker, RoleWorker, 31*time.Minute, 31*time.Minute)
	quiet := w.timedOutExec(t, RoleWorker, RoleWorker, 2*time.Hour, 29*time.Minute)
	busy := w.timedOutExec(t, RoleWorker, RoleWorker, 2*time.Hour, 1*time.Minute)
	noActivityYet := w.timedOutExec(t, RoleWorker, RoleWorker, 20*time.Minute, -1) // > 15m, < 30m

	newTestExecutor(w.testEnv).processTimedOut(context.Background())

	if got := w.get(t, silent.ID); got.State != StateDeadLetter || !strings.Contains(got.Error, "no agent activity for 30m0s") {
		t.Errorf("silent: %s %q", got.State, got.Error)
	}
	for name, ex := range map[string]*Execution{"quiet 29m": quiet, "busy": busy, "20m without any event": noActivityYet} {
		if got := w.get(t, ex.ID).State; got != StateExecuting {
			t.Errorf("%s: %s, want still executing (a worker over 15 minutes is not killed)", name, got)
		}
	}
}

// A worker that timed out is not run again from scratch: it fails at once, the
// lead hears about it, and the lead decides whether to start another.
func TestTimeoutWorkerFailsAtOnceAndNeverRetries(t *testing.T) {
	w := newWSEnv(t)
	silent := w.timedOutExec(t, RoleWorker, RoleWorker, 31*time.Minute, 31*time.Minute)

	newTestExecutor(w.testEnv).processTimedOut(context.Background())

	got := w.get(t, silent.ID)
	if got.State != StateDeadLetter || got.Attempt != 1 {
		t.Fatalf("worker = %s attempt %d, want dead_letter on attempt 1", got.State, got.Attempt)
	}
	if s := w.states(t, silent.ID); len(s) != 2 || s[0] != StateTimedOut || s[1] != StateDeadLetter {
		t.Errorf("transitions = %v, want timed_out then dead_letter", s)
	}
}

func TestTimeoutWorkerCeilingAt4HoursEvenWhenActive(t *testing.T) {
	w := newWSEnv(t)
	over := w.timedOutExec(t, RoleWorker, RoleWorker, 4*time.Hour+time.Minute, 10*time.Second)
	under := w.timedOutExec(t, RoleWorker, RoleWorker, 3*time.Hour+59*time.Minute, 10*time.Second)

	newTestExecutor(w.testEnv).processTimedOut(context.Background())

	if got := w.get(t, over.ID); got.State != StateDeadLetter || !strings.Contains(got.Error, "timed out after 4h0m0s") {
		t.Errorf("over ceiling: %s %q", got.State, got.Error)
	}
	if got := w.get(t, under.ID).State; got != StateExecuting {
		t.Errorf("under ceiling: %s", got)
	}
}

func TestTimeoutLeadAndOtherTemplateDefaults(t *testing.T) {
	w := newWSEnv(t)
	leadSilent := w.timedOutExec(t, RoleLead, RoleLead, 20*time.Minute, 16*time.Minute)
	leadOK := w.timedOutExec(t, RoleLead, RoleLead, 50*time.Minute, 5*time.Minute)
	leadCeiling := w.timedOutExec(t, RoleLead, RoleLead, 61*time.Minute, 5*time.Minute)
	other := w.newExec(t, "auto", StateExecuting) // not in a workstream: 15 minutes
	w.setState(t, other, StateExecuting, map[string]any{"started_at": w.clock.Now().Add(-16 * time.Minute).Format(timeFormat)})

	newTestExecutor(w.testEnv).processTimedOut(context.Background())

	for name, tc := range map[string]struct {
		ex   *Execution
		want ExecutionState
	}{
		"lead silent 16m": {leadSilent, StateRetrying}, "lead active at 50m": {leadOK, StateExecuting},
		"lead past 1h": {leadCeiling, StateRetrying}, "other past 15m": {other, StateRetrying},
	} {
		if got := w.get(t, tc.ex.ID).State; got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
}

func TestTimeoutTemplateOverridesDefaults(t *testing.T) {
	w := newWSEnv(t)
	w.tmpls.templates[RoleWorker].ActivityTimeout = "5m"
	w.tmpls.templates[RoleWorker].CeilingTimeout = "10m"
	silent := w.timedOutExec(t, RoleWorker, RoleWorker, 6*time.Minute, 6*time.Minute)
	old := w.timedOutExec(t, RoleWorker, RoleWorker, 11*time.Minute, 1*time.Minute)
	newTestExecutor(w.testEnv).processTimedOut(context.Background())
	for _, ex := range []*Execution{silent, old} {
		if got := w.get(t, ex.ID).State; got != StateDeadLetter {
			t.Errorf("%s: %s", ex.ID[:6], got)
		}
	}
}

func TestTimeoutAwaitingApprovalTimeIsNotCounted(t *testing.T) {
	w := newWSEnv(t)
	// A worker started 3h30m ago, then waited 2h for approval: it has used
	// 1h30m, so after resuming it must not hit the 4h ceiling at once.
	ex := w.newExec(t, RoleWorker, StateAwaitingApproval)
	w.store.SetExecutionWorkstream(ex.ID, "ws-1", RoleWorker, "")
	start := w.clock.Now().Add(-210 * time.Minute)
	gated := w.clock.Now().Add(-120 * time.Minute)
	w.setState(t, ex, StateAwaitingApproval, map[string]any{
		"started_at": start.Format(timeFormat), "updated_at": gated.Format(timeFormat),
	})
	ex = w.get(t, ex.ID)

	if err := w.o.transition(ex, StateExecuting, "operator approved", nil); err != nil {
		t.Fatal(err)
	}
	got := w.get(t, ex.ID)
	if used := w.clock.Now().Sub(*got.StartedAt); used != 90*time.Minute {
		t.Errorf("time counted toward the ceiling = %v, want 1h30m", used)
	}
	_, last := w.store.ExecutionTimeoutInfo(ex.ID)
	if !last.Equal(w.clock.Now()) {
		t.Errorf("last_activity_at = %v, want now", last)
	}

	newTestExecutor(w.testEnv).processTimedOut(context.Background())
	if got := w.get(t, ex.ID).State; got != StateExecuting {
		t.Errorf("after approval: %s, want executing", got)
	}
	// while it is still parked it is never timed out by this loop
	parked := w.newExec(t, RoleWorker, StateAwaitingApproval)
	w.store.SetExecutionWorkstream(parked.ID, "ws-1", RoleWorker, "")
	w.setState(t, parked, StateAwaitingApproval, map[string]any{"started_at": w.clock.Now().Add(-10 * time.Hour).Format(timeFormat)})
	newTestExecutor(w.testEnv).processTimedOut(context.Background())
	if got := w.get(t, parked.ID).State; got != StateAwaitingApproval {
		t.Errorf("parked: %s", got)
	}
}

func TestTimeoutActivityHookTouchesLastActivity(t *testing.T) {
	w := newWSEnv(t)
	ex := w.timedOutExec(t, RoleWorker, RoleWorker, 40*time.Minute, 40*time.Minute)
	w.store.SetExecutionWorkstream(ex.ID, "ws-1", RoleWorker, "")
	w.agent.messages = []SessionMessagesResponse{assistantReply("ok")}
	w.agent.idleOnSub = true
	w.agent.asyncFn = func(ctx context.Context) error { return nil }

	if _, err := w.o.runAgentWithGates(context.Background(), w.agent, "addr:4096", "ses-1", "go", ex); err != nil {
		t.Fatal(err)
	}
	_, last := w.store.ExecutionTimeoutInfo(ex.ID)
	if !last.Equal(w.clock.Now()) {
		t.Errorf("last_activity_at = %v, want %v (set from the SSE event)", last, w.clock.Now())
	}
	w.clock.Advance(time.Minute)
	touch := w.o.activityToucher(ex.ID)
	touch()
	touch() // throttled: same instant
	if _, last := w.store.ExecutionTimeoutInfo(ex.ID); !last.Equal(w.clock.Now()) {
		t.Errorf("touch did not update: %v", last)
	}
}

// ---- prompt_async ----

func TestPromptAsyncWorkstreamRoleWaitsForIdleInsteadOfBlockingSend(t *testing.T) {
	w := newWSEnv(t)
	ex := w.newExec(t, RoleWorker, StateExecuting)
	w.store.SetExecutionWorkstream(ex.ID, "ws-1", RoleWorker, "")
	w.agent.asyncFn = func(ctx context.Context) error { return nil }
	w.agent.idleOnSub = true
	w.agent.messages = []SessionMessagesResponse{userMsg("go"), assistantReply("all done")}
	w.agent.sendFn = func(ctx context.Context, prompt string) (json.RawMessage, error) {
		t.Error("blocking SendMessage used although prompt_async was accepted")
		return nil, nil
	}

	resp, err := w.o.runAgentWithGates(context.Background(), w.agent, "addr:4096", "ses-1", "go", ex)
	if err != nil {
		t.Fatal(err)
	}
	if w.agent.asyncCalls != 1 {
		t.Errorf("PromptAsync calls = %d", w.agent.asyncCalls)
	}
	if !strings.Contains(string(resp), "all done") {
		t.Errorf("resp = %s", resp)
	}
}

func TestPromptAsyncFallsBackToBlockingSendWhenUnsupported(t *testing.T) {
	w := newWSEnv(t)
	ex := w.newExec(t, RoleWorker, StateExecuting)
	w.store.SetExecutionWorkstream(ex.ID, "ws-1", RoleWorker, "")
	// asyncFn nil: the fake answers ErrPromptAsyncUnsupported (a 404/405)
	w.agent.sendFn = func(ctx context.Context, prompt string) (json.RawMessage, error) {
		return json.RawMessage(`{"ok":"blocking"}`), nil
	}
	resp, err := w.o.runAgentWithGates(context.Background(), w.agent, "addr:4096", "ses-1", "go", ex)
	if err != nil || !strings.Contains(string(resp), "blocking") {
		t.Fatalf("resp=%s err=%v", resp, err)
	}
	if w.agent.asyncCalls != 1 {
		t.Errorf("PromptAsync calls = %d", w.agent.asyncCalls)
	}
}

func TestPromptAsyncOtherErrorsAreNotSwallowed(t *testing.T) {
	w := newWSEnv(t)
	ex := w.newExec(t, RoleWorker, StateExecuting)
	w.store.SetExecutionWorkstream(ex.ID, "ws-1", RoleWorker, "")
	w.agent.asyncErr = context.DeadlineExceeded
	if _, err := w.o.runAgentWithGates(context.Background(), w.agent, "addr:4096", "ses-1", "go", ex); err == nil {
		t.Fatal("want the prompt_async error")
	}
}

func TestPromptAsyncNotUsedOutsideWorkstreams(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateExecuting)
	e.agent.asyncFn = func(ctx context.Context) error { return nil }
	if _, err := e.o.runAgentWithGates(context.Background(), e.agent, "addr:4096", "ses-1", "go", ex); err != nil {
		t.Fatal(err)
	}
	if e.agent.asyncCalls != 0 {
		t.Errorf("a plain execution used prompt_async")
	}
}

func TestPromptAsyncClientStatusMapping(t *testing.T) {
	var path string
	var status int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.Method + " " + r.URL.Path
		w.WriteHeader(status)
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	c := NewOpenCodeClient("pw")

	status = http.StatusNoContent
	if err := c.PromptAsync(context.Background(), addr, "ses-1", "hi"); err != nil {
		t.Fatalf("204: %v", err)
	}
	if path != "POST /session/ses-1/prompt_async" {
		t.Errorf("request = %s", path)
	}
	for _, code := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		status = code
		if err := c.PromptAsync(context.Background(), addr, "ses-1", "hi"); err != ErrPromptAsyncUnsupported {
			t.Errorf("%d: err = %v, want ErrPromptAsyncUnsupported", code, err)
		}
	}
	status = http.StatusInternalServerError
	if err := c.PromptAsync(context.Background(), addr, "ses-1", "hi"); err == nil || err == ErrPromptAsyncUnsupported {
		t.Errorf("500: err = %v", err)
	}
}

func TestWIPPushedReachesTheLead(t *testing.T) {
	w, ws, ex, sb := timedOutWorker(t)
	w.rt.setLive(sb.ContainerID)
	w.rt.execFn = func(string, []string) ([]byte, error) { return []byte("WIP_PUSHED\n"), nil }

	runTimeouts(w.testEnv)

	events, err := w.store.UndeliveredEvents(ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	branch := TaskBranch(ws.ID, w.store.ExecutionTaskID(ex.ID)) + "-wip"
	var wip *WorkstreamEvent
	for i := range events {
		if events[i].Kind == EventWIPPushed {
			wip = &events[i]
		}
	}
	if wip == nil {
		t.Fatalf("no %s event in %+v", EventWIPPushed, events)
	}
	var p eventPayload
	json.Unmarshal([]byte(wip.Payload), &p)
	if p.Path != branch || p.ExecutionID != ex.ID {
		t.Errorf("payload = %+v", p)
	}
	if msg := summarizeEvents(events); !strings.Contains(msg, "wip_pushed") || !strings.Contains(msg, branch) {
		t.Errorf("lead message:\n%s", msg)
	}
}

func TestWIPPushFailureIsReported(t *testing.T) {
	w, ws, _, sb := timedOutWorker(t)
	w.rt.setLive(sb.ContainerID)
	w.rt.execFn = func(string, []string) ([]byte, error) {
		return []byte("remote: push rejected\n"), fmt.Errorf("exit status 1")
	}
	runTimeouts(w.testEnv)
	events, _ := w.store.UndeliveredEvents(ws.ID)
	found := false
	for _, e := range events {
		found = found || e.Kind == EventWIPFailed
		if e.Kind == EventWIPPushed {
			t.Error("a failed push was reported as pushed")
		}
	}
	if !found {
		t.Errorf("no %s event in %+v", EventWIPFailed, events)
	}
}

// ---- idle keep-alive ----

func TestWakeWithinIdleWindowReusesLeadContainer(t *testing.T) {
	w := newWSEnv(t)
	w.ws.clock = newFakeClock() // the debounce fires at once
	ws, err := w.ws.CreateWorkstream("", "Ship it", "", "goal")
	if err != nil {
		t.Fatal(err)
	}
	lead := w.get(t, ws.LeadExecutionID)
	if lead.TemplateID != w.leadTmpl {
		t.Fatalf("lead template = %s", lead.TemplateID)
	}
	// The first turn ended and its sb- container was kept (compiled lead: 10 minutes).
	sb := w.newSandbox(t, lead, "10.0.0.8")
	w.setState(t, lead, StateCompleted, map[string]any{
		"session_path": "/data/sessions/lead.db", "session_id": "ses-lead", "sandbox_id": sb.ID,
		"chat_log": `[{"role":"user","content":"goal"},{"role":"assistant","content":"planned"}]`,
	})
	w.rt.setLive("sb-" + lead.ID)
	if err := w.store.SetSandboxIdleUntil(sb.ID, w.clock.Now().Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	w.agent.messages = []SessionMessagesResponse{userMsg("update"), assistantReply("on it")}

	if err := w.ws.ReportStatus(ws.ID, "exec-TASK-1-xxxxxxxx", "TASK-1", "done", "login page built"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the lead turn in its kept container", func() bool {
		return strings.Contains(strings.Join(w.rt.callList(), ","), "preserve:sb-"+lead.ID)
	})
	if len(w.rt.suspended) != 0 {
		t.Fatalf("wake created a restore container (CreateContainerSuspended): %v", w.rt.suspended)
	}
	w.agent.mu.Lock()
	sent := append([]sentMessage(nil), w.agent.sent...)
	w.agent.mu.Unlock()
	if len(sent) != 1 || sent[0].SessionID != "ses-lead" || sent[0].Addr != "sb-"+lead.ID+":4096" ||
		!strings.Contains(sent[0].Prompt, "login page built") {
		t.Fatalf("sent = %+v, want the events in the lead's existing session", sent)
	}
	waitFor(t, "lead settles completed and is kept again", func() bool {
		got, _ := w.store.GetExecution(lead.ID)
		s, _ := w.store.GetSandbox(sb.ID)
		return got != nil && got.State == StateCompleted && s != nil && !s.IdleUntil.IsZero()
	})
	if len(w.rt.stoppedList()) != 0 {
		t.Fatalf("stopped = %v", w.rt.stoppedList())
	}
}

// A lead turn that started (the wake returned) but then failed, e.g. its
// kept container never took the prompt, used to leave its events marked
// delivered: the lead settled completed and was never woken again. The
// events go back to the inbox and the wake is retried.
func TestWakeFailedLeadTurnPutsItsEventsBackAndRetries(t *testing.T) {
	w := newWakeEnv(t)
	w.clock.release()
	w.report(t, "done", "TASK-1", "built it")
	waitFor(t, "first wake", func() bool { return len(w.resumer.messages()) == 1 })
	if pending, _ := w.store.UndeliveredEvents(w.wsID); len(pending) != 0 {
		t.Fatalf("pending after the wake = %d", len(pending))
	}
	// An event delivered elsewhere (a PR event routed to a worker) is not
	// part of the lead's turn and stays delivered.
	other, _ := w.store.InsertEvent(w.wsID, EventPR, `{"summary":"routed"}`, w.clock.Now())
	w.store.MarkEventsDelivered([]int64{other}, w.clock.Now())

	w.ws.onResumeDone(w.lead.ID) // the turn ended...
	w.ws.onResumeFailed(w.lead.ID, errors.New("prompt async: context deadline exceeded"))

	pending, _ := w.store.UndeliveredEvents(w.wsID)
	if len(pending) != 1 || !strings.Contains(pending[0].Payload, "built it") {
		t.Fatalf("pending = %+v, want the failed turn's event back", pending)
	}
	acts, _ := w.store.ListActivity(w.wsID, 0, 50)
	found := false
	for _, a := range acts {
		found = found || a.Name == "lead_resume_failed"
	}
	if !found {
		t.Error("no lead_resume_failed notice")
	}
	waitFor(t, "retried wake", func() bool { return len(w.resumer.messages()) == 2 })
	if !strings.Contains(w.resumer.messages()[1], "built it") {
		t.Errorf("retry message = %s", w.resumer.messages()[1])
	}
}

// A message_agent resume whose turn fails after starting tells the lead.
func TestFailedWorkerMessageTurnTellsTheLead(t *testing.T) {
	w := newWakeEnv(t)
	ex := w.newExec(t, RoleWorker, StateCompleted)
	w.store.SetExecutionWorkstream(ex.ID, w.wsID, RoleWorker, "TASK-2")
	w.ws.onResumeFailed(ex.ID, errors.New("prompt async: timeout"))
	pending, _ := w.store.UndeliveredEvents(w.wsID)
	if len(pending) != 1 || pending[0].Kind != EventMessageFailed || !strings.Contains(pending[0].Payload, "TASK-2") ||
		!strings.Contains(pending[0].Payload, "message_agent") {
		t.Fatalf("events = %+v", pending)
	}
}
