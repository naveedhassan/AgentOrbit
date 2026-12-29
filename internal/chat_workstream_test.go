package internal

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestExecutionWorkstreamInfoLabelsWorkersAndLeads(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateWorkstream(&Workstream{ID: "ws-1", Title: "UI demo", WorkerCap: 4, State: "active"}); err != nil {
		t.Fatal(err)
	}
	w, l, plain := testExecution(), testExecution(), testExecution()
	w.ID, l.ID, plain.ID = "w1", "l1", "p1"
	for _, ex := range []*Execution{w, l, plain} {
		if err := s.CreateExecution(ex); err != nil {
			t.Fatal(err)
		}
	}
	s.SetExecutionWorkstream("w1", "ws-1", RoleWorker, "TASK-1")
	s.SetExecutionWorkstream("l1", "ws-1", RoleLead, "")

	if i, ok := s.ExecutionWorkstreamInfo("w1"); !ok || i.Label() != "UI demo · worker TASK-1" || i.WorkstreamID != "ws-1" {
		t.Errorf("worker: %+v %v", i, ok)
	}
	if i, ok := s.ExecutionWorkstreamInfo("l1"); !ok || i.Label() != "UI demo · lead" {
		t.Errorf("lead: %+v %v", i, ok)
	}
	if _, ok := s.ExecutionWorkstreamInfo("p1"); ok {
		t.Error("plain execution reported as part of a workstream")
	}
}

func TestChatPageLinksBackToWorkstreamAndNamesSidebar(t *testing.T) {
	s := newTestServer(t)
	user, _ := s.store.GetUserBySession("test-token")
	if err := s.store.CreateWorkstream(&Workstream{ID: "ws-1", Title: "UI demo", UserID: user.ID, WorkerCap: 4, State: "active"}); err != nil {
		t.Fatal(err)
	}
	worker, plain := testExecution(), testExecution()
	worker.UserID, plain.UserID = user.ID, user.ID
	for _, ex := range []*Execution{worker, plain} {
		if err := s.store.CreateExecution(ex); err != nil {
			t.Fatal(err)
		}
	}
	s.store.SetExecutionWorkstream(worker.ID, "ws-1", RoleWorker, "TASK-1")

	w := do(s, "GET", "/chat/"+worker.ID, "test-token", "")
	if w.Code != http.StatusOK {
		t.Fatalf("chat page = %d", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, `href="/app/workstreams/ws-1"`) {
		t.Error("workstream agent page has no link back to its workstream")
	}
	if !strings.Contains(body, "UI demo · worker TASK-1") {
		t.Error("sidebar does not name the worker after its workstream")
	}

	w = do(s, "GET", "/chat/"+plain.ID, "test-token", "")
	if strings.Contains(w.Body.String(), "back-to-workstream") {
		t.Error("an ordinary execution got a workstream back link")
	}
}

// A workstream agent is driven by its workstream. A person talking to a worker
// directly would bypass the lead (and could run a second turn beside a wake),
// so the routes that send it messages are closed; answering its questions and
// approving its gates stays open.
func TestWorkstreamAgentsRefuseDirectMessages(t *testing.T) {
	s := newTestServer(t)
	user, _ := s.store.GetUserBySession("test-token")
	if err := s.store.CreateWorkstream(&Workstream{ID: "ws-1", Title: "UI demo", UserID: user.ID, WorkerCap: 4, State: "active"}); err != nil {
		t.Fatal(err)
	}
	worker, plain := testExecution(), testExecution()
	worker.UserID, plain.UserID = user.ID, user.ID
	worker.State, plain.State = StateCompleted, StateCompleted
	worker.SessionPath, plain.SessionPath = "/backup/w", "/backup/p"
	for _, ex := range []*Execution{worker, plain} {
		if err := s.store.CreateExecution(ex); err != nil {
			t.Fatal(err)
		}
	}
	s.store.SetExecutionWorkstream(worker.ID, "ws-1", RoleWorker, "TASK-1")

	for _, tc := range []struct{ path, body string }{
		{"/continue", `{"message":"hello"}`},
		{"/restore", ``},
		{"/steer", `{"message":"hello"}`},
		{"/takeover", ``},
	} {
		w := do(s, "POST", "/api/executions/"+worker.ID+tc.path, "test-token", tc.body)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "workstream") {
			t.Errorf("POST %s on a workstream agent = %d %s, want 409 naming the workstream", tc.path, w.Code, w.Body.String())
		}
	}
	// An ordinary execution is not caught by the rule (steer reports its own state error).
	if w := do(s, "POST", "/api/executions/"+plain.ID+"/steer", "test-token", `{"message":"hello"}`); w.Code != http.StatusBadRequest {
		t.Errorf("steer on a plain completed execution = %d, want its usual 400", w.Code)
	}
}

func TestChatModeIsReadOnlyForWorkstreamAgents(t *testing.T) {
	s := newTestServer(t)
	user, _ := s.store.GetUserBySession("test-token")
	s.store.CreateWorkstream(&Workstream{ID: "ws-1", Title: "UI demo", UserID: user.ID, WorkerCap: 4, State: "active"})
	worker, plain := testExecution(), testExecution()
	for _, ex := range []*Execution{worker, plain} {
		ex.UserID, ex.State, ex.SessionPath = user.ID, StateCompleted, "/backup/x"
		if err := s.store.CreateExecution(ex); err != nil {
			t.Fatal(err)
		}
		s.store.UpdateSessionPath(ex.ID, "/backup/x")
	}
	s.store.SetExecutionWorkstream(worker.ID, "ws-1", RoleWorker, "TASK-1")

	mode := func(id string) string {
		w := do(s, "GET", "/api/executions/"+id+"/chat", "test-token", "")
		if w.Code != http.StatusOK {
			t.Fatalf("chat history = %d: %s", w.Code, w.Body.String())
		}
		var resp struct {
			Data struct {
				Mode string `json:"mode"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Data.Mode
	}
	if got := mode(worker.ID); got != "view" {
		t.Errorf("workstream worker mode = %q, want view (read-only)", got)
	}
	if got := mode(plain.ID); got != "continue" {
		t.Errorf("ordinary execution mode = %q, want continue", got)
	}
	if page := do(s, "GET", "/chat/"+worker.ID, "test-token", "").Body.String(); !strings.Contains(page, `var INITIAL_MODE = "view"`) {
		t.Errorf("chat page for a workstream worker does not start read-only")
	}
}
