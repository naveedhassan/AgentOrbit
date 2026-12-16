package internal

import (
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
