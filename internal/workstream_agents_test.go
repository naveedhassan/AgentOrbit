package internal

import (
	"net/http"
	"strings"
	"testing"
)

// runningWorker is a worker mid-turn with a session, plus its MCP sandbox.
func (w *wsEnv) runningWorker(t *testing.T, ws *Workstream, lead *Sandbox) (*Execution, *Sandbox) {
	t.Helper()
	ex, sb := w.addWorkerSandbox(t, ws, lead, "10.0.0.3")
	w.setState(t, ex, StateExecuting, map[string]any{"session_id": "ses-w"})
	return ex, sb
}

func TestInterruptAgentToolAbortsAndTellsLead(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	ex, _ := w.runningWorker(t, ws, lead)
	task := w.store.ExecutionTaskID(ex.ID)

	if _, err := w.call(t, lead, "interrupt_agent", `{"task_id":"`+task+`"}`); err != nil {
		t.Fatal(err)
	}
	ab := w.agent.abortList()
	if len(ab) != 1 || ab[0].SessionID != "ses-w" || ab[0].Addr != "sb-"+ex.ID+":4096" {
		t.Fatalf("aborts = %+v", ab)
	}
	events, _ := w.store.UndeliveredEvents(ws.ID)
	var told bool
	for _, e := range events {
		told = told || (e.Kind == EventInterrupted && strings.Contains(e.Payload, ex.ID))
	}
	if !told {
		t.Errorf("lead was not told: %+v", events)
	}
	rows, _ := w.store.ListActivity(ws.ID, 0, 50)
	var logged bool
	for _, r := range rows {
		logged = logged || (r.Kind == ActivityStateChange && r.Name == "interrupt")
	}
	if !logged {
		t.Error("no interrupt activity row")
	}
	// the worker ending after the abort is not reported a second time
	w.ws.onExecutionTransition(ex, StateCompleted)
	events, _ = w.store.UndeliveredEvents(ws.ID)
	for _, e := range events {
		if e.Kind == EventDone {
			t.Errorf("duplicate done event after interrupt: %+v", e)
		}
	}
}

func TestInterruptAgentRefusesIdleWorkerAndWorkerRole(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	ex, worker := w.runningWorker(t, ws, lead)
	task := w.store.ExecutionTaskID(ex.ID)
	if _, err := w.call(t, worker, "interrupt_agent", `{"task_id":"`+task+`"}`); err == nil || !strings.Contains(err.Error(), "not available to a worker") {
		t.Errorf("worker interrupt err = %v", err)
	}
	w.setState(t, ex, StateCompleted, nil)
	if _, err := w.call(t, lead, "interrupt_agent", `{"task_id":"`+task+`"}`); err == nil {
		t.Error("interrupting a finished worker should fail")
	}
	if _, err := w.call(t, lead, "interrupt_agent", `{"task_id":"TASK-99"}`); err == nil {
		t.Error("unknown task should fail")
	}
	if len(w.agent.abortList()) != 0 {
		t.Error("nothing should have been aborted")
	}
}

func TestInterruptRouteOwnerAndConflict(t *testing.T) {
	s, e, _ := newAuthServer(t)
	s.workstreams.ctl = e.o
	ws := createWS(t, s, "tok-a")
	ex := e.newExec(t, RoleWorker, StateExecuting)
	sb := e.newSandbox(t, ex, "10.0.0.5")
	e.store.SetExecutionWorkstream(ex.ID, ws.ID, RoleWorker, "TASK-1")
	e.setState(t, ex, StateExecuting, map[string]any{"sandbox_id": sb.ID, "session_id": "ses-x"})
	path := "/api/workstreams/" + ws.ID + "/agents/" + ex.ID + "/interrupt"

	if c := do(s, "POST", path, "tok-b", "").Code; c != http.StatusNotFound {
		t.Errorf("other user = %d, want 404", c)
	}
	if c := do(s, "POST", "/api/workstreams/"+ws.ID+"/agents/nope/interrupt", "tok-a", "").Code; c != http.StatusNotFound {
		t.Errorf("unknown agent = %d, want 404", c)
	}
	if c := do(s, "POST", path, "tok-a", "").Code; c != http.StatusOK {
		t.Fatalf("interrupt = %d", c)
	}
	if len(e.agent.abortList()) != 1 {
		t.Errorf("aborts = %v", e.agent.abortList())
	}
	e.setState(t, ex, StateCompleted, nil)
	if c := do(s, "POST", path, "tok-a", "").Code; c != http.StatusConflict {
		t.Errorf("idle = %d, want 409", c)
	}
}

func TestAgentStatusReadsStateReportAndMessages(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	ex, worker := w.runningWorker(t, ws, lead)
	task := w.store.ExecutionTaskID(ex.ID)
	w.agent.messages = []SessionMessagesResponse{
		{Info: MessageInfo{Role: "user"}, Parts: []MessagePart{{Type: "text", Text: "do it"}}},
		{Info: MessageInfo{Role: "assistant"}, Parts: []MessagePart{{Type: "text", Text: "reading the repo"}}},
	}
	if _, err := w.call(t, worker, "report_status", `{"kind":"progress","summary":"half done"}`); err != nil {
		t.Fatal(err)
	}
	res, err := w.call(t, lead, "agent_status", `{"task_id":"`+task+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	if m["state"] != StateExecuting || m["execution_id"] != ex.ID {
		t.Errorf("status = %+v", m)
	}
	if lr := m["last_report"].(map[string]any); lr["summary"] != "half done" {
		t.Errorf("last_report = %+v", lr)
	}
	if msgs := m["recent_messages"].([]string); len(msgs) != 2 || !strings.Contains(msgs[1], "reading the repo") {
		t.Errorf("recent_messages = %v", msgs)
	}
	if len(w.agent.sentPrompts()) != 0 {
		t.Error("agent_status must not prompt the agent")
	}
	if _, err := w.call(t, worker, "agent_status", `{"task_id":"`+task+`"}`); err == nil {
		t.Error("worker may not call agent_status")
	}
}

func TestMessageAgentResumesIdleWorkerAndRefusesBusyOne(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	r := &fakeResumer{}
	w.ws.resumer = r
	ex, _ := w.runningWorker(t, ws, lead)
	task := w.store.ExecutionTaskID(ex.ID)

	if _, err := w.call(t, lead, "message_agent", `{"task_id":"`+task+`","text":"use bcrypt"}`); err == nil || !strings.Contains(err.Error(), "interrupt_agent") {
		t.Fatalf("mid-turn err = %v", err)
	}
	w.setState(t, ex, StateCompleted, map[string]any{"session_path": "/data/s.db"})
	if _, err := w.call(t, lead, "message_agent", `{"task_id":"`+task+`","text":"use bcrypt"}`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "worker resumed", func() bool { return len(r.messages()) == 1 })
	if !strings.Contains(r.messages()[0], "use bcrypt") || r.ids[0] != ex.ID {
		t.Errorf("resume = %v %v", r.messages(), r.ids)
	}
	if _, err := w.call(t, lead, "message_agent", `{"task_id":"`+task+`","text":" "}`); err == nil {
		t.Error("empty text should fail")
	}
	if _, err := w.call(t, lead, "message_agent", `{"task_id":"TASK-99","text":"x"}`); err == nil {
		t.Error("unknown task should fail")
	}
}

func TestMessageLeadFromWorkerReachesInbox(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	ex, worker := w.runningWorker(t, ws, lead)
	if _, err := w.call(t, worker, "message_lead", `{"text":"the API key env var is missing"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.call(t, lead, "message_lead", `{"text":"x"}`); err == nil {
		t.Error("lead may not call message_lead")
	}
	events, _ := w.store.UndeliveredEvents(ws.ID)
	if len(events) != 1 || events[0].Kind != EventAgentMessage || !strings.Contains(events[0].Payload, ex.ID) {
		t.Fatalf("events = %+v", events)
	}
	msg := summarizeEvents(events)
	if !strings.Contains(msg, "agent_message") || !strings.Contains(msg, "API key env var") {
		t.Errorf("summary = %s", msg)
	}
}
