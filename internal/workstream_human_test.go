package internal

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

func (w *wakeEnv) say(t *testing.T, text string) {
	t.Helper()
	if _, err := w.ws.SendMessage(w.wsID, "u1", text); err != nil {
		t.Fatal(err)
	}
}

func TestHumanMessageWakesLeadAfterOneSecond(t *testing.T) {
	w := newWakeEnv(t)
	w.say(t, "please add dark mode")
	if got := w.resumer.messages(); len(got) != 0 {
		t.Fatalf("resumed before the debounce: %v", got)
	}
	w.clock.release()
	waitFor(t, "resume", func() bool { return len(w.resumer.messages()) == 1 })
	if waits := w.clock.Waits(); len(waits) != 1 || waits[0] != HumanWakeDebounce {
		t.Errorf("waits = %v, want [1s]", waits)
	}
	if msg := w.resumer.messages()[0]; !strings.Contains(msg, "The user wrote: please add dark mode") {
		t.Errorf("message = %s", msg)
	}
	rows := activityRows(t, w.store, w.wsID)
	var human int
	for _, r := range rows {
		if r.Kind == ActivityHumanMessage {
			human++
		}
	}
	if human != 1 || len(rows) != 1 {
		t.Errorf("activity rows = %+v", rows)
	}
}

func TestHumanMessageWhileBusyDeliversAfterTurn(t *testing.T) {
	w := newWakeEnv(t)
	w.clock.release()
	w.report(t, "done", "TASK-1", "first")
	waitFor(t, "first resume", func() bool { return len(w.resumer.messages()) == 1 })
	w.say(t, "also fix the footer")
	time.Sleep(30 * time.Millisecond)
	if n := len(w.resumer.messages()); n != 1 {
		t.Fatalf("resumed while the lead was busy (%d)", n)
	}
	w.ws.onResumeDone(w.lead.ID)
	waitFor(t, "second resume", func() bool { return len(w.resumer.messages()) == 2 })
	if msg := w.resumer.messages()[1]; !strings.Contains(msg, "also fix the footer") {
		t.Errorf("message = %s", msg)
	}
}

func TestHumanMessagesBatchAndListFirst(t *testing.T) {
	w := newWakeEnv(t)
	w.report(t, "done", "TASK-1", "built")
	w.say(t, "one")
	w.say(t, "two")
	w.clock.release()
	waitFor(t, "one resume", func() bool { return len(w.resumer.messages()) == 1 })
	msg := w.resumer.messages()[0]
	i1, i2, it := strings.Index(msg, "The user wrote: one"), strings.Index(msg, "The user wrote: two"), strings.Index(msg, "TASK-1 done")
	if i1 < 0 || i2 < i1 || it < i2 {
		t.Errorf("order wrong:\n%s", msg)
	}
	time.Sleep(20 * time.Millisecond)
	if n := len(w.resumer.messages()); n != 1 {
		t.Errorf("resumes = %d, want 1", n)
	}
}

func TestHumanMessageRestartRecoveryRedelivers(t *testing.T) {
	w := newWakeEnv(t)
	w.clock.release()
	w.resumer.err = http.ErrServerClosed // first delivery fails: stays queued
	w.say(t, "survive a restart")
	waitFor(t, "failed attempt", func() bool {
		w.ws.wakeMu.Lock()
		defer w.ws.wakeMu.Unlock()
		return !w.ws.leadBusy[w.wsID] && !w.ws.scheduled[w.wsID]
	})
	if pending, _ := w.store.UndeliveredEvents(w.wsID); len(pending) != 1 {
		t.Fatalf("pending = %d, want 1", len(pending))
	}
	w.resumer.mu.Lock()
	w.resumer.err = nil
	w.resumer.mu.Unlock()
	w.ws.RecoverWakes()
	waitFor(t, "recovered", func() bool { return len(w.resumer.messages()) == 1 })
	if !strings.Contains(w.resumer.messages()[0], "survive a restart") {
		t.Errorf("message = %v", w.resumer.messages())
	}
}

func TestHumanMessageRouteOwnerAndValidation(t *testing.T) {
	s, e, _ := newAuthServer(t)
	ws := createWS(t, s, "tok-a")
	path := "/api/workstreams/" + ws.ID + "/messages"
	if c := do(s, "POST", path, "tok-b", `{"text":"hi"}`).Code; c != http.StatusNotFound {
		t.Errorf("other user = %d, want 404", c)
	}
	if c := do(s, "POST", path, "", `{"text":"hi"}`).Code; c != http.StatusUnauthorized {
		t.Errorf("anonymous = %d, want 401", c)
	}
	if c := do(s, "POST", path, "tok-a", `{"text":"  "}`).Code; c != http.StatusBadRequest {
		t.Errorf("empty = %d, want 400", c)
	}
	if c := do(s, "POST", path, "tok-a", `{"text":"hello lead","queue":true}`).Code; c != http.StatusAccepted {
		t.Fatalf("POST = %d", c)
	}
	pending, _ := e.store.UndeliveredEvents(ws.ID)
	if len(pending) != 1 || pending[0].Kind != EventHumanMessage || !strings.Contains(pending[0].Payload, "hello lead") {
		t.Errorf("pending = %+v", pending)
	}
}

// parkLead makes the workstream's lead ask a question and wait, the way the
// ask_user tool leaves it.
func parkLead(t *testing.T, w *wsEnv, ws *Workstream, question string) *Execution {
	t.Helper()
	lead := w.get(t, ws.LeadExecutionID)
	lead.ChatLog = chatLogJSON(t,
		ChatMessage{Role: "user", Content: "goal"},
		ChatMessage{Role: "assistant", Content: "I need to know something"})
	w.setState(t, lead, StateExecuting, map[string]any{
		"session_id": "ses-old", "session_path": "/backup/path", "chat_log": string(lead.ChatLog),
	})
	if err := w.o.askUser(lead.ID, question); err != nil {
		t.Fatal(err)
	}
	return w.get(t, lead.ID)
}

func TestMessageWhileLeadAsksAnswersTheQuestion(t *testing.T) {
	w := newWSEnv(t)
	ws, err := w.ws.CreateWorkstream("", "Ship it", "", "goal")
	if err != nil {
		t.Fatal(err)
	}
	lead := parkLead(t, w, ws, "Merge PR 12 and 13?")
	w.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("ok")}

	answered, err := w.ws.SendMessage(ws.ID, "u1", "summarize what was done")
	if err != nil || !answered {
		t.Fatalf("answered=%v err=%v", answered, err)
	}
	waitForState(t, w.testEnv, lead.ID, StateCompleted)
	// The lead resumed with the question and the text as its answer.
	prompts := w.agent.sentPrompts()
	if len(prompts) != 1 || !strings.Contains(prompts[0], "Merge PR 12 and 13?") ||
		!strings.Contains(prompts[0], "The user's answer: summarize what was done") {
		t.Fatalf("prompts = %v", prompts)
	}
	// It is shown once, and does not wait in the inbox for a second delivery.
	if pending, _ := w.store.UndeliveredEvents(ws.ID); len(pending) != 0 {
		t.Errorf("inbox = %+v, want empty", pending)
	}
	var human int
	for _, a := range activityRows(t, w.store, ws.ID) {
		if a.Kind == ActivityHumanMessage {
			human++
		}
	}
	if human != 1 {
		t.Errorf("human_message rows = %d, want 1", human)
	}
}

func TestMessageToABusyLeadStaysQueued(t *testing.T) {
	w := newWSEnv(t)
	ws, err := w.ws.CreateWorkstream("", "Ship it", "", "goal")
	if err != nil {
		t.Fatal(err)
	}
	w.setState(t, w.get(t, ws.LeadExecutionID), StateExecuting, nil)

	answered, err := w.ws.SendMessage(ws.ID, "u1", "hello")
	if err != nil || answered {
		t.Fatalf("answered=%v err=%v", answered, err)
	}
	if pending, _ := w.store.UndeliveredEvents(ws.ID); len(pending) != 1 || pending[0].Kind != EventHumanMessage {
		t.Errorf("inbox = %+v, want the message queued", pending)
	}
}

func TestMessageIsNotTheAnswerToAToolApproval(t *testing.T) {
	w := newWSEnv(t)
	ws, err := w.ws.CreateWorkstream("", "Ship it", "", "goal")
	if err != nil {
		t.Fatal(err)
	}
	lead := w.get(t, ws.LeadExecutionID)
	w.setState(t, lead, StateAwaitingApproval, map[string]any{
		"pending_action": `{"tool":"bash","title":"rm -rf x","permission_id":"p1","expires_at":"2999-01-01T00:00:00Z"}`})

	answered, err := w.ws.SendMessage(ws.ID, "u1", "yes go")
	if err != nil || answered {
		t.Fatalf("answered=%v err=%v", answered, err)
	}
	if got := w.get(t, lead.ID); got.State != StateAwaitingApproval {
		t.Errorf("a chat message must not approve a tool; state = %s", got.State)
	}
}

func seedPR(t *testing.T, s *Store, wsID, task string, n int, state, mergeable, checks string) {
	t.Helper()
	if err := s.UpsertPRState(PRState{WorkstreamID: wsID, TaskID: task, Number: n, State: state,
		Mergeable: mergeable, Checks: checks, ReviewState: "none", UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func TestWakeMessageCarriesThePRState(t *testing.T) {
	w := newWakeEnv(t)
	seedPR(t, w.store, w.wsID, "TASK-1", 11, PROpen, "mergeable", "success")
	seedPR(t, w.store, w.wsID, "TASK-2", 12, PRMerged, "unknown", "success")
	w.say(t, "status?")
	w.clock.release()
	waitFor(t, "resume", func() bool { return len(w.resumer.messages()) == 1 })
	msg := w.resumer.messages()[0]
	for _, want := range []string{
		"#11 (TASK-1): open, mergeable, checks success, review none",
		"#12 (TASK-2): merged\n", // a merged PR carries no mergeable/checks detail
		"only if it is listed as merged",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
}

func TestWakeMessageHasNoPRSectionWithoutPRs(t *testing.T) {
	w := newWakeEnv(t)
	w.say(t, "hello")
	w.clock.release()
	waitFor(t, "resume", func() bool { return len(w.resumer.messages()) == 1 })
	if msg := w.resumer.messages()[0]; strings.Contains(msg, "Pull requests right now") {
		t.Errorf("unexpected PR section:\n%s", msg)
	}
}

func TestAnsweredLeadQuestionResumesWithThePRState(t *testing.T) {
	w := newWSEnv(t)
	ws, err := w.ws.CreateWorkstream("", "Ship it", "", "goal")
	if err != nil {
		t.Fatal(err)
	}
	lead := parkLead(t, w, ws, "Merge PR 11?")
	seedPR(t, w.store, ws.ID, "TASK-1", 11, PROpen, "mergeable", "success")
	w.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("ok")}

	// Answered through the execution route, as the Waiting panel does, not chat.
	if err := w.o.AnswerExecution(context.Background(), w.get(t, lead.ID), "reviewed", true); err != nil {
		t.Fatal(err)
	}
	waitForState(t, w.testEnv, lead.ID, StateCompleted)
	prompts := w.agent.sentPrompts()
	if len(prompts) != 1 || !strings.Contains(prompts[0], "The user's answer: reviewed") ||
		!strings.Contains(prompts[0], "#11 (TASK-1): open, mergeable") {
		t.Fatalf("prompts = %v", prompts)
	}
}

func TestWorkerAnswerGetsNoPRState(t *testing.T) {
	e := newTestEnv(t)
	e.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("ok")}
	ex := askedExec(t, e, "auto", "q?")
	NewWorkstreamManager(e.store, e.cfg).SetLauncher(e.o, e.tmpls)
	if err := e.o.AnswerExecution(context.Background(), ex, "a", true); err != nil {
		t.Fatal(err)
	}
	waitForState(t, e, ex.ID, StateCompleted)
	if p := e.agent.sentPrompts(); len(p) != 1 || strings.Contains(p[0], "Pull requests") {
		t.Fatalf("prompts = %v", p)
	}
}

func failureRows(t *testing.T, w *wakeEnv) []string {
	t.Helper()
	var out []string
	for _, a := range activityRows(t, w.store, w.wsID) {
		if a.Name == "lead_resume_failed" {
			out = append(out, a.Summary)
		}
	}
	return out
}

func TestFailedLeadResumeIsRetriedAndSaysSo(t *testing.T) {
	w := newWakeEnv(t)
	w.resumer.failTimes = 2
	w.say(t, "status please")
	w.clock.release() // debounce and every retry wait fire at once

	waitFor(t, "the third attempt to resume the lead", func() bool { return len(w.resumer.messages()) == 1 })
	if msg := w.resumer.messages()[0]; !strings.Contains(msg, "The user wrote: status please") {
		t.Errorf("the message was lost across retries: %s", msg)
	}
	rows := failureRows(t, w)
	if len(rows) != 2 || !strings.Contains(rows[0], "attempt 1 of 4") || !strings.Contains(rows[0], "did not become ready in time") ||
		!strings.Contains(rows[0], "Trying again in 15s") || !strings.Contains(rows[1], "Trying again in 45s") {
		t.Errorf("failure rows = %q", rows)
	}
	if pending, _ := w.store.UndeliveredEvents(w.wsID); len(pending) != 0 {
		t.Errorf("inbox = %+v, want delivered after the retry", pending)
	}
}

func TestLeadResumeGivesUpAfterTheRetriesAndTheNextMessageStartsAgain(t *testing.T) {
	w := newWakeEnv(t)
	w.resumer.failTimes = 100
	w.say(t, "hello")
	w.clock.release()
	waitFor(t, "four failed attempts", func() bool { return len(failureRows(t, w)) == 4 })
	rows := failureRows(t, w)
	if !strings.Contains(rows[3], "attempt 4 of 4") || !strings.Contains(rows[3], "Giving up for now") {
		t.Errorf("last row = %q", rows[3])
	}
	if pending, _ := w.store.UndeliveredEvents(w.wsID); len(pending) == 0 {
		t.Error("the user's message must stay in the inbox")
	}

	// The next message tries again, and now it works.
	w.resumer.mu.Lock()
	w.resumer.failTimes = 0
	w.resumer.mu.Unlock()
	w.say(t, "are you there?")
	waitFor(t, "the resume after the next message", func() bool { return len(w.resumer.messages()) == 1 })
	if msg := w.resumer.messages()[0]; !strings.Contains(msg, "hello") || !strings.Contains(msg, "are you there?") {
		t.Errorf("message = %s, want both user messages", msg)
	}
}
