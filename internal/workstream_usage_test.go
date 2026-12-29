package internal

import (
	"math"
	"net/http"
	"strings"
	"testing"
)

func addMetric(t *testing.T, w *wsEnv, execID, name string, v float64) {
	t.Helper()
	if _, err := w.store.db.Exec(`INSERT INTO metrics (execution_id, template_id, metric_name, metric_value, recorded_at) VALUES (?, 'x', ?, ?, ?)`,
		execID, name, v, now().Format(timeFormat)); err != nil {
		t.Fatal(err)
	}
}

func mkTask(t *testing.T, w *wsEnv, ws *Workstream) string {
	t.Helper()
	tk, err := w.ws.CreateTask(ws.ID, "t", "")
	if err != nil {
		t.Fatal(err)
	}
	return tk.ID
}

func usageSetup(t *testing.T) (*wsEnv, *Workstream, *Sandbox) {
	w := newWSEnv(t)
	ws, sb := w.newWorkstream(t, "10.9.0.2")
	return w, ws, sb
}

func TestUsageMetricsTotalsAcrossWorkersAndLead(t *testing.T) {
	w, ws, _ := usageSetup(t)
	ta, tb := mkTask(t, w, ws), mkTask(t, w, ws)
	e1, err := w.ws.StartWorker(ws.ID, ta, "do a", "")
	if err != nil {
		t.Fatal(err)
	}
	e2, err := w.ws.StartWorker(ws.ID, tb, "do b", "")
	if err != nil {
		t.Fatal(err)
	}
	addMetric(t, w, ws.LeadExecutionID, "llm_tokens_prompt", 1000000)
	addMetric(t, w, ws.LeadExecutionID, "llm_tokens_completion", 100000)
	addMetric(t, w, e1.ID, "llm_tokens_prompt", 500000)
	addMetric(t, w, e1.ID, "llm_tokens_completion_estimated", 50000)
	addMetric(t, w, e2.ID, "llm_tokens_prompt", 500000)
	addMetric(t, w, e2.ID, "llm_requests", 3)
	addMetric(t, w, "unrelated", "llm_tokens_prompt", 999)

	// unpriced: tokens only
	u, err := w.store.Usage(ws.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(u.Executions) != 3 || u.Total.PromptTokens != 2000000 || u.Total.CompletionTokens != 150000 || u.Total.Requests != 3 {
		t.Fatalf("usage = %+v", u)
	}
	if u.Priced || u.Total.USD != nil {
		t.Errorf("unpriced usage has USD: %+v", u.Total)
	}
	if u.Roles[RoleWorker].PromptTokens != 1000000 || u.Roles[RoleLead].PromptTokens != 1000000 {
		t.Errorf("roles = %+v", u.Roles)
	}
	var est int
	for _, r := range u.Executions {
		if r.Estimated {
			est++
		}
	}
	if est != 1 {
		t.Errorf("estimated rows = %d, want 1", est)
	}

	// priced: $3 in, $15 out per 1M
	if err := w.store.PatchSettings(ws.ID, map[string]any{
		"price_model": "m1", "prices": map[string]any{"m1": map[string]any{"in": 3, "out": 15}}}); err != nil {
		t.Fatal(err)
	}
	u, _ = w.store.Usage(ws.ID, nil)
	want := 2.0*3 + 0.15*15
	if u.Total.USD == nil || math.Abs(*u.Total.USD-want) > 1e-9 {
		t.Fatalf("total usd = %v, want %v", u.Total.USD, want)
	}
	if lead := u.Roles[RoleLead]; lead.USD == nil || math.Abs(*lead.USD-4.5) > 1e-9 {
		t.Errorf("lead usd = %v", lead.USD)
	}
}

func TestUsageBudgetBlocksStartWorker(t *testing.T) {
	w, ws, _ := usageSetup(t)
	ta, tb := mkTask(t, w, ws), mkTask(t, w, ws)
	if err := w.store.PatchSettings(ws.ID, map[string]any{
		"price_model": "m1", "prices": map[string]any{"m1": map[string]any{"in": 10, "out": 10}}, "budget_usd": 5}); err != nil {
		t.Fatal(err)
	}
	addMetric(t, w, ws.LeadExecutionID, "llm_tokens_prompt", 400000) // $4: under budget
	if _, err := w.ws.StartWorker(ws.ID, ta, "do a", ""); err != nil {
		t.Fatalf("under budget: %v", err)
	}
	addMetric(t, w, ws.LeadExecutionID, "llm_tokens_completion", 100000) // $5: at budget
	_, err := w.ws.StartWorker(ws.ID, tb, "do b", "")
	if err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("over budget err = %v", err)
	}
	if tk, _ := w.ws.GetTask(ws.ID, tb); tk.Status != TaskTodo {
		t.Errorf("blocked task status = %s", tk.Status)
	}
	rows, _ := w.store.ListActivity(ws.ID, 0, 50)
	found := false
	for _, r := range rows {
		if r.Name == "budget_exceeded" {
			found = true
		}
	}
	if !found {
		t.Error("no budget_exceeded activity row")
	}
}

func TestUsageSettingsValidation(t *testing.T) {
	w := newWSEnv(t)
	ws, _ := w.ws.CreateWorkstream("", "T", "", "g")
	for _, bad := range []map[string]any{
		{"budget_usd": -1},
		{"prices": map[string]any{"m": map[string]any{"in": -1, "out": 1}}},
		{"prices": map[string]any{" ": map[string]any{"in": 1, "out": 1}}},
		{"prices": "x"},
	} {
		if err := w.store.PatchSettings(ws.ID, bad); err == nil {
			t.Errorf("patch %v accepted", bad)
		}
	}
}

func TestUsageRoute(t *testing.T) {
	s, e, _ := newAuthServer(t)
	ws := createWS(t, s, "tok-a")
	path := "/api/workstreams/" + ws.ID + "/usage"
	if c := do(s, "GET", path, "tok-b", "").Code; c != http.StatusNotFound {
		t.Errorf("other user = %d, want 404", c)
	}
	if c := do(s, "GET", path, "", "").Code; c != http.StatusUnauthorized {
		t.Errorf("anonymous = %d, want 401", c)
	}
	ts := now().Format(timeFormat)
	if _, err := e.store.db.Exec(`INSERT INTO executions (id, event_id, trigger_type, trigger_source, template_id, created_at, updated_at, workstream_id, role)
		VALUES ('ex1', 'ev1', 'manual', 'test', 'lead', ?, ?, ?, 'lead')`, ts, ts, ws.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.db.Exec(`INSERT INTO metrics (execution_id, template_id, metric_name, metric_value, recorded_at) VALUES ('ex1', 'x', 'llm_tokens_prompt', 7, ?)`, ts); err != nil {
		t.Fatal(err)
	}
	w := do(s, "GET", path, "tok-a", "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET usage = %d %s", w.Code, w.Body)
	}
	var u WorkstreamUsage
	decodeData(t, w.Body.Bytes(), &u)
	if u.Total.PromptTokens != 7 || len(u.Executions) != 1 || u.Executions[0].Role != RoleLead {
		t.Errorf("usage = %+v", u)
	}
}

// Each execution is priced by the model it ran, not one workstream-wide model.
func TestUsagePricesEachExecutionByItsModel(t *testing.T) {
	w, ws, _ := usageSetup(t)
	ta, tb := mkTask(t, w, ws), mkTask(t, w, ws)
	e1, err := w.ws.StartWorker(ws.ID, ta, "do a", "")
	if err != nil {
		t.Fatal(err)
	}
	e2, err := w.ws.StartWorker(ws.ID, tb, "do b", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.store.SetExecutionAgentConfig(e1.ID, AgentConfig{Model: "cheap"}); err != nil {
		t.Fatal(err)
	}
	if err := w.store.SetExecutionAgentConfig(e2.ID, AgentConfig{Model: "unlisted"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{ws.LeadExecutionID, e1.ID, e2.ID} {
		addMetric(t, w, id, "llm_tokens_prompt", 1000000)
	}
	if err := w.store.PatchSettings(ws.ID, map[string]any{"price_model": "default", "prices": map[string]any{
		"default": map[string]any{"in": 10, "out": 0}, "cheap": map[string]any{"in": 1, "out": 0}}}); err != nil {
		t.Fatal(err)
	}
	u, err := w.ws.Usage(ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]UsageRow{}
	for _, r := range u.Executions {
		by[r.ExecutionID] = r
	}
	if r := by[e1.ID]; r.Model != "cheap" || r.USD == nil || math.Abs(*r.USD-1) > 1e-9 || r.PriceAssumed {
		t.Errorf("cheap worker = %+v usd %v", r, r.USD)
	}
	if r := by[e2.ID]; r.USD == nil || math.Abs(*r.USD-10) > 1e-9 || !r.PriceAssumed {
		t.Errorf("unlisted worker should use the default price and say so: %+v", r)
	}
	if r := by[ws.LeadExecutionID]; r.USD == nil || math.Abs(*r.USD-10) > 1e-9 {
		t.Errorf("lead (template model, not listed) = %+v", r)
	}
	if u.Total.USD == nil || math.Abs(*u.Total.USD-21) > 1e-9 {
		t.Errorf("total = %v, want 21", u.Total.USD)
	}
}
