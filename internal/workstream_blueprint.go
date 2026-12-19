package internal

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"

	"agentorbit/internal/factory"
)

// Blueprints run lead-driven and Go-checked (design decision 1). The foreman
// moves each task along the factory's blueprint with advance_stage; Go
// refuses undeclared edges and stages whose gate waits for the user, starts
// the worker a stage names, and hands stages the foreman runs itself to its
// next wake-up. Factories without a blueprint keep free planning.

// EventStage is an inbox event that hands the foreman a stage it runs itself.
const EventStage = "stage"

// ActivityStageChanged is the activity kind of a stage move.
const ActivityStageChanged = "stage_changed"

// ErrNoBlueprint: the workstream's factory has no blueprint.
var ErrNoBlueprint = errors.New("this workstream's factory has no blueprint; plan tasks freely with start_worker and update_task")

// blueprint returns the workstream's compiled factory and stage graph. The
// graph is nil when the factory has none (or the workstream is unpinned).
func (w *WorkstreamManager) blueprint(wsID string) (*factory.Compiled, *factory.StageGraph) {
	if w.factories == nil {
		return nil, nil
	}
	ws, err := w.store.GetWorkstream(wsID)
	if err != nil || ws == nil || ws.FactoryVersionID == "" {
		return nil, nil
	}
	c, err := w.compiledFor(ws)
	if err != nil {
		return nil, nil
	}
	return c, c.Graph()
}

// HasBlueprint reports whether the workstream's factory has a blueprint.
func (w *WorkstreamManager) HasBlueprint(wsID string) bool {
	_, g := w.blueprint(wsID)
	return g != nil
}

// openGates lists the gates of the task's current stage that wait for an
// answer. An unanswered entry of another stage's gate (a row written before
// stage moves cleared them) does not count.
func openGates(g *factory.StageGraph, t *Task) []string {
	var cur map[string]bool
	if g != nil {
		cur = map[string]bool{}
		if s := g.Stage(t.Stage); s != nil {
			for _, gt := range s.Gates {
				cur[gt.Name] = true
			}
		}
	}
	var out []string
	for name, a := range t.GateAnswers {
		if a == nil && (cur == nil || cur[name]) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// enterStage moves t to stage s: the gates left open in the stage it leaves
// are dropped (answers stay as history), and s's unconditional gates open,
// replacing an earlier answer (a gate is asked again each time).
func enterStage(t *Task, to string, s *factory.GraphLeaf) (opened []string) {
	for name, a := range t.GateAnswers {
		if a == nil {
			delete(t.GateAnswers, name)
		}
	}
	t.Stage = to
	if s != nil {
		for _, gate := range s.Gates {
			if gate.When == "" {
				if t.GateAnswers == nil {
					t.GateAnswers = map[string]*string{}
				}
				t.GateAnswers[gate.Name] = nil
				opened = append(opened, gate.Name)
			}
		}
	}
	if len(t.GateAnswers) == 0 {
		t.GateAnswers = nil
	}
	return opened
}

func describeEdges(es []factory.StageEdge) string {
	parts := make([]string, 0, len(es))
	for _, e := range es {
		if e.When != "" {
			parts = append(parts, fmt.Sprintf("{stage: %s, when: %s}", e.Stage, e.When))
		} else {
			parts = append(parts, fmt.Sprintf("{stage: %s}", e.Stage))
		}
	}
	return strings.Join(parts, ", ")
}

// stageBrief is what a stage's worker (or the foreman, inline) is told: the
// stage prompt, its declared inputs and outputs, and what earlier stages
// produced.
func stageBrief(c *factory.Compiled, s *factory.GraphLeaf, t *Task, note string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Stage %s of the factory's blueprint", s.Name)
	if s.DisplayName != "" {
		fmt.Fprintf(&b, " (%s)", s.DisplayName)
	}
	b.WriteString(".\n\n" + c.Factory.StagePrompt(s) + "\n")
	if s.Inputs != "" {
		fmt.Fprintf(&b, "\nInputs: %s\n", s.Inputs)
	}
	if s.Outputs != "" {
		fmt.Fprintf(&b, "\nProduce: %s\n", s.Outputs)
	}
	if len(t.StageOutputs) > 0 {
		b.WriteString("\nOutputs of earlier stages:\n")
		names := make([]string, 0, len(t.StageOutputs))
		for n := range t.StageOutputs {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			fmt.Fprintf(&b, "- %s: %s\n", n, t.StageOutputs[n])
		}
	}
	answered := map[string]string{}
	for g, a := range t.GateAnswers {
		if a != nil {
			answered[g] = *a
		}
	}
	if len(answered) > 0 {
		b.WriteString("\nThe user's gate answers:\n")
		for _, g := range sortedKeys(answered) {
			fmt.Fprintf(&b, "- %s: %s\n", g, answered[g])
		}
	}
	if len(t.StageOutputs) > 0 && !s.Inline {
		fmt.Fprintf(&b, "\nFiles earlier stages of %s produced are in %s (this task's working directory, kept across its stages); files they shared with the lead are in /home/agent/shared.\n", t.ID, WorkspaceMount)
	}
	if strings.TrimSpace(note) != "" {
		b.WriteString("\nFrom the lead:\n" + strings.TrimSpace(note) + "\n")
	}
	return b.String()
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// initialStage puts a new task of a blueprint workstream in the first stage.
func (w *WorkstreamManager) initialStage(t *Task) {
	c, g := w.blueprint(t.WorkstreamID)
	if g == nil {
		return
	}
	first := g.First()
	s := g.Stage(first)
	enterStage(t, first, s)
	if s != nil {
		if s.Inline {
			defer w.handInline(c, s, t, "")
		}
	}
}

// handInline gives the foreman a stage it runs itself at its next wake-up.
func (w *WorkstreamManager) handInline(c *factory.Compiled, s *factory.GraphLeaf, t *Task, note string) {
	go func() { // CreateTaskWith holds w.mu; the event needs none of it
		if err := w.onEvent(t.WorkstreamID, EventStage, eventPayload{TaskID: t.ID, Summary: s.Name, Text: stageBrief(c, s, t, note)}); err != nil {
			log.Printf("workstream %s: hand stage %s to the lead: %v", t.WorkstreamID, s.Name, err)
		}
	}()
}

// AdvanceResult is advance_stage's answer to the foreman.
type AdvanceResult struct {
	TaskID      string   `json:"task_id"`
	From        string   `json:"from"`
	Stage       string   `json:"stage"`
	Worker      string   `json:"worker,omitempty"`
	ExecutionID string   `json:"execution_id,omitempty"`
	Inline      bool     `json:"inline,omitempty"`
	Status      string   `json:"status"`
	GatesOpened []string `json:"gates_opened,omitempty"`
	Note        string   `json:"note"`
}

// AdvanceStage is the advance_stage tool: it moves a task along a declared
// edge of its current stage, records the stage's outputs and runs the next
// stage (its worker, the foreman's next wake, or the end of the task).
func (w *WorkstreamManager) AdvanceStage(wsID, leadExecID, taskID, to, outputs string) (*AdvanceResult, error) {
	c, g := w.blueprint(wsID)
	if g == nil {
		return nil, ErrNoBlueprint
	}
	to = strings.TrimSpace(to)
	w.mu.Lock()
	t, err := w.store.GetTask(wsID, taskID)
	if err != nil || t == nil {
		w.mu.Unlock()
		if err == nil {
			err = ErrTaskNotFound
		}
		return nil, err
	}
	if t.Status == TaskDone || t.Status == TaskCanceled {
		w.mu.Unlock()
		return nil, fmt.Errorf("%s is %s", t.ID, t.Status)
	}
	from := t.Stage
	if !g.Allows(from, to) {
		w.mu.Unlock()
		where := "stage " + from
		if from == "" {
			where = "no stage yet"
		}
		return nil, fmt.Errorf("%s is at %s; %q is not a declared next stage. Allowed: %s", t.ID, where, to, describeEdges(g.Edges(from)))
	}
	if open := openGates(g, t); len(open) > 0 {
		w.mu.Unlock()
		return nil, fmt.Errorf("%s cannot leave stage %s: gate %s waits for the user's answer", t.ID, from, strings.Join(open, ", "))
	}
	w.mu.Unlock()
	if to == factory.StageEnd {
		if err := w.CheckLeadMayClose(wsID, taskID, TaskDone); err != nil {
			return nil, err
		}
	}

	w.mu.Lock()
	before := *t
	// before shares the maps; give t its own so a revert restores them.
	t.StageOutputs = copyMap(t.StageOutputs)
	t.GateAnswers = copyMap(t.GateAnswers)
	if strings.TrimSpace(outputs) != "" && from != "" {
		if t.StageOutputs == nil {
			t.StageOutputs = map[string]string{}
		}
		t.StageOutputs[from] = strings.TrimSpace(outputs)
	}
	next := g.Stage(to)
	opened := enterStage(t, to, next)
	if err := w.store.SaveTask(t); err != nil {
		w.mu.Unlock()
		return nil, err
	}
	w.mirrorTask(t)
	w.mu.Unlock()
	w.publish(wsID, WorkstreamChange{Kind: "tasks", ID: t.ID})
	if _, err := w.store.InsertActivity(Activity{WorkstreamID: wsID, ExecutionID: leadExecID, Role: RoleLead,
		Kind: ActivityStageChanged, Name: t.ID, Summary: fmt.Sprintf("%s: %s -> %s", t.ID, stageLabel(from), to), CreatedAt: w.clock.Now()}); err == nil {
		w.publish(wsID, WorkstreamChange{Kind: "activity"})
	}

	res := &AdvanceResult{TaskID: t.ID, From: from, Stage: to}
	revert := func(cause error) (*AdvanceResult, error) {
		w.mu.Lock()
		if cur, _ := w.store.GetTask(wsID, taskID); cur != nil {
			cur.Stage, cur.StageOutputs, cur.GateAnswers = before.Stage, before.StageOutputs, before.GateAnswers
			w.store.SaveTask(cur)
			w.mirrorTask(cur)
		}
		w.mu.Unlock()
		w.publish(wsID, WorkstreamChange{Kind: "tasks", ID: taskID})
		return nil, cause
	}
	switch {
	case to == factory.StageEnd:
		if t.Status == TaskTodo {
			st := TaskInProgress
			if _, err := w.UpdateTask(wsID, taskID, TaskUpdate{Status: &st}); err != nil {
				return revert(err)
			}
		}
		st := TaskDone
		done, err := w.UpdateTask(wsID, taskID, TaskUpdate{Status: &st})
		if err != nil {
			return revert(err)
		}
		res.Status = done.Status
		res.Note = "The task reached the end of the blueprint and is done."
		return res, nil
	case next.Inline:
		res.Inline, res.Worker, res.Status = true, next.Worker, t.Status
		w.handInline(c, next, t, outputs)
		res.Note = "This stage is yours. Its instructions arrive at your next wake-up; end your turn now."
	default:
		ex, err := w.startWorker(wsID, taskID, stageBrief(c, next, t, outputs), next.Worker, AgentConfig{}, true)
		if err != nil {
			return revert(err)
		}
		res.Worker, res.ExecutionID, res.Status = next.Worker, ex.ID, TaskInProgress
		res.Note = fmt.Sprintf("Started %s for stage %s. Its report wakes you; then choose the next stage.", next.Worker, to)
	}
	for _, gate := range opened {
		if err := w.askGate(wsID, leadExecID, t, next, gate); err != nil {
			res.Note += fmt.Sprintf(" Gate %s is open but could not be put to the user now (%v); call open_gate(%s, %s) later.", gate, err, t.ID, gate)
			continue
		}
		res.GatesOpened = append(res.GatesOpened, gate)
	}
	if len(res.GatesOpened) > 0 {
		res.Note += " Gate " + strings.Join(res.GatesOpened, ", ") + " was put to the user; the task cannot leave this stage until it is answered. End your turn; the answer resumes you."
	}
	return res, nil
}

func stageLabel(s string) string {
	if s == "" {
		return "start"
	}
	return s
}

// gateAsker parks the foreman on a gate question. *Orchestrator implements it.
type gateAsker interface {
	askGate(execID, question, taskID, gate string) error
}

// askGate puts a gate of the task's stage to the user through the ask_user
// machinery: the foreman parks until the answer arrives.
func (w *WorkstreamManager) askGate(wsID, leadExecID string, t *Task, s *factory.GraphLeaf, gate string) error {
	ga, ok := w.asker.(gateAsker)
	if !ok || leadExecID == "" {
		return ErrNoLauncher
	}
	var spec *factory.Gate
	for i := range s.Gates {
		if s.Gates[i].Name == gate {
			spec = &s.Gates[i]
		}
	}
	if spec == nil {
		return fmt.Errorf("stage %s has no gate %q", s.Name, gate)
	}
	q := fmt.Sprintf("Gate %q for %s (%s), stage %s: %s", gate, t.ID, t.Title, s.Name, strings.TrimSpace(spec.Prompt))
	if spec.Outputs != "" {
		q += "\nAnswer with: " + spec.Outputs
	}
	if err := ga.askGate(leadExecID, q, t.ID, gate); err != nil {
		return err
	}
	w.publish(wsID, WorkstreamChange{Kind: "waiting", ID: leadExecID})
	w.notify(wsID, NotifyAskUser, "A blueprint gate needs your answer", q, leadExecID)
	return nil
}

// OpenGate is the open_gate tool: the foreman opens a gate of the task's
// current stage (one with a `when`, or one to ask again).
func (w *WorkstreamManager) OpenGate(wsID, leadExecID, taskID, gate string) (map[string]any, error) {
	_, g := w.blueprint(wsID)
	if g == nil {
		return nil, ErrNoBlueprint
	}
	w.mu.Lock()
	t, err := w.store.GetTask(wsID, taskID)
	if err != nil || t == nil {
		w.mu.Unlock()
		if err == nil {
			err = ErrTaskNotFound
		}
		return nil, err
	}
	s := g.Stage(t.Stage)
	found := false
	var names []string
	if s != nil {
		for _, gt := range s.Gates {
			names = append(names, gt.Name)
			found = found || gt.Name == gate
		}
	}
	if !found {
		w.mu.Unlock()
		if len(names) == 0 {
			return nil, fmt.Errorf("stage %s of %s has no gates", stageLabel(t.Stage), t.ID)
		}
		return nil, fmt.Errorf("stage %s of %s has no gate %q (its gates: %s)", t.Stage, t.ID, gate, strings.Join(names, ", "))
	}
	if t.GateAnswers == nil {
		t.GateAnswers = map[string]*string{}
	}
	t.GateAnswers[gate] = nil
	if err := w.store.SaveTask(t); err != nil {
		w.mu.Unlock()
		return nil, err
	}
	w.mirrorTask(t)
	w.mu.Unlock()
	w.publish(wsID, WorkstreamChange{Kind: "tasks", ID: t.ID})
	if err := w.askGate(wsID, leadExecID, t, s, gate); err != nil {
		return nil, fmt.Errorf("gate %s is open but could not be put to the user: %w", gate, err)
	}
	return map[string]any{"task_id": t.ID, "stage": t.Stage, "gate": gate, "status": "waiting_for_user",
		"note": "The gate was put to the user. End your turn now; the answer resumes you."}, nil
}

// onGateAnswer stores a gate's answer on its task (gate_answers) and tells
// the resumed foreman where the task can go next.
func (w *WorkstreamManager) onGateAnswer(execID, taskID, gate, answer string) string {
	_, wsID := w.store.ExecutionRoleWorkstream(execID)
	if wsID == "" {
		return ""
	}
	_, g := w.blueprint(wsID)
	w.mu.Lock()
	t, err := w.store.GetTask(wsID, taskID)
	if err != nil || t == nil {
		w.mu.Unlock()
		return ""
	}
	if t.GateAnswers == nil {
		t.GateAnswers = map[string]*string{}
	}
	a := strings.TrimSpace(answer)
	t.GateAnswers[gate] = &a
	if err := w.store.SaveTask(t); err != nil {
		log.Printf("workstream %s: store gate %s answer: %v", wsID, gate, err)
	}
	w.mirrorTask(t)
	w.mu.Unlock()
	w.publish(wsID, WorkstreamChange{Kind: "tasks", ID: t.ID})
	note := fmt.Sprintf("\n\nThis answered gate %s of %s (stage %s).", gate, t.ID, t.Stage)
	if g != nil {
		if open := openGates(g, t); len(open) > 0 {
			note += " Still waiting: gate " + strings.Join(open, ", ") + "."
		} else {
			note += " Choose the next stage with advance_stage; allowed: " + describeEdges(g.Edges(t.Stage)) + "."
		}
	}
	return note
}

// stageStartAllowed says whether a blueprint stage may start a worker on t:
// the previous stage's worker must be over.
func (w *WorkstreamManager) stageStartAllowed(t *Task) error {
	switch t.Status {
	case TaskTodo, TaskInReview:
		return nil
	case TaskInProgress:
		if t.OwnerExecutionID == "" {
			return nil
		}
		if owner, err := w.store.GetExecution(t.OwnerExecutionID); err == nil && owner != nil && !owner.State.IsTerminal() {
			return fmt.Errorf("%s's worker for the previous stage is still running (%s); wait for its report", t.ID, owner.State)
		}
		return nil
	}
	return fmt.Errorf("%s is %s", t.ID, t.Status)
}

// stageWorker adapts a start_worker call on a blueprint task: the worker is
// the one the task's stage names, and the brief carries the stage prompt.
func (w *WorkstreamManager) stageWorker(wsID, taskID, worker, brief string) (string, string, error) {
	c, g := w.blueprint(wsID)
	if g == nil {
		return worker, brief, nil
	}
	t, err := w.store.GetTask(wsID, taskID)
	if err != nil || t == nil || t.Stage == "" {
		return worker, brief, err
	}
	s := g.Stage(t.Stage)
	if s == nil {
		return "", "", fmt.Errorf("%s is at %s; nothing to start", t.ID, t.Stage)
	}
	if s.Inline {
		return "", "", fmt.Errorf("stage %s of %s is yours to run; do it, then call advance_stage", s.Name, t.ID)
	}
	if worker != "" && worker != s.Worker {
		return "", "", fmt.Errorf("stage %s of %s is run by %s, not %s", s.Name, t.ID, s.Worker, worker)
	}
	return s.Worker, stageBrief(c, s, t, brief), nil
}

// blueprintGuide is the foreman's introduction to the blueprint.
func blueprintGuide(g *factory.StageGraph) string {
	if g == nil {
		return ""
	}
	return "\n\nThis factory has a blueprint. Every task moves through its stages; create_task puts a new task at stage " + g.First() +
		". Move a task with advance_stage(task_id, to, outputs) along a declared edge only: you judge which `when` holds, and the orchestrator starts the worker the stage names (start_worker runs the task's current stage). Stages marked as yours you run yourself. A gate pauses the task for the user; it cannot leave the stage until the gate is answered. Reaching end completes the task.\n\nStages (→ allowed next stages):\n" +
		g.Summary()
}

// stageNote adds blueprint context to a wake message: which stage a reporting
// worker finished, where each open task stands, and its allowed next stages.
func (w *WorkstreamManager) stageNote(wsID string, events []WorkstreamEvent) string {
	_, g := w.blueprint(wsID)
	if g == nil {
		return ""
	}
	tasks, err := w.store.ListTasks(wsID)
	if err != nil {
		return ""
	}
	byID := map[string]*Task{}
	for _, t := range tasks {
		byID[t.ID] = t
	}
	var b strings.Builder
	for _, e := range events {
		if e.Kind != EventDone {
			continue
		}
		var p eventPayload
		json.Unmarshal([]byte(e.Payload), &p)
		if t := byID[p.TaskID]; t != nil && t.Stage != "" && t.Stage != factory.StageEnd {
			fmt.Fprintf(&b, "\nStage %s of %s finished; choose next with advance_stage: %s", t.Stage, t.ID, describeEdges(g.Edges(t.Stage)))
		}
	}
	var lines []string
	for _, t := range tasks {
		if t.Stage == "" || t.Status == TaskDone || t.Status == TaskCanceled {
			continue
		}
		line := fmt.Sprintf("- %s (%s): stage %s", t.ID, t.Status, t.Stage)
		if open := openGates(g, t); len(open) > 0 {
			line += ", gate " + strings.Join(open, ", ") + " waits for the user"
		}
		lines = append(lines, line)
	}
	if len(lines) > 0 {
		b.WriteString("\n\nTasks by blueprint stage:\n" + strings.Join(lines, "\n"))
	}
	return b.String()
}

// copyMap is a shallow copy (nil stays nil).
func copyMap[V any](m map[string]V) map[string]V {
	if m == nil {
		return nil
	}
	out := make(map[string]V, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
