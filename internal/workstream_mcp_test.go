package internal

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

// wsEnv is a testEnv with the lead and worker templates, a workstream manager
// that launches through the orchestrator, and the orchestrator MCP service.
type wsEnv struct {
	*testEnv
	ws  *WorkstreamManager
	mcp *WorkstreamMCP
	// leadTmpl and workerTmpl are the compiled template ids of the default
	// built-in factory's lead and worker, which new workstreams run.
	leadTmpl, workerTmpl string
}

func newWSEnv(t *testing.T) *wsEnv {
	t.Helper()
	e := newTestEnv(t)
	// The legacy templates stay for unpinned workstreams.
	for _, id := range []string{RoleLead, RoleWorker} {
		e.tmpls.templates[id] = &AgentTemplate{
			ID: id, Name: id, CredentialRequirements: []string{"orchestrator"},
			ConfidenceThresholds: &ConfidenceConfig{BypassReview: true},
		}
	}
	ws := NewWorkstreamManager(e.store, e.cfg)
	ws.SetLauncher(e.o, e.tmpls)
	reg := seedFactories(t, e, ws)
	c, err := reg.Published(DefaultFactory)
	if err != nil {
		t.Fatal(err)
	}
	return &wsEnv{testEnv: e, ws: ws, mcp: NewWorkstreamMCP(ws),
		leadTmpl: c.TemplateID("lead"), workerTmpl: c.TemplateID("worker")}
}

// newWorkstream creates a workstream (which starts its lead) and returns it
// with a running lead sandbox at ip.
func (w *wsEnv) newWorkstream(t *testing.T, ip string) (*Workstream, *Sandbox) {
	t.Helper()
	ws, err := w.ws.CreateWorkstream("", "Ship it", "https://github.com/o/r", "build the thing")
	if err != nil {
		t.Fatal(err)
	}
	lead := w.get(t, ws.LeadExecutionID)
	sb := w.newSandbox(t, lead, ip)
	w.setState(t, lead, StateExecuting, map[string]any{"sandbox_id": sb.ID})
	return ws, sb
}

func (w *wsEnv) call(t *testing.T, sb *Sandbox, tool, args string) (any, error) {
	t.Helper()
	return w.mcp.Call(context.Background(), sb, tool, json.RawMessage(args))
}

func TestCreateWorkstreamStartsLeadFromTemplateWithGoal(t *testing.T) {
	w := newWSEnv(t)
	ws, err := w.ws.CreateWorkstream("", "Ship it", "https://github.com/o/r", "build the thing")
	if err != nil {
		t.Fatal(err)
	}
	if ws.LeadExecutionID == "" {
		t.Fatal("lead_execution_id not set")
	}
	stored, _ := w.store.GetWorkstream(ws.ID)
	if stored.LeadExecutionID != ws.LeadExecutionID || stored.WorkerCap != 4 {
		t.Fatalf("stored = %+v", stored)
	}
	lead := w.get(t, ws.LeadExecutionID)
	if lead.TemplateID != w.leadTmpl || lead.State != StateQueued {
		t.Fatalf("lead = %s in %s", lead.TemplateID, lead.State)
	}
	if !strings.Contains(string(lead.Params), "build the thing") || !strings.Contains(string(lead.Params), "github.com/o/r") {
		t.Errorf("lead prompt lacks goal or repo: %s", lead.Params)
	}
	_, wsID, role, _ := func() (string, string, string, string) {
		w.setState(t, lead, StateExecuting, map[string]any{"sandbox_id": w.newSandbox(t, lead, "10.0.0.9").ID})
		return w.store.ExecutionWorkstreamRole(w.get(t, lead.ID).SandboxID)
	}()
	if wsID != ws.ID || role != RoleLead {
		t.Errorf("link = %s/%s", wsID, role)
	}
	if n, _, _ := w.store.TryIncrementContinuation(lead.ID, 10); n != 1 {
		t.Errorf("continuations = %d", n)
	}
	var capN int
	w.store.db.QueryRow(`SELECT continuation_cap FROM executions WHERE id = ?`, lead.ID).Scan(&capN)
	if capN != LeadContinuationCap {
		t.Errorf("lead continuation cap = %d", capN)
	}
}

func TestCreateWorkstreamWithoutLeadTemplateFailsAndLeavesNothing(t *testing.T) {
	w := newWSEnv(t)
	delete(w.tmpls.templates, w.leadTmpl)
	if _, err := w.ws.CreateWorkstream("", "Ship it", "", "goal"); err == nil {
		t.Fatal("expected an error")
	}
	if list, _ := w.ws.List(nil); len(list) != 0 {
		t.Fatalf("workstreams left behind: %d", len(list))
	}
}

func TestBuiltinMCPLeadManagesTasks(t *testing.T) {
	w := newWSEnv(t)
	ws, sb := w.newWorkstream(t, "10.0.0.2")

	res, err := w.call(t, sb, "create_task", `{"title":"Add login","notes":"use bcrypt"}`)
	if err != nil {
		t.Fatal(err)
	}
	task := res.(*Task)
	if task.ID != "TASK-1" || task.Status != TaskTodo {
		t.Fatalf("task = %+v", task)
	}
	if _, err := w.call(t, sb, "update_task", `{"id":"TASK-1","notes":"use argon2"}`); err != nil {
		t.Fatal(err)
	}
	got, err := w.call(t, sb, "read_task", `{"id":"TASK-1"}`)
	if err != nil || got.(*Task).Notes != "use argon2" {
		t.Fatalf("read = %+v, %v", got, err)
	}
	list, _ := w.call(t, sb, "list_tasks", `{}`)
	if len(list.([]*Task)) != 1 {
		t.Fatalf("list = %v", list)
	}
	if _, err := w.call(t, sb, "update_task", `{"id":"TASK-1","status":"done"}`); err == nil {
		t.Error("todo -> done should be refused by the task status rules")
	}
	if _, err := w.call(t, sb, "delete_task", `{"id":"TASK-1"}`); err != nil {
		t.Fatal(err)
	}
	if tasks, _ := w.ws.ListTasks(ws.ID); len(tasks) != 0 {
		t.Fatalf("tasks = %v", tasks)
	}
	if _, err := w.call(t, sb, "create_task", `{}`); err == nil {
		t.Error("create_task without a title should fail")
	}
	if _, err := w.call(t, sb, "nope", `{}`); err == nil {
		t.Error("unknown tool should fail")
	}
}

// addWorkerSandbox starts a worker for a fresh task and gives it a sandbox.
func (w *wsEnv) addWorkerSandbox(t *testing.T, ws *Workstream, lead *Sandbox, ip string) (*Execution, *Sandbox) {
	t.Helper()
	res, err := w.call(t, lead, "create_task", `{"title":"A task"}`)
	if err != nil {
		t.Fatal(err)
	}
	id := res.(*Task).ID
	out, err := w.call(t, lead, "start_worker", `{"task_id":"`+id+`","brief":"do it"}`)
	if err != nil {
		t.Fatal(err)
	}
	ex := w.get(t, out.(map[string]any)["execution_id"].(string))
	sb := w.newSandbox(t, ex, ip)
	w.setState(t, ex, StateExecuting, map[string]any{"sandbox_id": sb.ID})
	return ex, sb
}

func TestBuiltinMCPWorkerCannotCreateTask(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	_, worker := w.addWorkerSandbox(t, ws, lead, "10.0.0.3")

	for tool, args := range map[string]string{
		"create_task":  `{"title":"x"}`,
		"update_task":  `{"id":"TASK-1","status":"in_review"}`,
		"delete_task":  `{"id":"TASK-1"}`,
		"start_worker": `{"task_id":"TASK-1","brief":"b"}`,
	} {
		_, err := w.call(t, worker, tool, args)
		if err == nil || !strings.Contains(err.Error(), "not available to a worker") {
			t.Errorf("%s: err = %v", tool, err)
		}
	}
	if _, err := w.call(t, worker, "read_task", `{"id":"TASK-1"}`); err != nil {
		t.Errorf("read_task: %v", err)
	}
	if _, err := w.call(t, worker, "list_tasks", ``); err != nil {
		t.Errorf("list_tasks: %v", err)
	}
	if n := len(w.mcp.ToolsFor(worker)); n != 7 {
		t.Errorf("worker tools = %d, want 7 (read_task, list_tasks, ask_user, report_status, open_pr, ask_lead, message_lead)", n)
	}
	if n := len(w.mcp.ToolsFor(lead)); n != 13 {
		t.Errorf("lead tools = %d, want 13", n)
	}
}

func TestBuiltinMCPSandboxOutsideWorkstreamIsRefused(t *testing.T) {
	w := newWSEnv(t)
	ex := w.newExec(t, "auto", StateExecuting)
	sb := w.newSandbox(t, ex, "10.0.0.4")
	w.setState(t, ex, StateExecuting, map[string]any{"sandbox_id": sb.ID})
	if _, err := w.call(t, sb, "list_tasks", `{}`); err == nil {
		t.Fatal("expected an error")
	}
	if len(w.mcp.ToolsFor(sb)) != 0 {
		t.Error("no tools expected")
	}
}

func TestStartWorkerQueuesLinkedExecutionAndOwnsTask(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	w.call(t, lead, "create_task", `{"title":"Add login","notes":"bcrypt"}`)

	out, err := w.call(t, lead, "start_worker", `{"task_id":"TASK-1","brief":"Implement the login page"}`)
	if err != nil {
		t.Fatal(err)
	}
	res := out.(map[string]any)
	ex := w.get(t, res["execution_id"].(string))
	if ex.State != StateQueued || ex.TemplateID != w.workerTmpl || res["state"] != StateQueued {
		t.Fatalf("worker = %s in %s", ex.TemplateID, ex.State)
	}
	for _, want := range []string{"TASK-1", "Add login", "Implement the login page", "bcrypt", "github.com/o/r"} {
		if !strings.Contains(string(ex.Params), want) {
			t.Errorf("worker prompt lacks %q: %s", want, ex.Params)
		}
	}
	var wsID, role, taskID string
	w.store.db.QueryRow(`SELECT workstream_id, role, task_id FROM executions WHERE id = ?`, ex.ID).Scan(&wsID, &role, &taskID)
	if wsID != ws.ID || role != RoleWorker || taskID != "TASK-1" {
		t.Errorf("link = %s/%s/%s", wsID, role, taskID)
	}
	task, _ := w.ws.GetTask(ws.ID, "TASK-1")
	if task.Status != TaskInProgress || task.OwnerExecutionID != ex.ID {
		t.Errorf("task = %+v", task)
	}

	// The same task cannot get a second worker; bad input is refused.
	for name, args := range map[string]string{
		"already started":                      `{"task_id":"TASK-1","brief":"again"}`,
		"unknown task":                         `{"task_id":"TASK-9","brief":"b"}`,
		"missing brief":                        `{"task_id":"TASK-1"}`,
		"unknown template":                     `{"task_id":"TASK-1","brief":"b","template":"nope"}`,
		"template without orchestrator access": `{"task_id":"TASK-1","brief":"b","template":"auto"}`,
	} {
		if _, err := w.call(t, lead, "start_worker", args); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, err := w.call(t, lead, "start_worker", `{"brief":"b"}`); err == nil {
		t.Error("missing task_id: expected an error")
	}
}

func TestStartWorkerRefusedWhenWorkstreamNotActive(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	w.call(t, lead, "create_task", `{"title":"t"}`)
	if err := w.ws.SetState(ws.ID, WorkstreamPaused); err != nil {
		t.Fatal(err)
	}
	if _, err := w.call(t, lead, "start_worker", `{"task_id":"TASK-1","brief":"b"}`); err == nil {
		t.Fatal("paused workstream must not start workers")
	}
}

func TestStartWorkerCapKeepsFifthWorkerQueued(t *testing.T) {
	w := newWSEnv(t)
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	w.agent.sendFn = func(ctx context.Context, prompt string) (json.RawMessage, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return json.RawMessage(`{"ok":true}`), nil
	}
	w.agent.messages = []SessionMessagesResponse{userMsg("x"), assistantReply("done")}

	ws, lead := w.newWorkstream(t, "10.0.0.2")
	var ids []string
	for i := 0; i < 5; i++ {
		w.call(t, lead, "create_task", `{"title":"t"}`)
		out, err := w.call(t, lead, "start_worker", `{"task_id":"TASK-`+string(rune('1'+i))+`","brief":"b"}`)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, out.(map[string]any)["execution_id"].(string))
	}
	// the lead is parked as executing, so only workers are queued
	exec := newTestExecutor(w.testEnv)
	exec.processQueued(context.Background())

	running := 0
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && running < 4 {
		running = 0
		for _, id := range ids {
			if w.get(t, id).State == StateExecuting {
				running++
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	exec.processQueued(context.Background()) // a second tick must not start the fifth
	time.Sleep(50 * time.Millisecond)
	if running != 4 {
		t.Fatalf("executing workers = %d, want 4", running)
	}
	if got := w.get(t, ids[4]).State; got != StateQueued {
		t.Fatalf("fifth worker = %s, want queued", got)
	}
	if stored, _ := w.store.GetWorkstream(ws.ID); stored.WorkerCap != 4 {
		t.Errorf("worker_cap = %d", stored.WorkerCap)
	}

	// A slot frees up: the fifth starts on the next tick.
	once.Do(func() { close(release) })
	for _, id := range ids[:4] {
		waitForState(t, w.testEnv, id, StateCompleted)
	}
	exec.processQueued(context.Background())
	waitForState(t, w.testEnv, ids[4], StateCompleted)
}

func TestWorkerCapReadsWorkstreamRow(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	w.store.db.Exec(`UPDATE workstreams SET worker_cap = 1 WHERE id = ?`, ws.ID)
	var ids []string
	for i := 0; i < 2; i++ {
		w.call(t, lead, "create_task", `{"title":"t"}`)
		out, _ := w.call(t, lead, "start_worker", `{"task_id":"TASK-`+string(rune('1'+i))+`","brief":"b"}`)
		ids = append(ids, out.(map[string]any)["execution_id"].(string))
	}
	w.setState(t, w.get(t, ids[0]), StateExecuting, nil)
	_, active, capN, isWorker := w.store.WorkerSlots(ids[1], nil)
	if !isWorker || active != 1 || capN != 1 {
		t.Fatalf("slots = active %d cap %d worker %v", active, capN, isWorker)
	}
}

func TestBuiltinMCPProxyServesJSONRPCByRole(t *testing.T) {
	p := newProxyEnv(t) // sandbox at 127.0.0.1 running an "auto" execution
	ws := NewWorkstreamManager(p.store, p.cfg)
	p.proxy.RegisterBuiltin("orchestrator", NewWorkstreamMCP(ws))
	w, err := ws.CreateWorkstream("", "WS", "", "goal")
	if err != nil {
		t.Fatal(err)
	}
	var execID string
	p.store.db.QueryRow(`SELECT id FROM executions LIMIT 1`).Scan(&execID)

	rpc := func(body string) map[string]any {
		t.Helper()
		code, resp, _ := p.do(t, "POST", "/mcp-proxy/orchestrator/sse", body)
		if code != 200 {
			t.Fatalf("status %d: %s", code, resp)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(resp), &m); err != nil {
			t.Fatalf("reply %q: %v", resp, err)
		}
		return m
	}
	toolNames := func() []string {
		var names []string
		for _, x := range rpc(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)["result"].(map[string]any)["tools"].([]any) {
			names = append(names, x.(map[string]any)["name"].(string))
		}
		return names
	}

	init := rpc(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`)["result"].(map[string]any)
	if init["protocolVersion"] != "2025-03-26" {
		t.Errorf("initialize = %v", init)
	}
	if code, _, _ := p.do(t, "POST", "/mcp-proxy/orchestrator/sse", `{"jsonrpc":"2.0","method":"notifications/initialized"}`); code != 202 {
		t.Errorf("notification status = %d", code)
	}

	if got := toolNames(); len(got) != 0 {
		t.Errorf("tools for a sandbox with no workstream = %v", got)
	}
	p.store.SetExecutionWorkstream(execID, w.ID, RoleLead, "")
	if got := toolNames(); len(got) != 13 {
		t.Errorf("lead tools = %v", got)
	}

	call := rpc(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"create_task","arguments":{"title":"From MCP"}}}`)["result"].(map[string]any)
	text := call["content"].([]any)[0].(map[string]any)["text"].(string)
	if call["isError"] == true || !strings.Contains(text, "TASK-1") || !strings.Contains(text, "From MCP") {
		t.Errorf("create_task result = %v", call)
	}

	p.store.SetExecutionWorkstream(execID, w.ID, RoleWorker, "TASK-1")
	if got := toolNames(); len(got) != 7 {
		t.Errorf("worker tools = %v", got)
	}
	denied := rpc(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"create_task","arguments":{"title":"x"}}}`)["result"].(map[string]any)
	if denied["isError"] != true {
		t.Errorf("worker create_task = %v", denied)
	}
	if e := rpc(`{"jsonrpc":"2.0","id":5,"method":"bogus"}`)["error"]; e == nil {
		t.Error("unknown method should return a JSON-RPC error")
	}
	if len(p.upstreamCalls()) != 0 {
		t.Error("built-in service must not reach an HTTP upstream")
	}
	var audited int
	p.store.db.QueryRow(`SELECT COUNT(*) FROM proxy_audit_log WHERE service = 'orchestrator'`).Scan(&audited)
	if audited == 0 {
		t.Error("built-in calls should be audited")
	}
}
