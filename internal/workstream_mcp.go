package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// WorkstreamMCP is the built-in `orchestrator` MCP service: the tools a lead
// uses to plan and start workers, and the read tools workers share. The role
// comes from the execution running in the calling sandbox, never from the
// request.
type WorkstreamMCP struct {
	ws  *WorkstreamManager
	prs PROpener // nil: open_pr reports that GitHub is not configured
}

// SetPROpener enables the open_pr tool.
func (m *WorkstreamMCP) SetPROpener(p PROpener) { m.prs = p }

func NewWorkstreamMCP(ws *WorkstreamManager) *WorkstreamMCP { return &WorkstreamMCP{ws: ws} }

var (
	leadOnly   = []string{RoleLead}
	leadWorker = []string{RoleLead, RoleWorker}
	workerOnly = []string{RoleWorker}
)

func (m *WorkstreamMCP) Tools() []ToolSpec {
	return []ToolSpec{
		{"create_task", "Create a task in this workstream. Returns the task with its TASK-n id.",
			schema(`{"title":{"type":"string"},"notes":{"type":"string"}}`, "title"), leadOnly},
		{"update_task", "Change a task's status (todo, in_progress, in_review, done, canceled), title or notes. A task with a worker can only be marked done after that worker reports done; you cannot close it while the worker is still running.",
			schema(`{"id":{"type":"string"},"status":{"type":"string"},"title":{"type":"string"},"notes":{"type":"string"}}`, "id"), leadOnly},
		{"delete_task", "Delete a task.", schema(`{"id":{"type":"string"}}`, "id"), leadOnly},
		{"read_task", "Read one task.", schema(`{"id":{"type":"string"}}`, "id"), leadWorker},
		{"list_tasks", "List all tasks in this workstream.", schema(`{}`), leadWorker},
		{"start_worker", "Start a worker agent for a todo task. Returns at once; the worker runs in parallel (at most the workstream's worker cap run at a time, the rest wait queued). End your turn after starting workers.",
			schema(`{"task_id":{"type":"string"},"brief":{"type":"string","description":"What the worker must do; workers do not see your conversation"},"template":{"type":"string"}}`, "task_id", "brief"), leadOnly},
		{"ask_user", "Ask the user a question and wait for the answer. Use it when you need a decision or information only the user has. Returns at once; end your turn right after calling it. You are resumed with the answer.",
			schema(`{"question":{"type":"string"}}`, "question"), leadWorker},
		{"report_status", "Tell the lead how your task is going: kind is progress, blocked or done. Report done once, when the work is finished and any PR is open; then end your turn.",
			schema(`{"kind":{"type":"string","enum":["progress","blocked","done"]},"summary":{"type":"string"}}`, "kind", "summary"), workerOnly},
		{"open_pr", "Open a pull request for your task from the branch you pushed through the git proxy (ws-<workstream id>/<task id>). The orchestrator holds the GitHub token. Returns the PR url and stores it on the task.",
			schema(`{"task_id":{"type":"string","description":"Your task id; defaults to your own task"},"title":{"type":"string"},"body":{"type":"string"}}`, "title"), workerOnly},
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
	for _, t := range m.Tools() {
		if roleAllows(t, role) {
			out = append(out, t)
		}
	}
	return out
}

type taskArgs struct {
	ID       string  `json:"id"`
	Title    *string `json:"title"`
	Notes    *string `json:"notes"`
	Status   *string `json:"status"`
	TaskID   string  `json:"task_id"`
	Brief    string  `json:"brief"`
	Template string  `json:"template"`
	Kind     string  `json:"kind"`
	Summary  string  `json:"summary"`
	Question string  `json:"question"`
}

func (m *WorkstreamMCP) Call(ctx context.Context, sb *Sandbox, tool string, raw json.RawMessage) (any, error) {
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
		return m.ws.CreateTask(wsID, *a.Title, notes)
	case "update_task":
		if a.ID == "" {
			return nil, errors.New("id is required")
		}
		if a.Status != nil {
			if err := m.ws.CheckLeadMayClose(wsID, a.ID, *a.Status); err != nil {
				return nil, err
			}
		}
		return m.ws.UpdateTask(wsID, a.ID, TaskUpdate{Title: a.Title, Notes: a.Notes, Status: a.Status})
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
	case "open_pr":
		return m.openPR(ctx, wsID, execID, taskID, raw)
	case "start_worker":
		if a.TaskID == "" {
			return nil, errors.New("task_id is required")
		}
		ex, err := m.ws.StartWorker(wsID, a.TaskID, a.Brief, a.Template)
		if err != nil {
			return nil, err
		}
		return map[string]any{"execution_id": ex.ID, "task_id": a.TaskID, "template": ex.TemplateID, "state": StateQueued}, nil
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
	repo, err := ParseGitRepo(ws.RepoURL)
	if err != nil {
		return nil, err
	}
	head := TaskBranch(wsID, ownTask)
	prURL, err := m.prs.OpenPR(ctx, repo, head, a.Title, a.Body)
	if err != nil {
		return nil, err
	}
	if _, err := m.ws.UpdateTask(wsID, ownTask, TaskUpdate{PRURL: &prURL}); err != nil {
		return nil, err
	}
	return map[string]any{"task_id": ownTask, "pr_url": prURL, "branch": head}, nil
}
