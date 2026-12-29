package internal

import (
	"strings"
	"testing"
)

func allowAll(t *testing.T, w *wsEnv, wsID string) {
	t.Helper()
	if err := w.store.PatchSettings(wsID, map[string]any{"agent_allow": map[string]any{
		"models": []string{"openrouter/anthropic/claude-sonnet-4.6"}, "skills": []string{"review"}, "mcp": []string{"context7"},
	}}); err != nil {
		t.Fatal(err)
	}
}

func newTask(t *testing.T, w *wsEnv, lead *Sandbox, args string) *Task {
	t.Helper()
	res, err := w.call(t, lead, "create_task", args)
	if err != nil {
		t.Fatal(err)
	}
	return res.(*Task)
}

func TestStartWorkerOverrideRejectedByDefaultAllowList(t *testing.T) {
	w := newWSEnv(t)
	_, lead := w.newWorkstream(t, "10.0.0.2")
	task := newTask(t, w, lead, `{"title":"a"}`)
	for _, extra := range []string{
		`"model":"openrouter/anthropic/claude-sonnet-4.6"`, `"skills":["review"]`, `"mcp":["context7"]`,
	} {
		_, err := w.call(t, lead, "start_worker", `{"task_id":"`+task.ID+`","brief":"b",`+extra+`}`)
		if err == nil || !strings.Contains(err.Error(), "allow-list") {
			t.Errorf("%s: err = %v", extra, err)
		}
	}
	if got, _ := w.store.GetTask(task.WorkstreamID, task.ID); got.Status != TaskTodo {
		t.Errorf("a refused start must leave the task todo, got %s", got.Status)
	}
}

func TestStartWorkerOverrideAllowedIsStoredAndOffListRejected(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	allowAll(t, w, ws.ID)
	task := newTask(t, w, lead, `{"title":"a"}`)

	if _, err := w.call(t, lead, "start_worker", `{"task_id":"`+task.ID+`","brief":"b","model":"evil/model"}`); err == nil {
		t.Fatal("off-list model must be rejected")
	}
	if _, err := w.call(t, lead, "start_worker", `{"task_id":"`+task.ID+`","brief":"b","model":"openrouter/anthropic/claude-sonnet-4.6","skills":["review","other"]}`); err == nil {
		t.Fatal("one off-list skill rejects the whole call")
	}
	out, err := w.call(t, lead, "start_worker", `{"task_id":"`+task.ID+`","brief":"b","model":"openrouter/anthropic/claude-sonnet-4.6","skills":["review"],"mcp":["context7"]}`)
	if err != nil {
		t.Fatal(err)
	}
	id := out.(map[string]any)["execution_id"].(string)
	cfg := w.store.GetExecutionAgentConfig(id)
	if cfg.Model != "openrouter/anthropic/claude-sonnet-4.6" || len(cfg.Skills) != 1 || cfg.MCP[0] != "context7" {
		t.Fatalf("stored config = %+v", cfg)
	}
	agents, err := w.ws.ListAgents(ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, a := range agents {
		if a.ExecutionID == id {
			found = true
			if a.Model != cfg.Model || a.ModelSource != "override" || a.Skills[0] != "review" {
				t.Errorf("agent = %+v", a)
			}
		}
		if a.Role == RoleLead && (a.ModelSource != "template" || a.Skills == nil) {
			t.Errorf("lead = %+v", a)
		}
	}
	if !found {
		t.Error("worker missing from ListAgents")
	}
}

func TestStartWorkerNoOverrideKeepsConfigEmpty(t *testing.T) {
	w := newWSEnv(t)
	_, lead := w.newWorkstream(t, "10.0.0.2")
	task := newTask(t, w, lead, `{"title":"a"}`)
	out, err := w.call(t, lead, "start_worker", `{"task_id":"`+task.ID+`","brief":"b"}`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg := w.store.GetExecutionAgentConfig(out.(map[string]any)["execution_id"].(string)); !cfg.IsZero() {
		t.Errorf("config = %+v", cfg)
	}
}

func TestStartWorkerSettingsRejectBadAllowListNames(t *testing.T) {
	w := newWSEnv(t)
	ws, _ := w.newWorkstream(t, "10.0.0.2")
	for _, bad := range []map[string]any{
		{"models": []string{"a b"}}, {"skills": []string{"../x"}}, {"mcp": []string{"a/b"}}, {"models": []string{"$(x)"}},
	} {
		if err := w.store.PatchSettings(ws.ID, map[string]any{"agent_allow": bad}); err == nil {
			t.Errorf("%v should be rejected", bad)
		}
	}
}

func TestStartWorkerOverrideEnvCarriesNamesNeverKeys(t *testing.T) {
	m := testManager()
	m.SetAgentConfigSource(func(id string) AgentConfig {
		if id == "e1" {
			return AgentConfig{Model: "openrouter/m", Skills: []string{"a", "b"}, MCP: []string{"context7"}}
		}
		return AgentConfig{}
	})
	args := strings.Join(m.containerRunArgs("sb", "pw", "e1", "worker", nil, false), " ")
	for _, want := range []string{"AGENT_MODEL_OVERRIDE=openrouter/m", "AGENT_SKILLS_OVERRIDE=a,b", "AGENT_MCP_OVERRIDE=context7"} {
		if !strings.Contains(args, want) {
			t.Errorf("missing %q in %s", want, args)
		}
	}
	if strings.Contains(args, "OPENROUTER_API_KEY") {
		t.Errorf("a key leaked into the sandbox args: %s", args)
	}
	if plain := strings.Join(m.containerRunArgs("sb", "pw", "e2", "worker", nil, false), " "); strings.Contains(plain, "AGENT_") {
		t.Errorf("no override expected: %s", plain)
	}
	if !strings.Contains(agentOverrideScript, "--arg m") || strings.Contains(agentOverrideScript, "apiKey") {
		t.Error("override script must pass values with --arg and not touch the key")
	}
}

func TestStartWorkerRefusesWhileDependencyNotDone(t *testing.T) {
	w := newWSEnv(t)
	_, lead := w.newWorkstream(t, "10.0.0.2")
	a := newTask(t, w, lead, `{"title":"a"}`)
	b := newTask(t, w, lead, `{"title":"b","depends_on":["`+a.ID+`"]}`)
	if len(b.DependsOn) != 1 {
		t.Fatalf("depends_on = %v", b.DependsOn)
	}
	_, err := w.call(t, lead, "start_worker", `{"task_id":"`+b.ID+`","brief":"b"}`)
	if err == nil || !strings.Contains(err.Error(), a.ID) {
		t.Fatalf("err = %v", err)
	}
	if got, _ := w.store.GetTask(b.WorkstreamID, b.ID); got.Status != TaskTodo || got.OwnerExecutionID != "" {
		t.Errorf("task = %+v", got)
	}
	if _, err := w.call(t, lead, "update_task", `{"id":"`+a.ID+`","status":"canceled"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.call(t, lead, "start_worker", `{"task_id":"`+b.ID+`","brief":"b"}`); err == nil {
		t.Error("a canceled dependency is not done")
	}
	if _, err := w.call(t, lead, "update_task", `{"id":"`+b.ID+`","depends_on":[]}`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.call(t, lead, "start_worker", `{"task_id":"`+b.ID+`","brief":"b"}`); err != nil {
		t.Fatalf("no dependencies left: %v", err)
	}
}

func TestTaskDepsStartsOnceDependencyDone(t *testing.T) {
	w := newWSEnv(t)
	_, lead := w.newWorkstream(t, "10.0.0.2")
	a := newTask(t, w, lead, `{"title":"a"}`)
	b := newTask(t, w, lead, `{"title":"b","depends_on":["`+a.ID+`"]}`)
	for _, s := range []string{"in_progress", "in_review", "done"} {
		if _, err := w.call(t, lead, "update_task", `{"id":"`+a.ID+`","status":"`+s+`"}`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.call(t, lead, "start_worker", `{"task_id":"`+b.ID+`","brief":"b"}`); err != nil {
		t.Fatalf("dependency is done: %v", err)
	}
}

func TestTaskDepsValidation(t *testing.T) {
	w := newWSEnv(t)
	_, lead := w.newWorkstream(t, "10.0.0.2")
	a := newTask(t, w, lead, `{"title":"a"}`)
	b := newTask(t, w, lead, `{"title":"b","depends_on":["`+a.ID+`"]}`)
	if _, err := w.call(t, lead, "create_task", `{"title":"c","depends_on":["TASK-99"]}`); err == nil {
		t.Error("unknown dependency should fail")
	}
	if _, err := w.call(t, lead, "update_task", `{"id":"`+a.ID+`","depends_on":["`+a.ID+`"]}`); err == nil {
		t.Error("self dependency should fail")
	}
	if _, err := w.call(t, lead, "update_task", `{"id":"`+a.ID+`","depends_on":["`+b.ID+`"]}`); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Errorf("cycle err = %v", err)
	}
	// sort_order orders the list, and survives a reload.
	if _, err := w.call(t, lead, "update_task", `{"id":"`+b.ID+`","sort_order":-1}`); err != nil {
		t.Fatal(err)
	}
	list, _ := w.ws.ListTasks(a.WorkstreamID)
	if list[0].ID != b.ID {
		t.Errorf("order = %s first, want %s", list[0].ID, b.ID)
	}
}

func TestTaskDepsMigrationAddsColumnsToOldTable(t *testing.T) {
	e := newTestEnv(t)
	for _, col := range []string{"depends_on", "sort_order"} {
		if _, err := e.store.db.Exec(`ALTER TABLE tasks DROP COLUMN ` + col); err != nil {
			t.Skipf("sqlite cannot drop column: %v", err)
		}
	}
	if err := e.store.migrateWorkstreams(); err != nil {
		t.Fatal(err)
	}
	for _, col := range []string{"depends_on", "sort_order"} {
		var n int
		e.store.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name=?`, col).Scan(&n)
		if n != 1 {
			t.Errorf("column %s missing after migration", col)
		}
	}
}

func TestResumeIdleWorkerIsLongLivedAndCapChecked(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	r := &fakeResumer{}
	w.ws.resumer = r
	ex, _ := w.runningWorker(t, ws, lead)
	task := w.store.ExecutionTaskID(ex.ID)
	w.setState(t, ex, StateCompleted, map[string]any{"session_path": "/data/s.db"})

	// An idle worker reports itself idle and holds no slot.
	st, err := w.call(t, lead, "agent_status", `{"task_id":"`+task+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	if st.(map[string]any)["idle"] != true {
		t.Errorf("status = %+v", st)
	}
	_, active, _, _ := w.store.WorkerSlots(ex.ID, nil)
	if active != 0 {
		t.Errorf("idle worker holds %d slots", active)
	}
	agents, _ := w.ws.ListAgents(ws.ID)
	var idle bool
	for _, a := range agents {
		idle = idle || (a.ExecutionID == ex.ID && a.Idle)
	}
	if !idle {
		t.Error("ListAgents should flag the idle worker")
	}

	// Cap exhausted by other workers: the resume waits.
	if _, err := w.store.db.Exec(`UPDATE workstreams SET worker_cap = 1 WHERE id = ?`, ws.ID); err != nil {
		t.Fatal(err)
	}
	other, _ := w.addWorkerSandbox(t, ws, lead, "10.0.0.4")
	_ = other
	if _, err := w.call(t, lead, "message_agent", `{"task_id":"`+task+`","text":"more"}`); err == nil || !strings.Contains(err.Error(), "workers running") {
		t.Fatalf("cap err = %v", err)
	}
	if len(r.messages()) != 0 {
		t.Error("nothing should resume while the cap is full")
	}

	// A slot frees up: the same worker takes follow-up work with its session.
	w.setState(t, other, StateCompleted, map[string]any{"session_path": "/data/o.db"})
	if _, err := w.call(t, lead, "message_agent", `{"task_id":"`+task+`","text":"follow-up"}`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "resume", func() bool { return len(r.messages()) == 1 })
	if r.ids[0] != ex.ID {
		t.Errorf("resumed %s, want %s", r.ids[0], ex.ID)
	}
}

// A lead naming a server its worker already gets from the factory (here
// github) adds nothing, so the empty allow-list must not refuse the worker.
// Seen live: the lead then did the task itself, skipping the git proxy.
func TestStartWorkerMCPTheTemplateAlreadyHasNeedsNoAllowList(t *testing.T) {
	w := newWSEnv(t)
	_, lead := w.newWorkstream(t, "10.0.0.2")
	tmpl := w.tmpls.Get(w.workerTmpl)
	if tmpl == nil {
		t.Fatalf("no worker template %s", w.workerTmpl)
	}
	tmpl.Connectors = append(tmpl.Connectors, "github")
	task := newTask(t, w, lead, `{"title":"a"}`)

	if _, err := w.call(t, lead, "start_worker", `{"task_id":"`+task.ID+`","brief":"b","mcp":["github","context7"]}`); err == nil || !strings.Contains(err.Error(), `"context7"`) {
		t.Fatalf("a server the template lacks still needs the allow-list: err = %v", err)
	}
	out, err := w.call(t, lead, "start_worker", `{"task_id":"`+task.ID+`","brief":"b","mcp":["github"]}`)
	if err != nil {
		t.Fatalf("server the template has: %v", err)
	}
	id := out.(map[string]any)["execution_id"].(string)
	if cfg := w.store.GetExecutionAgentConfig(id); len(cfg.MCP) != 0 {
		t.Errorf("stored override = %+v, want none (the template already grants github)", cfg)
	}
}
