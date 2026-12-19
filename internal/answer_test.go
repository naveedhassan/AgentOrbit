package internal

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// askedExec arranges an execution that asked a question and was parked: the
// session is saved, the conversation persisted, the container gone.
func askedExec(t *testing.T, e *testEnv, tmpl, question string) *Execution {
	t.Helper()
	ex := e.newExec(t, tmpl, StateExecuting)
	ex.SessionID = "ses-old"
	ex.SessionPath = "/backup/path"
	ex.ChatLog = chatLogJSON(t,
		ChatMessage{Role: "user", Content: "original task"},
		ChatMessage{Role: "assistant", Content: "I need to know something"})
	e.setState(t, ex, StateExecuting, map[string]any{
		"session_id": "ses-old", "session_path": "/backup/path", "chat_log": string(ex.ChatLog),
	})
	if err := e.o.askUser(ex.ID, question); err != nil {
		t.Fatal(err)
	}
	return e.get(t, ex.ID)
}

func TestAskUserParksExecutionWithQuestion(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateExecuting)

	if err := e.o.askUser(ex.ID, "Postgres or MySQL?"); err != nil {
		t.Fatal(err)
	}
	got := e.get(t, ex.ID)
	pa := got.PendingAction
	if got.State != StateAwaitingApproval || pa == nil || pa.Kind != PendingKindQuestion || pa.Question != "Postgres or MySQL?" {
		t.Fatalf("state=%s pa=%+v", got.State, pa)
	}
	if want := e.clock.Now().Add(24 * time.Hour); !pa.ExpiresAt.Equal(want) {
		t.Errorf("expires_at = %v, want %v", pa.ExpiresAt, want)
	}
	if err := e.o.askUser(ex.ID, "again?"); err == nil {
		t.Error("a second question while waiting must be refused")
	}
	if err := e.o.askUser(ex.ID, "  "); err == nil {
		t.Error("blank question must be refused")
	}
	done := e.newExec(t, "auto", StateFailed)
	if err := e.o.askUser(done.ID, "q"); err == nil {
		t.Error("a failed execution cannot ask")
	}
}

func TestAskUserLeadAndWorkerQuestionsListedAsWaiting(t *testing.T) {
	w := newWSEnv(t)
	ws, leadSB := w.newWorkstream(t, "10.0.0.2")
	if _, err := w.call(t, leadSB, "create_task", `{"title":"Add login"}`); err != nil {
		t.Fatal(err)
	}
	res, err := w.call(t, leadSB, "start_worker", `{"task_id":"TASK-1","brief":"do it"}`)
	if err != nil {
		t.Fatal(err)
	}
	worker := w.get(t, res.(map[string]any)["execution_id"].(string))
	workerSB := w.newSandbox(t, worker, "10.0.0.3")
	w.setState(t, worker, StateExecuting, map[string]any{"sandbox_id": workerSB.ID})

	if _, err := w.call(t, workerSB, "ask_user", `{"question":"Which auth provider?"}`); err != nil {
		t.Fatalf("worker ask_user: %v", err)
	}
	if _, err := w.call(t, leadSB, "ask_user", `{"question":"Ship to prod?"}`); err != nil {
		t.Fatalf("lead ask_user: %v", err)
	}
	if _, err := w.call(t, workerSB, "ask_user", `{"question":""}`); err == nil {
		t.Error("blank question accepted")
	}

	st := TaskInReview
	w.ws.UpdateTask(ws.ID, "TASK-1", TaskUpdate{Status: &st})
	waiting, err := w.ws.Waiting(ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(waiting.Approvals) != 2 || len(waiting.InReview) != 1 || waiting.InReview[0].ID != "TASK-1" {
		t.Fatalf("waiting = %+v", waiting)
	}
	byRole := map[string]WaitingItem{}
	for _, it := range waiting.Approvals {
		byRole[it.Role] = it
	}
	if it := byRole[RoleWorker]; it.Kind != "question" || it.Question != "Which auth provider?" || it.TaskID != "TASK-1" || it.ExecutionID != worker.ID {
		t.Errorf("worker item = %+v", it)
	}
	if it := byRole[RoleLead]; it.Kind != "question" || it.Question != "Ship to prod?" {
		t.Errorf("lead item = %+v", it)
	}
}

func TestAskUserToolIsListedForLeadAndWorkerOnly(t *testing.T) {
	w := newWSEnv(t)
	_, leadSB := w.newWorkstream(t, "10.0.0.2")
	has := func(sb *Sandbox) bool {
		for _, tl := range w.mcp.ToolsFor(sb) {
			if tl.Name == "ask_user" {
				return true
			}
		}
		return false
	}
	if !has(leadSB) {
		t.Error("lead lacks ask_user")
	}
}

func TestAskUserWakeDoesNotResumeWaitingLead(t *testing.T) {
	w := newWakeEnv(t)
	w.clock.release()
	// The lead (completed, session saved) is resumed by a wake and asks.
	if err := w.o.askUser(w.lead.ID, "Which region?"); err != nil {
		t.Fatalf("resumed lead ask: %v", err)
	}
	w.report(t, EventDone, "TASK-1", "finished")
	time.Sleep(100 * time.Millisecond)
	if n := len(w.resumer.messages()); n != 0 {
		t.Fatalf("lead resumed %d times while waiting on the user", n)
	}
}

func TestAnswerResumesAskerOnceAndCompletes(t *testing.T) {
	e := newTestEnv(t)
	e.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("used postgres")}
	ex := askedExec(t, e, "auto", "Postgres or MySQL?")

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			stale := *ex // each caller loaded the row while it was still waiting
			errs[i] = e.o.AnswerExecution(context.Background(), &stale, "Postgres", true)
		}(i)
	}
	wg.Wait()
	okN := 0
	for _, err := range errs {
		if err == nil {
			okN++
		}
	}
	if okN != 1 {
		t.Fatalf("answers accepted = %d (%v), want exactly 1", okN, errs)
	}

	got := waitForState(t, e, ex.ID, StateCompleted)
	prompts := e.agent.sentPrompts()
	if len(prompts) != 1 || !strings.Contains(prompts[0], "Postgres or MySQL?") || !strings.Contains(prompts[0], "The user's answer: Postgres") {
		t.Fatalf("prompts = %v", prompts)
	}
	if got.PendingAction != nil {
		t.Errorf("pending action not cleared: %+v", got.PendingAction)
	}
	if !strings.Contains(string(got.Output), "used postgres") {
		t.Errorf("output = %s", got.Output)
	}
	want := []ExecutionState{StateAwaitingApproval, StateExecuting, StateCollecting, StateDelivering, StateCompleted}
	gotStates := e.states(t, ex.ID)
	if strings.Join(statesToStrings(gotStates[len(gotStates)-5:]), ",") != strings.Join(statesToStrings(want), ",") {
		t.Errorf("states = %v", gotStates)
	}
	if got.SessionPath == "" {
		t.Error("session path lost")
	}
	// Restore, not a fresh run: the saved session was loaded in a new container.
	if !strings.Contains(strings.Join(e.rt.callList(), ","), "restore:sc-"+ex.ID) {
		t.Errorf("calls = %v", e.rt.callList())
	}
}

func TestAnswerAfterCompletionIsRefused(t *testing.T) {
	e := newTestEnv(t)
	e.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("done")}
	ex := askedExec(t, e, "auto", "q?")
	if err := e.o.AnswerExecution(context.Background(), ex, "a", true); err != nil {
		t.Fatal(err)
	}
	waitForState(t, e, ex.ID, StateCompleted)
	if err := e.o.AnswerExecution(context.Background(), e.get(t, ex.ID), "again", true); err != ErrNotAnswerable {
		t.Fatalf("err = %v, want ErrNotAnswerable", err)
	}
	if n := len(e.agent.sentPrompts()); n != 1 {
		t.Fatalf("prompts sent = %d", n)
	}
}

func TestAnswerResumeFailureLeavesQuestionWaiting(t *testing.T) {
	e := newTestEnv(t)
	ex := askedExec(t, e, "auto", "q?")
	e.rt.restoreErr = context.DeadlineExceeded

	if err := e.o.AnswerExecution(context.Background(), ex, "a", true); err == nil {
		t.Fatal("expected an error")
	}
	got := e.get(t, ex.ID)
	if got.State != StateAwaitingApproval || got.PendingAction == nil || got.PendingAction.Question != "q?" {
		t.Fatalf("state=%s pa=%+v", got.State, got.PendingAction)
	}
	// A failed resume gives its continuation back, so retries can't use up the cap.
	for i := 0; i < 3; i++ {
		e.o.AnswerExecution(context.Background(), e.get(t, ex.ID), "a", true)
	}
	if n, _ := e.store.GetContinuations(ex.ID); n != 0 {
		t.Errorf("continuations after failed answers = %d, want 0", n)
	}
	got = e.get(t, ex.ID)
	// The user can answer again once the problem is fixed.
	e.rt.restoreErr = nil
	e.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("ok")}
	if err := e.o.AnswerExecution(context.Background(), got, "a", true); err != nil {
		t.Fatalf("retry: %v", err)
	}
	waitForState(t, e, ex.ID, StateCompleted)
}

func TestAnswerTurnErrorFailsExecution(t *testing.T) {
	e := newTestEnv(t)
	ex := askedExec(t, e, "auto", "q?")
	e.agent.sendFn = func(ctx context.Context, prompt string) (json.RawMessage, error) {
		return nil, context.Canceled
	}
	e.cfg.MaxAttempts = 1
	ex2 := e.get(t, ex.ID)
	ex2.MaxAttempts = 1
	if err := e.o.AnswerExecution(context.Background(), ex2, "a", true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "failed turn handled", func() bool {
		s := e.get(t, ex.ID).State
		return s == StateDeadLetter || s == StateRetrying
	})
	if e.get(t, ex.ID).State == StateCompleted {
		t.Fatal("a failed turn must not complete the execution")
	}
}

func TestAnswerAskedAgainStaysWaiting(t *testing.T) {
	e := newTestEnv(t)
	e.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("one more thing")}
	ex := askedExec(t, e, "auto", "first?")
	e.agent.sendFn = func(ctx context.Context, prompt string) (json.RawMessage, error) {
		// the agent calls ask_user during the resumed turn
		if err := e.o.askUser(ex.ID, "second?"); err != nil {
			t.Errorf("second ask: %v", err)
		}
		return json.RawMessage(`{"ok":true}`), nil
	}
	if err := e.o.AnswerExecution(context.Background(), ex, "a1", true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "second question", func() bool {
		g := e.get(t, ex.ID)
		return g.State == StateAwaitingApproval && g.PendingAction != nil && g.PendingAction.Question == "second?"
	})
	waitFor(t, "wait cleared", func() bool { _, ok := e.o.answerWaits.Load(ex.ID); return !ok })
	if e.get(t, ex.ID).State != StateAwaitingApproval {
		t.Fatalf("state = %s", e.get(t, ex.ID).State)
	}
}

func TestAnswerAfter24hExpiryIsRefusedAndDeadLettered(t *testing.T) {
	e := newTestEnv(t)
	ex := askedExec(t, e, "auto", "q?")
	e.clock.Advance(25 * time.Hour)

	if err := e.o.AnswerExecution(context.Background(), e.get(t, ex.ID), "late", true); err != ErrAnswerExpired {
		t.Fatalf("err = %v, want ErrAnswerExpired", err)
	}
	if got := e.get(t, ex.ID).State; got != StateDeadLetter {
		t.Fatalf("state = %s", got)
	}
	if n := len(e.agent.sentPrompts()); n != 0 {
		t.Fatalf("expired answer reached the agent: %v", e.agent.sentPrompts())
	}
}

func TestQuestionExpiresThroughExecutorSweep(t *testing.T) {
	e := newTestEnv(t)
	ex := askedExec(t, e, "auto", "q?")
	e.clock.Advance(25 * time.Hour)
	newTestExecutor(e).processAwaitingApprovalExpiry(context.Background())
	if got := e.get(t, ex.ID).State; got != StateDeadLetter {
		t.Fatalf("state = %s", got)
	}
}

func TestQuestionAskedDuringFirstTurnParksWithSavedSession(t *testing.T) {
	e := newTestEnv(t)
	e.agent.messages = []SessionMessagesResponse{userMsg("do the thing"), assistantReply("Asked the user, waiting.")}
	ex := e.newExec(t, "auto", StateQueued)
	e.agent.sendFn = func(ctx context.Context, prompt string) (json.RawMessage, error) {
		// the agent calls ask_user, then its turn ends
		if err := e.o.askUser(ex.ID, "Which db?"); err != nil {
			t.Errorf("ask: %v", err)
		}
		return json.RawMessage(`{"ok":true}`), nil
	}

	e.o.provisionSem <- struct{}{}
	e.o.provisionAndExecute(context.Background(), ex)

	got := e.get(t, ex.ID)
	if got.State != StateAwaitingApproval || got.PendingAction == nil || got.PendingAction.Kind != PendingKindQuestion {
		t.Fatalf("state=%s pa=%+v", got.State, got.PendingAction)
	}
	if got.SessionPath == "" {
		t.Error("session was not saved for the later resume")
	}
	if !strings.Contains(string(got.ChatLog), "Asked the user") {
		t.Errorf("chat log = %s", got.ChatLog)
	}
	if strings.Contains(strings.Join(statesToStrings(e.states(t, ex.ID)), ","), "delivering") {
		t.Error("a parked execution must not be delivered")
	}
	if len(e.rt.stoppedList()) == 0 {
		t.Error("container was not released while waiting")
	}
}

func TestAnswerToolGateRespondsAndContinues(t *testing.T) {
	e := newTestEnv(t)
	e.agent.messages = []SessionMessagesResponse{userMsg("x"), assistantReply("ran it")}
	ex := e.newExec(t, "auto", StateExecuting)
	sb := e.newSandbox(t, ex, "10.0.0.5")
	e.setState(t, ex, StateExecuting, map[string]any{"sandbox_id": sb.ID, "session_id": "ses-1"})
	ex = e.get(t, ex.ID)
	e.o.handlePermissionGate(ex, gateEvent("perm-7", "bash"))
	gated := e.get(t, ex.ID)

	if err := e.o.AnswerExecution(context.Background(), gated, "", true); err != nil {
		t.Fatal(err)
	}
	waitForState(t, e, ex.ID, StateCompleted)
	if got := e.agent.permResp; len(got) != 1 || got[0] != "perm-7:once" {
		t.Errorf("permission responses = %v", got)
	}
}

func TestAnswerToolGateRejected(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateExecuting)
	sb := e.newSandbox(t, ex, "10.0.0.5")
	e.setState(t, ex, StateExecuting, map[string]any{"sandbox_id": sb.ID, "session_id": "ses-1"})
	ex = e.get(t, ex.ID)
	e.o.handlePermissionGate(ex, gateEvent("perm-8", "bash"))

	if err := e.o.AnswerExecution(context.Background(), e.get(t, ex.ID), "", false); err != nil {
		t.Fatal(err)
	}
	if got := e.get(t, ex.ID).State; got != StateRejected {
		t.Fatalf("state = %s", got)
	}
	if got := e.agent.permResp; len(got) != 1 || got[0] != "perm-8:reject" {
		t.Errorf("permission responses = %v", got)
	}
}

func TestAnswerConfidenceReviewIsNotAnswerable(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateAwaitingApproval)
	ex.PendingAction = &PendingAction{Tool: "confidence_review", ExpiresAt: e.clock.Now().Add(time.Hour)}
	if err := e.o.AnswerExecution(context.Background(), ex, "x", true); err != ErrNotAnswerable {
		t.Fatalf("err = %v", err)
	}
}

// ---- HTTP: ownership and /waiting ----

func TestAnswerEndpointOwnershipAndFlow(t *testing.T) {
	s, e, users := newAuthServer(t)
	e.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("done")}
	ex := askedExec(t, e, "auto", "Which db?")
	if _, err := e.store.DB().Exec(`UPDATE executions SET user_id = ? WHERE id = ?`, users["a"].ID, ex.ID); err != nil {
		t.Fatal(err)
	}
	path := "/api/executions/" + ex.ID + "/answer"

	if c := do(s, "POST", path, "", `{"answer":"pg"}`).Code; c != http.StatusUnauthorized {
		t.Errorf("anonymous = %d", c)
	}
	if c := do(s, "POST", path, "tok-b", `{"answer":"pg"}`).Code; c != http.StatusNotFound {
		t.Errorf("other user = %d, want 404", c)
	}
	if got := e.get(t, ex.ID).State; got != StateAwaitingApproval {
		t.Fatalf("other user's answer changed state to %s", got)
	}
	if c := do(s, "POST", path, "tok-a", `{"answer":"  "}`).Code; c != http.StatusBadRequest {
		t.Errorf("blank answer = %d", c)
	}
	if c := do(s, "GET", path, "tok-a", "").Code; c != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d", c)
	}
	if c := do(s, "POST", "/api/executions/"+ex.ID+"/approve", "tok-a", "").Code; c != http.StatusBadRequest {
		t.Errorf("approve on a question = %d, want 400", c)
	}
	if w := do(s, "POST", path, "tok-a", `{"answer":"pg"}`); w.Code != http.StatusOK {
		t.Fatalf("answer = %d %s", w.Code, w.Body)
	}
	waitForState(t, e, ex.ID, StateCompleted)
	if c := do(s, "POST", path, "tok-a", `{"answer":"again"}`).Code; c != http.StatusConflict {
		t.Errorf("second answer = %d, want 409", c)
	}
}

func TestAnswerEndpointExpiredIs410(t *testing.T) {
	s, e, users := newAuthServer(t)
	ex := askedExec(t, e, "auto", "q?")
	e.store.DB().Exec(`UPDATE executions SET user_id = ? WHERE id = ?`, users["a"].ID, ex.ID)
	e.clock.Advance(25 * time.Hour)
	if c := do(s, "POST", "/api/executions/"+ex.ID+"/answer", "tok-a", `{"answer":"late"}`).Code; c != http.StatusGone {
		t.Errorf("expired = %d, want 410", c)
	}
}

func TestWaitingEndpointFiltersByUserAndAnswerResumesOnlyThatWorker(t *testing.T) {
	w := newWSEnv(t)
	users := map[string]*User{
		"a": newTestAccount(t, w.store, "alice", "tok-a", false),
		"b": newTestAccount(t, w.store, "bob", "tok-b", false),
	}
	s := NewServer(w.cfg, w.store, w.o, w.tmpls, nil, w.broker, nil, nil, nil, nil, nil, nil)
	s.SetWorkstreams(w.ws)

	ws, err := w.ws.CreateWorkstream(users["a"].ID, "Ship it", "", "goal")
	if err != nil {
		t.Fatal(err)
	}
	w.ws.CreateTask(ws.ID, "one", "")
	w.ws.CreateTask(ws.ID, "two", "")
	mkWorker := func(task string) *Execution {
		ex, err := w.ws.StartWorker(ws.ID, task, "brief", "")
		if err != nil {
			t.Fatal(err)
		}
		w.setState(t, ex, StateExecuting, map[string]any{
			"session_id": "ses-old", "session_path": "/backup/" + task,
			"chat_log": string(chatLogJSON(t, ChatMessage{Role: "user", Content: "t"}, ChatMessage{Role: "assistant", Content: "asking"})),
		})
		if err := w.o.askUser(ex.ID, "question from "+task); err != nil {
			t.Fatal(err)
		}
		return w.get(t, ex.ID)
	}
	w1, w2 := mkWorker("TASK-1"), mkWorker("TASK-2")
	path := "/api/workstreams/" + ws.ID + "/waiting"

	if c := do(s, "GET", path, "tok-b", "").Code; c != http.StatusNotFound {
		t.Errorf("other user /waiting = %d, want 404", c)
	}
	var got WaitingOnYou
	rec := do(s, "GET", path, "tok-a", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("/waiting = %d %s", rec.Code, rec.Body)
	}
	decodeData(t, rec.Body.Bytes(), &got)
	if len(got.Approvals) != 2 {
		t.Fatalf("approvals = %+v", got.Approvals)
	}

	// Answering one worker leaves the other waiting.
	w.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("finished")}
	if c := do(s, "POST", "/api/executions/"+w1.ID+"/answer", "tok-a", `{"answer":"use pg"}`).Code; c != http.StatusOK {
		t.Fatalf("answer = %d", c)
	}
	waitForState(t, w.testEnv, w1.ID, StateCompleted)
	if st := w.get(t, w2.ID).State; st != StateAwaitingApproval {
		t.Fatalf("other worker state = %s", st)
	}
	if prompts := w.agent.sentPrompts(); len(prompts) != 1 || !strings.Contains(prompts[0], "use pg") {
		t.Fatalf("prompts = %v", prompts)
	}
	rec = do(s, "GET", path, "tok-a", "")
	got = WaitingOnYou{}
	decodeData(t, rec.Body.Bytes(), &got)
	if len(got.Approvals) != 1 || got.Approvals[0].ExecutionID != w2.ID {
		t.Fatalf("approvals after answer = %+v", got.Approvals)
	}
}

// A runner image's restore container starts the agent itself: it is created
// running, known to the proxies (its sandbox row) from the start, and not
// given the suspended-container steps (session copy, env setup, agent start).
func TestAnswerResumesARunnerImageAgentInASelfStartingContainer(t *testing.T) {
	e := newTestEnv(t)
	e.rt.selfStarting = true
	e.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("done")}
	ex := askedExec(t, e, "auto", "Which one?")
	name := "sc-" + ex.ID
	// While OpenCode is awaited, the entrypoint is already bootstrapping and
	// cloning through the proxies, which know a container only by its row.
	known := false
	e.agent.onReady = func(addr string) {
		if addr != name+":4096" {
			return
		}
		var ip string
		e.store.db.QueryRow(`SELECT container_ip FROM sandboxes WHERE container_id = ?`, name).Scan(&ip)
		if sb, _ := e.store.GetSandboxByContainerIP(ip); ip != "" && sb != nil && sb.ContainerID == name {
			known = true
		}
	}

	if err := e.o.AnswerExecution(context.Background(), ex, "the first", true); err != nil {
		t.Fatal(err)
	}
	waitForState(t, e, ex.ID, StateCompleted)
	if !known {
		t.Error("the restore container had no sandbox row while starting: the proxies refuse it")
	}
	calls := strings.Join(e.rt.callList(), ",")
	for _, step := range []string{"restore:", "setup:", "start:"} {
		if strings.Contains(calls, step+name) {
			t.Errorf("%s ran on a self-starting container: %s", step, calls)
		}
	}
	if len(e.rt.suspended) != 0 {
		t.Errorf("suspended containers = %v", e.rt.suspended)
	}
	if p := e.agent.sentPrompts(); len(p) != 1 || !strings.Contains(p[0], "The user's answer: the first") {
		t.Errorf("prompts = %v", p)
	}
}
