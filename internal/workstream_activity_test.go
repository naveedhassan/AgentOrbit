package internal

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

type fakePROpener struct{}

func (fakePROpener) OpenPR(ctx context.Context, repo GitRepo, head, title, body string) (string, error) {
	return "https://github.com/o/r/pull/1", nil
}

func activityRows(t *testing.T, s *Store, wsID string) []Activity {
	t.Helper()
	rows, err := s.ListActivity(wsID, 0, 500)
	if err != nil {
		t.Fatal(err)
	}
	// oldest first for readable assertions
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	return rows
}

func TestActivityMCPEveryToolCallRecordsOneRow(t *testing.T) {
	w := newWSEnv(t)
	w.mcp.SetPROpener(func(*Workstream) PROpener { return fakePROpener{} })
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	ch := w.ws.Subscribe(ws.ID)

	w.call(t, lead, "create_task", `{"title":"A"}`)
	w.call(t, lead, "update_task", `{"id":"TASK-1","notes":"n"}`)
	w.call(t, lead, "read_task", `{"id":"TASK-1"}`)
	w.call(t, lead, "list_tasks", `{}`)
	w.call(t, lead, "start_worker", `{"task_id":"TASK-1","brief":"do it"}`)
	w.call(t, lead, "ask_user", `{"question":"which?"}`)
	w.call(t, lead, "create_task", `{"title":"B"}`)
	w.call(t, lead, "delete_task", `{"id":"TASK-2"}`)
	task, _ := w.ws.GetTask(ws.ID, "TASK-1")
	worker := w.get(t, task.OwnerExecutionID)
	wsb := w.newSandbox(t, worker, "10.0.0.3")
	w.setState(t, worker, StateExecuting, map[string]any{"sandbox_id": wsb.ID})
	w.call(t, wsb, "report_status", `{"kind":"progress","summary":"half"}`)
	w.call(t, wsb, "open_pr", `{"title":"T"}`)

	want := []struct{ role, name string }{
		{RoleLead, "create_task"}, {RoleLead, "update_task"}, {RoleLead, "read_task"},
		{RoleLead, "list_tasks"}, {RoleLead, "start_worker"}, {RoleLead, "ask_user"},
		{RoleLead, "create_task"}, {RoleLead, "delete_task"},
		{RoleWorker, "report_status"}, {RoleWorker, "open_pr"},
	}
	var calls []Activity
	for _, a := range activityRows(t, w.store, ws.ID) {
		if a.Kind == ActivityToolCall {
			calls = append(calls, a)
		}
	}
	if len(calls) != len(want) {
		t.Fatalf("tool_call rows = %d, want %d: %+v", len(calls), len(want), calls)
	}
	seen := map[string]bool{}
	for i, wnt := range want {
		a := calls[i]
		if a.Role != wnt.role || a.Name != wnt.name || a.WorkstreamID != ws.ID || a.ExecutionID == "" {
			t.Errorf("row %d = %+v, want %v", i, a, wnt)
		}
		seen[a.Name] = true
	}
	if len(seen) != 9 {
		t.Errorf("distinct tools recorded = %d, want 9", len(seen))
	}
	select {
	case c := <-ch:
		if c.Kind != "activity" && c.Kind != "tasks" && c.Kind != "agents" {
			t.Errorf("first change = %+v", c)
		}
	default:
		t.Error("no change published")
	}
}

func TestActivityRefusedCallIsNotRecordedAndFailureIs(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	if _, err := w.call(t, lead, "report_status", `{"kind":"done","summary":"x"}`); err == nil {
		t.Fatal("expected role refusal")
	}
	if n := len(activityRows(t, w.store, ws.ID)); n != 0 {
		t.Errorf("rows after refused call = %d", n)
	}
	if _, err := w.call(t, lead, "create_task", `{}`); err == nil {
		t.Fatal("expected error")
	}
	rows := activityRows(t, w.store, ws.ID)
	if len(rows) != 1 || !strings.Contains(rows[0].Summary, "error:") {
		t.Errorf("rows = %+v", rows)
	}
}

func TestActivityTruncatesArgs(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	w.call(t, lead, "create_task", `{"title":"`+strings.Repeat("x", 2000)+`"}`)
	rows := activityRows(t, w.store, ws.ID)
	if len(rows) != 1 || len([]rune(rows[0].Summary)) != 500 {
		t.Fatalf("rows = %d, summary len = %d", len(rows), len(rows[0].Summary))
	}
}

func TestActivityInsertEventWritesRow(t *testing.T) {
	w := newWSEnv(t)
	ws, _ := w.ws.CreateWorkstream("", "T", "", "g")
	id, err := w.store.InsertEvent(ws.ID, "done", `{"task_id":"TASK-1","summary":"s"}`, time.Now())
	if err != nil || id == 0 {
		t.Fatal(id, err)
	}
	rows := activityRows(t, w.store, ws.ID)
	if len(rows) != 1 || rows[0].Kind != ActivityEvent || rows[0].Name != "done" {
		t.Errorf("rows = %+v", rows)
	}
}

func TestActivityRoutePagingAndOwner(t *testing.T) {
	s, e, _ := newAuthServer(t)
	ws := createWS(t, s, "tok-a")
	for i := 0; i < 5; i++ {
		e.store.InsertActivity(Activity{WorkstreamID: ws.ID, Kind: ActivityEvent, Name: "n", CreatedAt: time.Now()})
	}
	path := "/api/workstreams/" + ws.ID + "/activity"
	if c := do(s, "GET", path, "tok-b", "").Code; c != http.StatusNotFound {
		t.Errorf("other user = %d, want 404", c)
	}
	if c := do(s, "GET", path, "", "").Code; c != http.StatusUnauthorized {
		t.Errorf("anonymous = %d, want 401", c)
	}
	r := do(s, "GET", path+"?limit=2", "tok-a", "")
	if r.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", r.Code, r.Body)
	}
	var page []Activity
	decodeData(t, r.Body.Bytes(), &page)
	if len(page) != 2 || page[0].ID < page[1].ID {
		t.Fatalf("page = %+v", page)
	}
	r = do(s, "GET", path+"?limit=50&before="+itoa(page[1].ID), "tok-a", "")
	var rest []Activity
	decodeData(t, r.Body.Bytes(), &rest)
	for _, a := range rest {
		if a.ID >= page[1].ID {
			t.Errorf("before not honored: %+v", a)
		}
	}
	if len(page)+len(rest) < 5 {
		t.Errorf("rows = %d + %d, want >= 5", len(page), len(rest))
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestLeadReplyLandsInTheFeedOncePerTurn(t *testing.T) {
	w := newWSEnv(t)
	ws, _ := w.newWorkstream(t, "10.0.0.2")
	lead := w.get(t, ws.LeadExecutionID)
	long := strings.Repeat("x", 900)
	ch := w.ws.Subscribe(ws.ID)

	reply := func(text string) {
		w.setState(t, lead, StateCompleted, map[string]any{
			"output": `{"parts":[{"type":"step-start"},{"type":"text","text":"Let me check."},{"type":"text","text":"` + text + `"},{"type":"step-finish","text":""}]}`})
		w.ws.onExecutionTransition(w.get(t, lead.ID), StateCompleted)
	}
	reply("All three tasks are done.")
	// An open chat is told to refresh (the transition itself publishes "waiting" first).
	for got := false; !got; {
		select {
		case c := <-ch:
			got = c.Kind == "activity"
		case <-time.After(time.Second):
			t.Fatal("no activity change published for the reply")
		}
	}
	reply("All three tasks are done.") // a turn that settled without new output
	reply(long)

	var msgs []Activity
	for _, a := range activityRows(t, w.store, ws.ID) {
		if a.Kind == ActivityEvent && a.Name == "message" {
			msgs = append(msgs, a)
		}
	}
	if len(msgs) != 2 {
		t.Fatalf("message rows = %d, want 2: %+v", len(msgs), msgs)
	}
	if msgs[0].Role != RoleLead || msgs[0].Summary != "All three tasks are done." {
		t.Errorf("first reply = %+v", msgs[0])
	}
	if strings.Contains(msgs[0].Summary, "Let me check") {
		t.Errorf("reply carries the agent's earlier thinking: %q", msgs[0].Summary)
	}
	if msgs[1].Summary != long {
		t.Errorf("long reply cut to %d chars, want 900", len(msgs[1].Summary))
	}
}
