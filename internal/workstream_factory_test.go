package internal

import (
	"strings"
	"testing"
)

// newTeamWorkstream publishes a factory with several workers and creates a
// workstream pinned to it, with a running lead sandbox.
func newTeamWorkstream(t *testing.T, w *wsEnv) (*Workstream, *Sandbox, map[string]string) {
	t.Helper()
	fs := w.ws.Factories().Store()
	rec, err := fs.Create("team", "", false)
	if err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		"factory.yaml":              "schemaVersion: \"0.2.0\"\nname: Team\nrepositories: []\nworkerDefaults: {model: m-default}\nx-agentorbit: {autonomy: high}\n",
		"workers/boss/worker.md":    "---\nworkerRole: foreman\n---\nYou lead the team.\n",
		"workers/coder/worker.md":   "---\ndescription: writes code\nmodel: m-coder\nx-agentorbit: {ceilingTimeout: 6h}\n---\nYou code.\n",
		"workers/docs/worker.md":    "---\ndescription: writes docs\n---\nYou write docs.\n",
		"workers/private/worker.md": "---\nspawnableBy: []\n---\nNobody starts me.\n",
	} {
		if _, err := fs.SaveFile(rec.ID, path, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	v, err := fs.Publish(rec.ID)
	if err != nil {
		t.Fatalf("publish: %v %v", err, v.Problems)
	}
	ws, err := w.ws.CreateWorkstreamFrom("", "Team work", "", "build it", v.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := w.ws.Factories().Ensure(v.ID)
	ids := map[string]string{}
	for name := range c.Workers {
		ids[name] = c.TemplateID(name)
	}
	lead := w.get(t, ws.LeadExecutionID)
	sb := w.newSandbox(t, lead, "10.0.0.7")
	w.setState(t, lead, StateExecuting, map[string]any{"sandbox_id": sb.ID})
	return ws, sb, ids
}

func TestFactoryWorkstreamRunsForemanAndNamedWorkers(t *testing.T) {
	w := newWSEnv(t)
	ws, sb, ids := newTeamWorkstream(t, w)

	lead := w.get(t, ws.LeadExecutionID)
	if lead.TemplateID != ids["boss"] {
		t.Fatalf("lead template = %s, want the foreman %s", lead.TemplateID, ids["boss"])
	}
	// More than one worker: the lead's first prompt lists them.
	p := string(lead.Params)
	if !strings.Contains(p, "coder: writes code") || !strings.Contains(p, "docs: writes docs") || strings.Contains(p, "private") {
		t.Errorf("lead prompt lacks the worker menu: %s", p)
	}
	if tmpl := w.tmpls.Get(ids["coder"]); tmpl == nil || tmpl.Model != "m-coder" || tmpl.CeilingTimeout != "6h0m0s" {
		t.Errorf("coder template = %+v", tmpl)
	}

	for _, title := range []string{"a", "b", "c", "d"} {
		if _, err := w.call(t, sb, "create_task", `{"title":"`+title+`"}`); err != nil {
			t.Fatal(err)
		}
	}
	// Default: the first spawnable worker by name.
	res, err := w.call(t, sb, "start_worker", `{"task_id":"TASK-1","brief":"b"}`)
	if err != nil {
		t.Fatal(err)
	}
	if m := res.(map[string]any); m["template"] != ids["coder"] || m["worker"] != "coder" {
		t.Errorf("default worker = %v", m)
	}
	res, err = w.call(t, sb, "start_worker", `{"task_id":"TASK-2","brief":"b","worker":"docs"}`)
	if err != nil {
		t.Fatal(err)
	}
	if m := res.(map[string]any); m["template"] != ids["docs"] {
		t.Errorf("named worker = %v", m)
	}
	if task, _ := w.store.GetTask(ws.ID, "TASK-2"); task.Worker != "docs" {
		t.Errorf("task worker = %q", task.Worker)
	}
	for name, args := range map[string]string{
		"unknown worker":       `{"task_id":"TASK-3","brief":"b","worker":"nope"}`,
		"spawnableBy []":       `{"task_id":"TASK-3","brief":"b","worker":"private"}`,
		"the foreman":          `{"task_id":"TASK-3","brief":"b","worker":"boss"}`,
		"a legacy template id": `{"task_id":"TASK-3","brief":"b","template":"worker"}`,
	} {
		if _, err := w.call(t, sb, "start_worker", args); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestLegacyUnpinnedWorkstreamKeepsLeadWorkerTemplates(t *testing.T) {
	w := newWSEnv(t)
	ws, err := w.ws.CreateWorkstreamFrom("", "Old", "", "goal", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if lead := w.get(t, ws.LeadExecutionID); lead.TemplateID != RoleLead {
		t.Errorf("lead = %s", lead.TemplateID)
	}
	if _, err := w.ws.CreateTask(ws.ID, "t", ""); err != nil {
		t.Fatal(err)
	}
	ex, err := w.ws.StartWorker(ws.ID, "TASK-1", "brief", "")
	if err != nil || ex.TemplateID != RoleWorker {
		t.Errorf("worker = %+v %v", ex, err)
	}
}

func TestBuiltinWorkstreamLeadPromptUnchanged(t *testing.T) {
	w := newWSEnv(t)
	ws, err := w.ws.CreateWorkstream("", "Ship it", "", "build the thing")
	if err != nil {
		t.Fatal(err)
	}
	lead := w.get(t, ws.LeadExecutionID)
	if strings.Contains(string(lead.Params), "Workers you can start") {
		t.Error("a single-worker factory must not change the lead prompt")
	}
}

func TestWatcherReloadKeepsFactoryTemplates(t *testing.T) {
	reg := NewTemplateRegistry()
	reg.templates["fv-12345678-lead"] = &AgentTemplate{ID: "fv-12345678-lead"}
	reg.templates["gone"] = &AgentTemplate{ID: "gone"}
	NewTemplateWatcher(reg, t.TempDir()).reloadAll()
	if reg.Get("fv-12345678-lead").Deleted {
		t.Error("a compiled factory template must survive a TEMPLATES_DIR reload")
	}
	if !reg.Get("gone").Deleted {
		t.Error("a template whose directory is gone is still marked deleted")
	}
}
