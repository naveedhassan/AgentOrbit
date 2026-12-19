package internal

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// bpEnv is a workstream running the test factory testdata/factories/
// blueprint-review: triage (the lead's own stage) → work/implement (coder) →
// work/review (reviewer, gate approve) → end.
type bpEnv struct {
	*wsEnv
	wsr  *Workstream
	lead *Execution
	sb   *Sandbox // the lead's sandbox, for MCP calls
}

func readFactoryDir(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		files[filepath.ToSlash(rel)] = b
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func newBlueprintEnv(t *testing.T) *bpEnv {
	t.Helper()
	w := newWSEnv(t)
	st := w.ws.Factories().Store()
	rec, err := st.Create("blueprint-review", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveDraft(rec.ID, readFactoryDir(t, "testdata/factories/blueprint-review")); err != nil {
		t.Fatal(err)
	}
	v, err := st.Publish(rec.ID)
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	ws, err := w.ws.CreateWorkstreamFrom("", "Ship it", "", "build the thing", v.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	lead := w.get(t, ws.LeadExecutionID)
	// The lead is mid-turn, with a saved session a gate answer can resume.
	w.setState(t, lead, StateExecuting, map[string]any{
		"session_id": "ses-lead", "session_path": "/backup/lead",
		"chat_log": string(chatLogJSON(t, ChatMessage{Role: "user", Content: "goal"}, ChatMessage{Role: "assistant", Content: "planning"})),
	})
	lead = w.get(t, lead.ID)
	sb := w.newSandbox(t, lead, "10.0.0.20")
	if _, err := w.store.db.Exec(`UPDATE executions SET sandbox_id = ? WHERE id = ?`, sb.ID, lead.ID); err != nil {
		t.Fatal(err)
	}
	return &bpEnv{wsEnv: w, wsr: ws, lead: lead, sb: sb}
}

func (b *bpEnv) task(t *testing.T, id string) *Task {
	t.Helper()
	tk, err := b.store.GetTask(b.wsr.ID, id)
	if err != nil || tk == nil {
		t.Fatalf("task %s: %v", id, err)
	}
	return tk
}

// workers returns the workstream's worker executions.
func (b *bpEnv) workers(t *testing.T) []*Execution {
	t.Helper()
	ids, err := b.store.WorkstreamExecutionIDs(b.wsr.ID)
	if err != nil {
		t.Fatal(err)
	}
	var out []*Execution
	for _, id := range ids {
		if b.store.ExecutionRole(id) == RoleWorker {
			out = append(out, b.get(t, id))
		}
	}
	return out
}

// finishWorker ends a stage's worker the normal way: it reports done and its
// turn ends.
func (b *bpEnv) finishWorker(t *testing.T, taskID string) {
	t.Helper()
	tk := b.task(t, taskID)
	ex := b.get(t, tk.OwnerExecutionID)
	if err := b.ws.ReportStatus(b.wsr.ID, ex.ID, taskID, EventDone, "finished"); err != nil {
		t.Fatal(err)
	}
	b.setState(t, ex, StateCompleted, nil)
}

func (b *bpEnv) advance(t *testing.T, taskID, to, outputs string) (*AdvanceResult, error) {
	t.Helper()
	return b.ws.AdvanceStage(b.wsr.ID, b.lead.ID, taskID, to, outputs)
}

func TestBlueprintNewTaskStartsAtFirstStageAndLeadKnowsTheGraph(t *testing.T) {
	b := newBlueprintEnv(t)
	tk, err := b.ws.CreateTask(b.wsr.ID, "Add login", "")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Stage != "triage" || b.task(t, tk.ID).Stage != "triage" {
		t.Fatalf("stage = %q", tk.Stage)
	}
	var p map[string]string
	json.Unmarshal(b.lead.Params, &p)
	for _, want := range []string{"This factory has a blueprint", "work/implement (coder)", "work/review (reviewer)", "approve (opens on entry)"} {
		if !strings.Contains(p["prompt"], want) {
			t.Errorf("lead prompt lacks %q:\n%s", want, p["prompt"])
		}
	}
	// The blueprint tools are listed for this lead.
	names := map[string]bool{}
	for _, tool := range b.mcp.ToolsFor(b.sb) {
		names[tool.Name] = true
	}
	if !names["advance_stage"] || !names["open_gate"] {
		t.Errorf("tools = %v", names)
	}
}

func TestBlueprintIllegalEdgeIsRejected(t *testing.T) {
	b := newBlueprintEnv(t)
	tk, _ := b.ws.CreateTask(b.wsr.ID, "Add login", "")
	_, err := b.call(t, b.sb, "advance_stage", `{"task_id":"`+tk.ID+`","to":"work/review"}`)
	if err == nil || !strings.Contains(err.Error(), "not a declared next stage") ||
		!strings.Contains(err.Error(), "{stage: work/implement, when: the task needs code}") ||
		!strings.Contains(err.Error(), "{stage: end, when: nothing to do}") {
		t.Fatalf("err = %v", err)
	}
	if got := b.task(t, tk.ID); got.Stage != "triage" || got.Status != TaskTodo {
		t.Errorf("task moved: %+v", got)
	}
	if len(b.workers(t)) != 0 {
		t.Error("a worker was started")
	}
	// start_worker cannot run a stage the lead owns, nor another worker.
	if _, err := b.call(t, b.sb, "start_worker", `{"task_id":"`+tk.ID+`","brief":"x"}`); err == nil || !strings.Contains(err.Error(), "yours to run") {
		t.Errorf("start_worker on the lead's stage: %v", err)
	}
	// update_task cannot skip the blueprint to done.
	if _, err := b.call(t, b.sb, "update_task", `{"id":"`+tk.ID+`","status":"done"}`); err == nil || !strings.Contains(err.Error(), "advance_stage") {
		t.Errorf("update_task done: %v", err)
	}
}

func TestBlueprintInlineForemanStageStartsNoWorker(t *testing.T) {
	b := newBlueprintEnv(t)
	tk, _ := b.ws.CreateTask(b.wsr.ID, "Add login", "")
	waitFor(t, "the stage event in the lead's inbox", func() bool {
		evs, _ := b.store.UndeliveredEvents(b.wsr.ID)
		for _, e := range evs {
			if e.Kind == EventStage && strings.Contains(e.Payload, "Decide whether the task needs code") {
				return true
			}
		}
		return false
	})
	if len(b.workers(t)) != 0 {
		t.Fatal("an inline stage started a worker")
	}
	evs, _ := b.store.UndeliveredEvents(b.wsr.ID)
	msg := summarizeEvents(evs)
	if !strings.Contains(msg, tk.ID+" is at stage triage, which you run yourself now") || !strings.Contains(msg, "Decide whether the task needs code") {
		t.Errorf("wake message:\n%s", msg)
	}
}

func TestBlueprintChildStageStartsDeclaredWorkerWithBrief(t *testing.T) {
	b := newBlueprintEnv(t)
	tk, _ := b.ws.CreateTask(b.wsr.ID, "Add login", "")
	res, err := b.advance(t, tk.ID, "work/implement", "needs a login form")
	if err != nil {
		t.Fatal(err)
	}
	if res.Worker != "coder" || res.ExecutionID == "" {
		t.Fatalf("result = %+v", res)
	}
	ex := b.get(t, res.ExecutionID)
	c, _ := b.ws.blueprint(b.wsr.ID)
	if ex.TemplateID != c.TemplateID("coder") {
		t.Errorf("template = %s, want coder's %s", ex.TemplateID, c.TemplateID("coder"))
	}
	var p map[string]string
	json.Unmarshal(ex.Params, &p)
	for _, want := range []string{"Stage work/implement", "Implement the change described in the task.", "Produce: a branch with the change", "triage: needs a login form",
		"Files earlier stages of " + tk.ID + " produced are in /workspace", "/workspace is " + tk.ID + "'s working directory, shared by every worker of this task"} {
		if !strings.Contains(p["prompt"], want) {
			t.Errorf("brief lacks %q:\n%s", want, p["prompt"])
		}
	}
	got := b.task(t, tk.ID)
	if got.Stage != "work/implement" || got.Status != TaskInProgress || got.Worker != "coder" || got.StageOutputs["triage"] != "needs a login form" {
		t.Errorf("task = %+v", got)
	}
	// The coder's report tells the lead which stage finished and where it can go.
	b.finishWorker(t, tk.ID)
	evs, _ := b.store.UndeliveredEvents(b.wsr.ID)
	note := b.ws.stageNote(b.wsr.ID, evs)
	if !strings.Contains(note, "Stage work/implement of "+tk.ID+" finished; choose next with advance_stage: {stage: work/review}") {
		t.Errorf("stage note:\n%s", note)
	}
	// The next stage's worker mounts the same working tree.
	next, err := b.advance(t, tk.ID, "work/review", "")
	if err != nil {
		t.Fatal(err)
	}
	if k1, k2 := b.store.WorkspaceKey(res.ExecutionID), b.store.WorkspaceKey(next.ExecutionID); k1 != k2 || k1 != TaskWorkspaceKey(b.wsr.ID, tk.ID) {
		t.Errorf("stage workspaces: implement %q, review %q", k1, k2)
	}
	if k := b.store.WorkspaceKey(b.lead.ID); k != b.lead.ID {
		t.Errorf("lead workspace key = %q", k)
	}
}

func TestBlueprintGateBlocksAdvanceUntilAnswered(t *testing.T) {
	b := newBlueprintEnv(t)
	b.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("ok")}
	tk, _ := b.ws.CreateTask(b.wsr.ID, "Add login", "")
	if _, err := b.advance(t, tk.ID, "work/implement", ""); err != nil {
		t.Fatal(err)
	}
	b.finishWorker(t, tk.ID)
	res, err := b.advance(t, tk.ID, "work/review", "branch ws/TASK-1")
	if err != nil {
		t.Fatal(err)
	}
	if res.Worker != "reviewer" || len(res.GatesOpened) != 1 || res.GatesOpened[0] != "approve" {
		t.Fatalf("result = %+v", res)
	}
	// The lead is parked on the gate question.
	lead := b.get(t, b.lead.ID)
	if lead.State != StateAwaitingApproval || lead.PendingAction == nil || lead.PendingAction.Gate != "approve" ||
		lead.PendingAction.TaskID != tk.ID || !strings.Contains(lead.PendingAction.Question, "Approve the change?") {
		t.Fatalf("lead = %s %+v", lead.State, lead.PendingAction)
	}
	if got := b.task(t, tk.ID); got.GateAnswers == nil || got.GateAnswers["approve"] != nil {
		t.Fatalf("gate answers = %+v", got.GateAnswers)
	}
	b.finishWorker(t, tk.ID)
	if _, err := b.advance(t, tk.ID, "end", ""); err == nil || !strings.Contains(err.Error(), "gate approve waits") {
		t.Fatalf("advance with the gate open: %v", err)
	}

	// The user answers through the ask_user machinery; the answer is stored.
	if err := b.o.AnswerExecution(context.Background(), lead, "approved", true); err != nil {
		t.Fatal(err)
	}
	got := b.task(t, tk.ID)
	if a := got.GateAnswers["approve"]; a == nil || *a != "approved" {
		t.Fatalf("gate answer = %v", a)
	}
	waitForState(t, b.testEnv, b.lead.ID, StateCompleted)
	prompts := b.agent.sentPrompts()
	if len(prompts) == 0 || !strings.Contains(prompts[len(prompts)-1], "This answered gate approve of "+tk.ID) ||
		!strings.Contains(prompts[len(prompts)-1], "allowed: {stage: end, when: approved}") {
		t.Errorf("resume prompt = %v", prompts)
	}

	res, err = b.advance(t, tk.ID, "end", "")
	if err != nil {
		t.Fatalf("advance after the answer: %v", err)
	}
	if res.Status != TaskDone {
		t.Errorf("result = %+v", res)
	}
}

func TestBlueprintEndClosesTheTask(t *testing.T) {
	b := newBlueprintEnv(t)
	tk, _ := b.ws.CreateTask(b.wsr.ID, "Nothing to do", "")
	res, err := b.advance(t, tk.ID, "end", "")
	if err != nil {
		t.Fatal(err)
	}
	got := b.task(t, tk.ID)
	if res.Status != TaskDone || got.Status != TaskDone || got.Stage != "end" {
		t.Fatalf("result %+v, task %+v", res, got)
	}
	if _, err := b.advance(t, tk.ID, "work/implement", ""); err == nil {
		t.Error("a done task moved again")
	}
}

func TestBlueprintWorkerStillRunningBlocksEnd(t *testing.T) {
	b := newBlueprintEnv(t)
	tk, _ := b.ws.CreateTask(b.wsr.ID, "Add login", "")
	b.advance(t, tk.ID, "work/implement", "")
	b.finishWorker(t, tk.ID)
	res, err := b.advance(t, tk.ID, "work/review", "")
	if err != nil {
		t.Fatal(err)
	}
	// Answer the gate directly; the reviewer is still running.
	b.ws.onGateAnswer(b.lead.ID, tk.ID, "approve", "approved")
	if _, err := b.advance(t, tk.ID, "end", ""); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("end while %s runs: %v", res.ExecutionID, err)
	}
	if got := b.task(t, tk.ID); got.Stage != "work/review" {
		t.Errorf("stage = %q", got.Stage)
	}
}

func TestBlueprintFactoryWithoutBlueprintRejectsAdvanceStage(t *testing.T) {
	w := newWSEnv(t)
	ws, sb := w.newWorkstream(t, "10.0.0.21")
	tk, err := w.ws.CreateTask(ws.ID, "Plain", "")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Stage != "" {
		t.Errorf("stage = %q without a blueprint", tk.Stage)
	}
	if _, err := w.call(t, sb, "advance_stage", `{"task_id":"`+tk.ID+`","to":"end"}`); !errors.Is(err, ErrNoBlueprint) {
		t.Errorf("advance_stage: %v", err)
	}
	if _, err := w.call(t, sb, "open_gate", `{"task_id":"`+tk.ID+`","gate":"x"}`); !errors.Is(err, ErrNoBlueprint) {
		t.Errorf("open_gate: %v", err)
	}
	for _, tool := range w.mcp.ToolsFor(sb) {
		if tool.Name == "advance_stage" || tool.Name == "open_gate" {
			t.Errorf("%s listed without a blueprint", tool.Name)
		}
	}
}

// Routing back after a rejection: the rejected answer stays as history, no
// open gate of review lingers while the task is at implement (it would
// block the move and show a stale badge), and review's gate reopens when the
// task comes back to it.
func TestBlueprintRoutingBackLeavesNoOpenGateBehind(t *testing.T) {
	b := newBlueprintEnv(t)
	tk, _ := b.ws.CreateTask(b.wsr.ID, "Add login", "")
	if _, err := b.advance(t, tk.ID, "work/implement", ""); err != nil {
		t.Fatal(err)
	}
	b.finishWorker(t, tk.ID)
	if _, err := b.advance(t, tk.ID, "work/review", ""); err != nil {
		t.Fatal(err)
	}
	b.finishWorker(t, tk.ID)
	b.ws.onGateAnswer(b.lead.ID, tk.ID, "approve", "rejected")
	if _, err := b.advance(t, tk.ID, "work/implement", "needs tests"); err != nil {
		t.Fatalf("route back: %v", err)
	}
	got := b.task(t, tk.ID)
	if a := got.GateAnswers["approve"]; got.Stage != "work/implement" || a == nil || *a != "rejected" {
		t.Fatalf("at implement: stage %q, gate answers %v", got.Stage, got.GateAnswers)
	}
	api, _ := b.ws.GetTask(b.wsr.ID, tk.ID)
	if len(api.OpenGates) != 0 {
		t.Errorf("open gates at implement = %v", api.OpenGates)
	}

	// A stale open entry (written before this fix) does not block or show.
	stale := b.task(t, tk.ID)
	stale.GateAnswers["approve"] = nil
	b.store.SaveTask(stale)
	if api, _ := b.ws.GetTask(b.wsr.ID, tk.ID); len(api.OpenGates) != 0 {
		t.Errorf("stale open gate shown at implement: %v", api.OpenGates)
	}
	b.finishWorker(t, tk.ID)
	if _, err := b.advance(t, tk.ID, "work/review", ""); err != nil {
		t.Fatalf("a stale gate of another stage blocked the move: %v", err)
	}
	if a, ok := b.task(t, tk.ID).GateAnswers["approve"]; !ok || a != nil {
		t.Fatalf("approve not reopened at review: %v", a)
	}
	tasks, _ := b.ws.ListTasks(b.wsr.ID)
	for _, lt := range tasks {
		if lt.ID == tk.ID && (len(lt.OpenGates) != 1 || lt.OpenGates[0] != "approve") {
			t.Errorf("open gates at review = %v", lt.OpenGates)
		}
	}
}

// A move whose next stage cannot start is undone. The undo used to restore
// the gate answers map the move had already changed (it was shared), so the
// task went back to implement showing review's gate as open: {"approve": null}.
func TestBlueprintFailedMoveRestoresGateAnswers(t *testing.T) {
	b := newBlueprintEnv(t)
	tk, _ := b.ws.CreateTask(b.wsr.ID, "Add login", "")
	b.advance(t, tk.ID, "work/implement", "")
	b.finishWorker(t, tk.ID)
	if _, err := b.advance(t, tk.ID, "work/review", ""); err != nil {
		t.Fatal(err)
	}
	b.finishWorker(t, tk.ID)
	b.ws.onGateAnswer(b.lead.ID, tk.ID, "approve", "rejected")
	if _, err := b.advance(t, tk.ID, "work/implement", "add tests"); err != nil {
		t.Fatal(err)
	}
	b.finishWorker(t, tk.ID)

	launcher := b.ws.launcher
	b.ws.launcher = nil // the review worker cannot start
	if _, err := b.advance(t, tk.ID, "work/review", ""); err == nil {
		t.Fatal("the move should fail")
	}
	b.ws.launcher = launcher
	got := b.task(t, tk.ID)
	if a, ok := got.GateAnswers["approve"]; got.Stage != "work/implement" || !ok || a == nil || *a != "rejected" {
		t.Fatalf("after the failed move: stage %q, gate answers %v", got.Stage, got.GateAnswers)
	}
	if got.StageOutputs["work/implement"] != "" {
		t.Errorf("the failed move's outputs stayed: %v", got.StageOutputs)
	}
}
