package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
)

// WorkstreamMCP is the built-in `orchestrator` MCP service: the tools a lead
// uses to plan and start workers, and the read tools workers share. The role
// comes from the execution running in the calling sandbox, never from the
// request.
type WorkstreamMCP struct {
	ws *WorkstreamManager
	// prs opens PRs for one workstream, as its owner
	// (GitHubClient.PROpeners). nil: open_pr reports that GitHub is not
	// configured.
	prs func(ws *Workstream) PROpener
}

// SetPROpener enables the open_pr tool.
func (m *WorkstreamMCP) SetPROpener(p func(ws *Workstream) PROpener) { m.prs = p }

func NewWorkstreamMCP(ws *WorkstreamManager) *WorkstreamMCP { return &WorkstreamMCP{ws: ws} }

var (
	leadOnly   = []string{RoleLead}
	leadWorker = []string{RoleLead, RoleWorker}
	workerOnly = []string{RoleWorker}
)

func (m *WorkstreamMCP) Tools() []ToolSpec {
	return []ToolSpec{
		{"create_task", "Create a task in this workstream. Returns the task with its TASK-n id.",
			schema(`{"title":{"type":"string"},"notes":{"type":"string"},"depends_on":{"type":"array","items":{"type":"string"},"description":"Task ids that must be done before this task's worker can start"}}`, "title"), leadOnly},
		{"update_task", "Change a task's status (todo, in_progress, in_review, done, canceled), title or notes. A task with a worker can only be marked done after that worker reports done (it may still be finishing up then); you cannot close it while the worker is still working on it.",
			schema(`{"id":{"type":"string"},"status":{"type":"string"},"title":{"type":"string"},"notes":{"type":"string"},"depends_on":{"type":"array","items":{"type":"string"},"description":"Replaces the task's dependencies"},"sort_order":{"type":"integer"}}`, "id"), leadOnly},
		{"delete_task", "Delete a task.", schema(`{"id":{"type":"string"}}`, "id"), leadOnly},
		{"read_task", "Read one task.", schema(`{"id":{"type":"string"}}`, "id"), leadWorker},
		{"list_tasks", "List all tasks in this workstream.", schema(`{}`), leadWorker},
		{"start_worker", "Start a worker agent for a todo task. Returns at once; the worker runs in parallel (at most the workstream's worker cap run at a time, the rest wait queued). End your turn after starting workers.",
			schema(`{"task_id":{"type":"string"},"brief":{"type":"string","description":"What the worker must do; workers do not see your conversation"},"worker":{"type":"string","description":"Which of the factory's workers to start (defaults to its first worker); see your first message for the list"},"model":{"type":"string","description":"Model override; must be on the workstream's allow-list"},"skills":{"type":"array","items":{"type":"string"},"description":"Extra skills; must be on the allow-list"},"mcp":{"type":"array","items":{"type":"string"},"description":"Extra MCP servers; must be on the allow-list"}}`, "task_id", "brief"), leadOnly},
		{"ask_user", "Ask the user a question and wait for the answer. Use it when you need a decision or information only the user has. Returns at once; end your turn right after calling it. You are resumed with the answer.",
			schema(`{"question":{"type":"string"}}`, "question"), leadWorker},
		{"report_status", "Tell the lead how your task is going: kind is progress, blocked or done. Report done once, when the work is finished and any PR is open; then end your turn.",
			schema(`{"kind":{"type":"string","enum":["progress","blocked","done"]},"summary":{"type":"string"}}`, "kind", "summary"), workerOnly},
		{"open_pr", "Open a pull request for your task from the branch you pushed through the git proxy (ws-<workstream id>/<task id>). The orchestrator holds the GitHub token. Returns the PR url and stores it on the task.",
			schema(`{"task_id":{"type":"string","description":"Your task id; defaults to your own task"},"title":{"type":"string"},"body":{"type":"string"}}`, "title"), workerOnly},
		{"message_agent", "Send a message to the worker of a task. A worker between turns (idle, with its context kept) resumes with it, so one worker can take follow-up work on its task; a worker mid-turn must be interrupted first (interrupt_agent). Returns at once.",
			schema(`{"task_id":{"type":"string"},"text":{"type":"string"}}`, "task_id", "text"), leadOnly},
		{"interrupt_agent", "Abort the running turn of a task's worker (it stops what it is doing). Follow with message_agent to redirect it.",
			schema(`{"task_id":{"type":"string"}}`, "task_id"), leadOnly},
		{"agent_status", "Read a task's worker: state, its last report and, while it runs, its recent messages. Costs no LLM call.",
			schema(`{"task_id":{"type":"string"}}`, "task_id"), leadOnly},
		{"ask_lead", "Ask the lead a question about your task and keep your task context. Depending on the workstream's autonomy the lead answers (reply arrives as a message that resumes you) or the question goes to the user. Returns at once; end your turn right after calling it.",
			schema(`{"question":{"type":"string"}}`, "question"), workerOnly},
		{"create_automation", "Create an automation that messages you (or one agent) on a schedule or event. trigger_type: cron (cron_expr 5 fields plus tz, e.g. \"0 9 * * 1-5\" Europe/Berlin), github (filter on pr fields: state, checks, review_state, mergeable, task_id) or webhook (filter.source required, filter.event optional; deliveries to /hooks/<source> must be HMAC-SHA256 signed with a per-automation secret the user can read once, and {{summary}} is the payload's title, summary, message or action field). message_template may use {{name}}, {{time}}, {{pr}}, {{summary}}. Unless the workstream's autonomy is high it stays unapproved, and never fires, until the user approves it.",
			schema(`{"name":{"type":"string"},"trigger_type":{"type":"string","enum":["cron","github","webhook"]},"cron_expr":{"type":"string"},"tz":{"type":"string"},"filter":{"type":"object","additionalProperties":{"type":"string"}},"target":{"type":"string","enum":["lead","execution"]},"target_execution_id":{"type":"string"},"message_template":{"type":"string"}}`, "name", "trigger_type", "message_template"), leadOnly},
		{"list_automations", "List this workstream's automations with their approval and enabled state.", schema(`{}`), leadOnly},
		{"delete_automation", "Delete one of this workstream's automations.", schema(`{"id":{"type":"string"}}`, "id"), leadOnly},
		{"advance_stage", "Blueprint factories only: move a task to the next stage along a declared edge of its current stage (you judge which `when` holds). Records outputs for the stage it leaves, then runs the next stage: starts the stage's worker, hands you a stage you run yourself at your next wake-up, or completes the task at end. Refused for an undeclared edge or while a gate of the current stage waits for the user.",
			schema(`{"task_id":{"type":"string"},"to":{"type":"string","description":"The next stage (qualified name such as work/review) or end"},"outputs":{"type":"string","description":"What the stage you leave produced; passed to later stages"}}`, "task_id", "to"), leadOnly},
		{"open_gate", "Blueprint factories only: put a gate of a task's current stage to the user (gates with a `when` are opened by you when it holds). The task cannot leave the stage until the gate is answered; end your turn after calling it.",
			schema(`{"task_id":{"type":"string"},"gate":{"type":"string"}}`, "task_id", "gate"), leadOnly},
		{"message_lead", "Write to the lead without ending your task: a question, a finding or a heads-up. It reaches the lead's next wake-up; use ask_user if you need the user.",
			schema(`{"text":{"type":"string"}}`, "text"), workerOnly},
	}
}

func schema(props string, required ...string) json.RawMessage {
	req, _ := json.Marshal(required)
	if required == nil {
		req = []byte("[]")
	}
	return json.RawMessage(fmt.Sprintf(`{"type":"object","properties":%s,"required":%s}`, props, req))
}

func roleAllows(t ToolSpec, role string) bool { return hasString(t.Roles, role) }

// ToolsFor lists the tools the sandbox's role may call.
func (m *WorkstreamMCP) ToolsFor(sb *Sandbox) []ToolSpec {
	_, wsID, role, _ := m.ws.store.ExecutionWorkstreamRole(sb.ID)
	var out []ToolSpec
	if wsID == "" {
		return out
	}
	blueprint := m.ws.HasBlueprint(wsID)
	for _, t := range m.Tools() {
		if !roleAllows(t, role) || (!blueprint && blueprintOnly[t.Name]) {
			continue
		}
		out = append(out, t)
	}
	return out
}

// blueprintOnly tools are not listed for a factory without a blueprint.
var blueprintOnly = map[string]bool{"advance_stage": true, "open_gate": true}

type taskArgs struct {
	ID       string  `json:"id"`
	Title    *string `json:"title"`
	Notes    *string `json:"notes"`
	Status   *string `json:"status"`
	TaskID   string  `json:"task_id"`
	Brief    string  `json:"brief"`
	Worker   string  `json:"worker"`
	Template string  `json:"template"` // pre-factory name of worker, still accepted
	Kind     string  `json:"kind"`
	Summary  string  `json:"summary"`
	Question string  `json:"question"`
	Text     string  `json:"text"`
	To       string  `json:"to"`
	Gate     string  `json:"gate"`
	Outputs  any     `json:"outputs"`

	DependsOn *[]string `json:"depends_on"`
	SortOrder *int      `json:"sort_order"`
	Model     string    `json:"model"`
	Skills    []string  `json:"skills"`
	MCP       []string  `json:"mcp"`
}

func (m *WorkstreamMCP) Call(ctx context.Context, sb *Sandbox, tool string, raw json.RawMessage) (res any, err error) {
	execID, wsID, role, taskID := m.ws.store.ExecutionWorkstreamRole(sb.ID)
	if wsID == "" {
		return nil, errors.New("this sandbox is not part of a workstream")
	}
	var spec *ToolSpec
	for _, t := range m.Tools() {
		if t.Name == tool {
			t := t
			spec = &t
		}
	}
	if spec == nil {
		return nil, fmt.Errorf("unknown tool %q", tool)
	}
	if !roleAllows(*spec, role) {
		return nil, fmt.Errorf("tool %s is not available to a %s", tool, role)
	}
	// Record every authorized call, successful or not, in the activity feed.
	defer func() {
		summary := truncateActivity(string(raw))
		if err != nil {
			summary += " -> error: " + err.Error()
		}
		if _, ierr := m.ws.store.InsertActivity(Activity{WorkstreamID: wsID, ExecutionID: execID, Role: role,
			Kind: ActivityToolCall, Name: tool, Summary: summary, CreatedAt: m.ws.clock.Now()}); ierr == nil {
			m.ws.publish(wsID, WorkstreamChange{Kind: "activity"})
		}
	}()
	var a taskArgs
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, fmt.Errorf("invalid arguments: %w", err)
		}
	}

	switch tool {
	case "create_task":
		if a.Title == nil {
			return nil, errors.New("title is required")
		}
		notes := ""
		if a.Notes != nil {
			notes = *a.Notes
		}
		var deps []string
		if a.DependsOn != nil {
			deps = *a.DependsOn
		}
		return m.ws.CreateTaskWith(wsID, *a.Title, notes, deps)
	case "update_task":
		if a.ID == "" {
			return nil, errors.New("id is required")
		}
		if a.Status != nil {
			if err := m.ws.CheckLeadMayClose(wsID, a.ID, *a.Status); err != nil {
				return nil, err
			}
			if *a.Status == TaskDone && m.ws.HasBlueprint(wsID) {
				if t, _ := m.ws.store.GetTask(wsID, a.ID); t != nil && t.Stage != "" {
					return nil, fmt.Errorf("%s follows the blueprint (stage %s); finish it with advance_stage to end, or cancel it", a.ID, t.Stage)
				}
			}
		}
		return m.ws.UpdateTask(wsID, a.ID, TaskUpdate{Title: a.Title, Notes: a.Notes, Status: a.Status, DependsOn: a.DependsOn, SortOrder: a.SortOrder})
	case "delete_task":
		if a.ID == "" {
			return nil, errors.New("id is required")
		}
		if err := m.ws.DeleteTask(wsID, a.ID); err != nil {
			return nil, err
		}
		return map[string]any{"deleted": a.ID}, nil
	case "read_task":
		if a.ID == "" {
			return nil, errors.New("id is required")
		}
		return m.ws.GetTask(wsID, a.ID)
	case "list_tasks":
		return m.ws.ListTasks(wsID)
	case "ask_user":
		if err := m.ws.AskUser(wsID, execID, a.Question); err != nil {
			return nil, err
		}
		return map[string]any{"status": "waiting_for_user", "note": "Your question was sent to the user. End your turn now; you will be resumed with the answer."}, nil
	case "report_status":
		if err := m.ws.ReportStatus(wsID, execID, taskID, a.Kind, a.Summary); err != nil {
			return nil, err
		}
		return map[string]any{"reported": a.Kind, "task_id": taskID}, nil
	case "message_agent":
		return m.ws.MessageWorker(wsID, a.TaskID, a.Text)
	case "interrupt_agent":
		return m.ws.InterruptWorker(ctx, wsID, a.TaskID)
	case "agent_status":
		return m.ws.AgentStatus(ctx, wsID, a.TaskID)
	case "ask_lead":
		route, err := m.ws.AskLead(wsID, execID, taskID, a.Question)
		if err != nil {
			return nil, err
		}
		if route == "user" {
			return map[string]any{"status": "waiting_for_user", "note": "Your question was sent to the user. End your turn now; you will be resumed with the answer."}, nil
		}
		return map[string]any{"status": "waiting_for_lead", "note": "Your question was sent to the lead. End your turn now; the lead will message you with the answer."}, nil
	case "message_lead":
		if err := m.ws.MessageLead(wsID, execID, taskID, a.Text); err != nil {
			return nil, err
		}
		return map[string]any{"sent": true, "note": "The lead will see it at its next wake-up."}, nil
	case "create_automation":
		var in struct {
			Name              string            `json:"name"`
			TriggerType       string            `json:"trigger_type"`
			CronExpr          string            `json:"cron_expr"`
			TZ                string            `json:"tz"`
			Filter            map[string]string `json:"filter"`
			Target            string            `json:"target"`
			TargetExecutionID string            `json:"target_execution_id"`
			MessageTemplate   string            `json:"message_template"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, fmt.Errorf("invalid arguments: %w", err)
		}
		auto, err := m.ws.CreateAutomation(wsID, AutomationInput{Name: in.Name, TriggerType: in.TriggerType, CronExpr: in.CronExpr,
			TZ: in.TZ, Filter: in.Filter, Target: in.Target, TargetExecutionID: in.TargetExecutionID, MessageTemplate: in.MessageTemplate}, false)
		if err != nil {
			return nil, err
		}
		auto.NewSecret = "" // the signing secret is for the human, not the agent
		res := map[string]any{"automation": auto}
		if auto.TriggerType == TriggerWebhook {
			res["secret_note"] = "A signing secret was generated. The user can read it once from the automations panel or rotate it; deliveries must be HMAC-SHA256 signed with it."
		}
		if !auto.Approved {
			res["note"] = "The automation is waiting for the user's approval and will not fire until approved."
		}
		return res, nil
	case "list_automations":
		return m.ws.store.ListAutomations(wsID)
	case "delete_automation":
		if a.ID == "" {
			return nil, errors.New("id is required")
		}
		if err := m.ws.DeleteAutomation(wsID, a.ID); err != nil {
			return nil, err
		}
		return map[string]any{"deleted": a.ID}, nil
	case "open_pr":
		return m.openPR(ctx, wsID, execID, taskID, raw)
	case "advance_stage":
		if a.TaskID == "" {
			return nil, errors.New("task_id is required")
		}
		return m.ws.AdvanceStage(wsID, execID, a.TaskID, a.To, outputsText(a.Outputs))
	case "open_gate":
		if a.TaskID == "" || a.Gate == "" {
			return nil, errors.New("task_id and gate are required")
		}
		return m.ws.OpenGate(wsID, execID, a.TaskID, a.Gate)
	case "start_worker":
		if a.TaskID == "" {
			return nil, errors.New("task_id is required")
		}
		worker := a.Worker
		if worker == "" {
			worker = a.Template
		}
		worker, brief, err := m.ws.stageWorker(wsID, a.TaskID, worker, a.Brief)
		if err != nil {
			return nil, err
		}
		ex, err := m.ws.StartWorkerWith(wsID, a.TaskID, brief, worker, AgentConfig{Model: a.Model, Skills: a.Skills, MCP: a.MCP})
		if err != nil {
			return nil, err
		}
		res := map[string]any{"execution_id": ex.ID, "task_id": a.TaskID, "template": ex.TemplateID, "state": StateQueued, "config": ex.AgentConfig}
		if t, _ := m.ws.store.GetTask(wsID, a.TaskID); t != nil && t.Worker != "" {
			res["worker"] = t.Worker
		}
		return res, nil
	}
	return nil, fmt.Errorf("unknown tool %q", tool)
}

// openPR opens a PR from the worker's own task branch and stores its URL on the
// task. The branch name is derived from the workstream and the worker's task,
// never taken from the arguments, so a worker cannot open a PR from another
// branch. A task that already has a PR returns it.
func (m *WorkstreamMCP) openPR(ctx context.Context, wsID, execID, ownTask string, raw json.RawMessage) (any, error) {
	var a struct {
		TaskID string `json:"task_id"`
		Title  string `json:"title"`
		Body   string `json:"body"`
	}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, fmt.Errorf("invalid arguments: %w", err)
		}
	}
	if ownTask == "" {
		return nil, errors.New("this worker has no task")
	}
	if a.TaskID != "" && a.TaskID != ownTask {
		return nil, fmt.Errorf("open_pr is only for your own task %s", ownTask)
	}
	if strings.TrimSpace(a.Title) == "" {
		return nil, errors.New("title is required")
	}
	if m.prs == nil {
		return nil, errors.New("GitHub is not configured")
	}
	t, err := m.ws.GetTask(wsID, ownTask)
	if err != nil {
		return nil, err
	}
	if t.PRURL != "" {
		return map[string]any{"task_id": ownTask, "pr_url": t.PRURL, "existing": true}, nil
	}
	ws, err := m.ws.store.GetWorkstream(wsID)
	if err != nil || ws == nil {
		return nil, ErrWorkstreamNotFound
	}
	if strings.TrimSpace(ws.RepoURL) == "" {
		return nil, ErrNoRepo
	}
	repo, err := ParseGitRepo(ws.RepoURL)
	if err != nil {
		return nil, err
	}
	head := TaskBranch(wsID, ownTask)
	// max_open_prs: past the limit the PR opens as a draft and is promoted
	// when one merges.
	st, err := m.ws.store.GetSettings(wsID)
	if err != nil {
		return nil, err
	}
	draft := false
	if st.MaxOpenPRs > 0 {
		if open, err := m.ws.store.OpenPRCount(wsID); err == nil && open >= st.MaxOpenPRs {
			draft = true
		}
	}
	opener := m.prs(ws) // the PR is opened as the workstream's owner
	var prURL string
	if dp, ok := opener.(DraftPROpener); ok && draft {
		prURL, err = dp.OpenPRDraft(ctx, repo, head, a.Title, a.Body, true)
	} else {
		draft = false
		prURL, err = opener.OpenPR(ctx, repo, head, a.Title, a.Body)
	}
	if err != nil {
		return nil, err
	}
	if n := PRNumberFromURL(prURL); n > 0 {
		row := PRState{WorkstreamID: wsID, TaskID: ownTask, Number: n, State: PROpen, Mergeable: "unknown", Checks: "none",
			ReviewState: "none", UpdatedAt: m.ws.clock.Now()}
		if draft {
			row.State, row.Queued = PRDraft, true
		}
		if err := m.ws.store.UpsertPRState(row); err != nil {
			log.Printf("open_pr %s #%d: record row: %v", wsID, n, err)
		}
	}
	if _, err := m.ws.UpdateTask(wsID, ownTask, TaskUpdate{PRURL: &prURL}); err != nil {
		return nil, err
	}
	res := map[string]any{"task_id": ownTask, "pr_url": prURL, "branch": head}
	if draft {
		res["draft"] = true
		res["note"] = "The workstream's open PR limit was reached, so this PR is a draft. It is promoted automatically when another PR merges."
	}
	return res, nil
}

// outputsText accepts advance_stage outputs as text or any JSON value.
func outputsText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	}
	b, _ := json.Marshal(v)
	return string(b)
}
