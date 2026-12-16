package internal

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// WorkstreamChange is what SSE subscribers of a workstream receive: the kind of
// thing that changed ("tasks", "workstream") and its ID. Clients refetch.
type WorkstreamChange struct {
	Kind string `json:"kind"`
	ID   string `json:"id,omitempty"`
}

// WorkstreamManager owns workstreams and their tasks. SQLite is the source of
// truth; every task change is mirrored to tasks/<id>/task.json in the
// workstream's shared folder, which only the orchestrator writes.
type WorkstreamManager struct {
	store      *Store
	dataRoot   string
	workerCap  int
	maxAttempt int
	gitBase    string // orchestrator URL as seen from a sandbox; the git proxy lives under it

	launcher  ExecutionLauncher // nil until SetLauncher: no lead or worker is started
	templates *TemplateRegistry

	mu   sync.Mutex // serializes task writes with their mirror
	subM sync.Mutex
	subs map[string]map[chan WorkstreamChange]struct{}

	// lead wake-ups (workstream_wake.go)
	clock     Clock
	debounce  time.Duration
	resumer   executionResumer
	asker     executionAsker
	wakeMu    sync.Mutex
	scheduled map[string]bool // a wake is waiting out its debounce
	leadBusy  map[string]bool // a resumed lead turn is running
}

func NewWorkstreamManager(store *Store, cfg *Config) *WorkstreamManager {
	wc := cfg.WorkerCap
	if wc <= 0 {
		wc = DefaultWorkerCap
	}
	return &WorkstreamManager{
		store:      store,
		dataRoot:   cfg.DataRoot,
		workerCap:  wc,
		maxAttempt: cfg.MaxAttempts,
		gitBase:    strings.TrimRight(cfg.OrchestratorInternalURL, "/"),
		subs:       map[string]map[chan WorkstreamChange]struct{}{},
		clock:      realClock{},
		debounce:   DefaultWakeDebounce,
		scheduled:  map[string]bool{},
		leadBusy:   map[string]bool{},
	}
}

// ExecutionLauncher queues an execution that belongs to a workstream. The
// link (workstream, role, task) is stored before the execution becomes
// queued, so the executor never sees it unlinked.
type ExecutionLauncher interface {
	SubmitWorkstreamExecution(ex *Execution, wsID, role, taskID string) error
}

// SetLauncher enables starting agents: CreateWorkstream then starts the lead
// and the start_worker tool can start workers.
func (w *WorkstreamManager) SetLauncher(l ExecutionLauncher, templates *TemplateRegistry) {
	w.launcher = l
	w.templates = templates
	if r, ok := l.(executionResumer); ok {
		w.resumer = r
	}
	if a, ok := l.(executionAsker); ok {
		w.asker = a
	}
	if o, ok := l.(*Orchestrator); ok {
		o.SetWorkstreamHooks(w.onExecutionTransition, w.onResumeDone)
	}
}

// SubmitWorkstreamExecution stores ex linked to its workstream, role and
// task, applies the role's continuation cap, and queues it.
func (o *Orchestrator) SubmitWorkstreamExecution(ex *Execution, wsID, role, taskID string) error {
	if err := o.store.CreateExecution(ex); err != nil {
		return err
	}
	if err := o.store.SetExecutionWorkstream(ex.ID, wsID, role, taskID); err != nil {
		return err
	}
	capN := WorkerContinuationCap
	if role == RoleLead {
		capN = LeadContinuationCap
	}
	if err := o.store.SetContinuationCap(ex.ID, capN); err != nil {
		return err
	}
	if err := o.transition(ex, StateQueued, "accepted", nil); err != nil {
		return fmt.Errorf("queue execution: %w", err)
	}
	return nil
}

// SharedDir is the workstream's read-write folder, mounted into its sandboxes
// at /home/agent/shared.
func (w *WorkstreamManager) SharedDir(wsID string) string {
	return filepath.Join(w.dataRoot, "workstreams", wsID)
}

// CreateWorkstream inserts a workstream for the user and creates its shared
// folder, then starts the lead from the lead template with the goal (when a
// launcher is set). A lead that cannot be started undoes the creation.
func (w *WorkstreamManager) CreateWorkstream(userID, title, repoURL, goal string) (*Workstream, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return nil, fmt.Errorf("%w: title is required", ErrInvalidWorkstream)
	}
	t := now()
	ws := &Workstream{
		ID: uuid.New().String(), UserID: userID, Title: title,
		RepoURL: strings.TrimSpace(repoURL), Goal: goal, State: WorkstreamActive, WorkerCap: w.workerCap,
		CreatedAt: t, UpdatedAt: t,
	}
	if err := w.ensureSharedDir(ws.ID); err != nil {
		return nil, err
	}
	if err := w.store.CreateWorkstream(ws); err != nil {
		os.RemoveAll(w.SharedDir(ws.ID))
		return nil, err
	}
	if err := w.startLead(ws); err != nil {
		w.store.DeleteWorkstream(ws.ID)
		os.RemoveAll(w.SharedDir(ws.ID))
		return nil, err
	}
	w.publish(ws.ID, WorkstreamChange{Kind: "workstream", ID: ws.ID})
	return ws, nil
}

// Get returns the workstream if u may access it; otherwise ErrWorkstreamNotFound
// (another user's workstream is indistinguishable from a missing one).
func (w *WorkstreamManager) Get(u *User, id string) (*Workstream, error) {
	ws, err := w.store.GetWorkstream(id)
	if err != nil {
		return nil, err
	}
	if ws == nil || !u.CanAccess(ws.UserID) {
		return nil, ErrWorkstreamNotFound
	}
	return ws, nil
}

// ErrWorkstreamBusy is returned when a workstream still has running agents.
var ErrWorkstreamBusy = errors.New("workstream has running agents")

// Delete removes a workstream the user may access, with its tasks, events and
// shared folder. Executions are kept as history (their chat pages stay
// readable). It refuses while any agent is still running.
func (w *WorkstreamManager) Delete(u *User, id string) error {
	ws, err := w.Get(u, id)
	if err != nil {
		return err
	}
	if w.store.WorkstreamHasLiveAgents(ws.ID) {
		return ErrWorkstreamBusy
	}
	if err := w.store.DeleteWorkstream(ws.ID); err != nil {
		return err
	}
	if err := os.RemoveAll(w.SharedDir(ws.ID)); err != nil {
		log.Printf("workstream %s: remove shared folder: %v", ws.ID, err)
	}
	return nil
}

// List returns the workstreams u may see (never nil).
func (w *WorkstreamManager) List(u *User) ([]*Workstream, error) {
	list, err := w.store.ListWorkstreams(u)
	if list == nil {
		list = []*Workstream{}
	}
	return list, err
}

func validWorkstreamState(s string) bool {
	switch s {
	case WorkstreamActive, WorkstreamPaused, WorkstreamCompleted, WorkstreamArchived:
		return true
	}
	return false
}

func (w *WorkstreamManager) SetState(id, state string) error {
	if !validWorkstreamState(state) {
		return fmt.Errorf("%w: unknown state %q", ErrInvalidWorkstream, state)
	}
	if err := w.store.UpdateWorkstreamState(id, state); err != nil {
		return err
	}
	w.publish(id, WorkstreamChange{Kind: "workstream", ID: id})
	return nil
}

// ---- tasks ----

func validTaskStatus(s string) bool {
	switch s {
	case TaskTodo, TaskInProgress, TaskInReview, TaskDone, TaskCanceled:
		return true
	}
	return false
}

// taskTransitions is the status graph (our choice; factory documents the
// statuses only). done and canceled are final.
var taskTransitions = map[string][]string{
	TaskTodo:       {TaskInProgress, TaskCanceled},
	TaskInProgress: {TaskTodo, TaskInReview, TaskDone, TaskCanceled},
	TaskInReview:   {TaskInProgress, TaskDone, TaskCanceled},
}

func canTransitionTask(from, to string) bool {
	if from == to {
		return true
	}
	for _, s := range taskTransitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

func (w *WorkstreamManager) CreateTask(wsID, title, notes string) (*Task, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return nil, fmt.Errorf("task title is required")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	t, err := w.store.CreateTask(wsID, title, notes)
	if err != nil {
		return nil, err
	}
	w.mirrorTask(t)
	w.publish(wsID, WorkstreamChange{Kind: "tasks", ID: t.ID})
	w.reopen(wsID) // new work: a completed workstream is active again
	return t, nil
}

// TaskUpdate carries the optional fields of UpdateTask; nil means unchanged.
type TaskUpdate struct {
	Title            *string
	Notes            *string
	Status           *string
	OwnerExecutionID *string
	PRURL            *string
}

func (w *WorkstreamManager) UpdateTask(wsID, id string, u TaskUpdate) (*Task, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	t, err := w.store.GetTask(wsID, id)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, ErrTaskNotFound
	}
	if u.Status != nil {
		if !validTaskStatus(*u.Status) {
			return nil, fmt.Errorf("%w: %q", ErrInvalidTaskStatus, *u.Status)
		}
		if !canTransitionTask(t.Status, *u.Status) {
			return nil, fmt.Errorf("%w: %s -> %s", ErrTaskTransition, t.Status, *u.Status)
		}
		t.Status = *u.Status
	}
	if u.Title != nil {
		if strings.TrimSpace(*u.Title) == "" {
			return nil, fmt.Errorf("task title is required")
		}
		t.Title = *u.Title
	}
	if u.Notes != nil {
		t.Notes = *u.Notes
	}
	if u.OwnerExecutionID != nil {
		t.OwnerExecutionID = *u.OwnerExecutionID
	}
	if u.PRURL != nil {
		t.PRURL = *u.PRURL
	}
	if err := w.store.SaveTask(t); err != nil {
		return nil, err
	}
	w.mirrorTask(t)
	w.publish(wsID, WorkstreamChange{Kind: "tasks", ID: t.ID})
	if u.Status != nil {
		w.settleCompletion(wsID)
	}
	return t, nil
}

// CheckLeadMayClose is the lead's guard on update_task: it may not send a task
// to review or mark it done while that task's worker is still running, and may
// not mark it done when the worker ended without reporting done (failed,
// blocked, rejected). The lead can still cancel the task, or take the work
// over and move it to in_review first. A task nobody was assigned to is the
// lead's own work and is not limited. The operator's REST route does not use
// this check.
func (w *WorkstreamManager) CheckLeadMayClose(wsID, taskID, status string) error {
	if status != TaskDone && status != TaskInReview {
		return nil
	}
	t, err := w.store.GetTask(wsID, taskID)
	if err != nil || t == nil || t.OwnerExecutionID == "" {
		return nil
	}
	owner, err := w.store.GetExecution(t.OwnerExecutionID)
	if err != nil || owner == nil {
		return nil
	}
	if !owner.State.IsTerminal() {
		return fmt.Errorf("%s's worker is still running (%s); wait for its report, which wakes you, or cancel the task to stop waiting", taskID, owner.State)
	}
	if status == TaskDone && t.Status != TaskInReview {
		return fmt.Errorf("%s's worker ended (%s) but did not report done, and the task is %s. If the work is not finished, start a new worker; if you finished it yourself, set the status to in_review first, then done", taskID, owner.State, t.Status)
	}
	return nil
}

// settleCompletion marks the workstream completed once its work is over: it
// has tasks, every one is done or canceled, no worker is still running, the
// lead is idle between turns, and the lead has no events left to read. It only
// moves an active workstream (a paused one stays paused). Adding a task or a
// late event reopens it.
func (w *WorkstreamManager) settleCompletion(wsID string) {
	ws, err := w.store.GetWorkstream(wsID)
	if err != nil || ws == nil || ws.State != WorkstreamActive || ws.LeadExecutionID == "" {
		return
	}
	tasks, err := w.store.ListTasks(wsID)
	if err != nil || len(tasks) == 0 {
		return
	}
	for _, t := range tasks {
		if t.Status != TaskDone && t.Status != TaskCanceled {
			return
		}
	}
	lead, err := w.store.GetExecution(ws.LeadExecutionID)
	if err != nil || lead == nil || lead.State != StateCompleted {
		return
	}
	if pending, _ := w.store.UndeliveredEvents(wsID); len(pending) > 0 {
		return
	}
	if w.store.WorkstreamHasLiveWorkers(wsID) {
		return
	}
	if err := w.SetState(wsID, WorkstreamCompleted); err != nil {
		log.Printf("workstream %s: mark completed: %v", wsID, err)
	}
}

// reopen puts a completed workstream back to active (new work arrived).
func (w *WorkstreamManager) reopen(wsID string) {
	ws, err := w.store.GetWorkstream(wsID)
	if err != nil || ws == nil || ws.State != WorkstreamCompleted {
		return
	}
	if err := w.SetState(wsID, WorkstreamActive); err != nil {
		log.Printf("workstream %s: reopen: %v", wsID, err)
	}
}

func (w *WorkstreamManager) DeleteTask(wsID, id string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	ok, err := w.store.DeleteTask(wsID, id)
	if err != nil {
		return err
	}
	if !ok {
		return ErrTaskNotFound
	}
	if err := os.RemoveAll(w.taskDir(wsID, id)); err != nil {
		log.Printf("workstream %s: remove mirror of %s: %v", wsID, id, err)
	}
	w.publish(wsID, WorkstreamChange{Kind: "tasks", ID: id})
	w.settleCompletion(wsID)
	return nil
}

func (w *WorkstreamManager) GetTask(wsID, id string) (*Task, error) {
	t, err := w.store.GetTask(wsID, id)
	if err == nil && t == nil {
		err = ErrTaskNotFound
	}
	return t, err
}

func (w *WorkstreamManager) ListTasks(wsID string) ([]*Task, error) {
	return w.store.ListTasks(wsID)
}

// ---- mirror ----

func (w *WorkstreamManager) taskDir(wsID, taskID string) string {
	return filepath.Join(w.SharedDir(wsID), "tasks", taskID)
}

// ensureSharedDir creates the folder agents mount. It is world-writable
// because the sandbox user differs from the orchestrator's; tasks/ stays
// 0755 so only the orchestrator can change the mirror.
func (w *WorkstreamManager) ensureSharedDir(wsID string) error {
	dir := w.SharedDir(wsID)
	if err := os.MkdirAll(filepath.Join(dir, "tasks"), 0755); err != nil {
		return fmt.Errorf("create shared dir: %w", err)
	}
	if err := os.Chmod(dir, 0777); err != nil {
		return fmt.Errorf("chmod shared dir: %w", err)
	}
	return nil
}

// mirrorTask rewrites tasks/<id>/task.json atomically. A failure is logged,
// not returned: SQLite already holds the truth and RebuildMirrors repairs drift.
func (w *WorkstreamManager) mirrorTask(t *Task) {
	if err := w.writeTaskFile(t); err != nil {
		log.Printf("workstream %s: mirror %s: %v", t.WorkstreamID, t.ID, err)
	}
}

func (w *WorkstreamManager) writeTaskFile(t *Task) error {
	dir := w.taskDir(t.WorkstreamID, t.ID)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".task-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, "task.json"))
}

// RebuildMirrors rewrites every task file from the database and removes
// task folders that no longer have a row. Run at startup.
func (w *WorkstreamManager) RebuildMirrors() error {
	list, err := w.store.ListWorkstreams(nil)
	if err != nil {
		return err
	}
	for _, ws := range list {
		if err := w.RebuildMirror(ws.ID); err != nil {
			log.Printf("workstream %s: rebuild mirror: %v", ws.ID, err)
		}
	}
	return nil
}

func (w *WorkstreamManager) RebuildMirror(wsID string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.ensureSharedDir(wsID); err != nil {
		return err
	}
	tasks, err := w.store.ListTasks(wsID)
	if err != nil {
		return err
	}
	want := map[string]bool{}
	for _, t := range tasks {
		want[t.ID] = true
		if err := w.writeTaskFile(t); err != nil {
			return fmt.Errorf("%s: %w", t.ID, err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(w.SharedDir(wsID), "tasks"))
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "TASK-") && !want[e.Name()] {
			os.RemoveAll(filepath.Join(w.SharedDir(wsID), "tasks", e.Name()))
		}
	}
	return nil
}

// ---- change feed (SSE) ----

func (w *WorkstreamManager) Subscribe(wsID string) chan WorkstreamChange {
	ch := make(chan WorkstreamChange, 16)
	w.subM.Lock()
	if w.subs[wsID] == nil {
		w.subs[wsID] = map[chan WorkstreamChange]struct{}{}
	}
	w.subs[wsID][ch] = struct{}{}
	w.subM.Unlock()
	return ch
}

func (w *WorkstreamManager) Unsubscribe(wsID string, ch chan WorkstreamChange) {
	w.subM.Lock()
	delete(w.subs[wsID], ch)
	if len(w.subs[wsID]) == 0 {
		delete(w.subs, wsID)
	}
	w.subM.Unlock()
}

func (w *WorkstreamManager) publish(wsID string, c WorkstreamChange) {
	w.subM.Lock()
	defer w.subM.Unlock()
	for ch := range w.subs[wsID] {
		select {
		case ch <- c:
		default: // slow client; it refetches on its next event
		}
	}
}

// ---- starting agents ----

// ErrNoLauncher is returned when agents are started on a manager that was not
// given a launcher.
var ErrNoLauncher = errors.New("workstream agents are not enabled")

func (w *WorkstreamManager) newExecution(ws *Workstream, templateID, prompt string) (*Execution, error) {
	params, err := json.Marshal(map[string]string{"prompt": prompt})
	if err != nil {
		return nil, err
	}
	t := now()
	return &Execution{
		ID: uuid.New().String(), UserID: ws.UserID, EventID: uuid.New().String(),
		TriggerType: "workstream", TriggerSource: "workstream:" + ws.ID,
		TemplateID: templateID, State: StateReceived, Attempt: 1, MaxAttempts: w.maxAttempt,
		Params: params, CreatedAt: t, UpdatedAt: t,
	}, nil
}

func (w *WorkstreamManager) template(id string) error {
	if w.templates == nil || w.templates.Get(id) == nil {
		return fmt.Errorf("%w: template %q not found", ErrInvalidWorkstream, id)
	}
	return nil
}

// startLead queues the lead execution from the lead template with the goal.
// Without a launcher it does nothing (workstream data model only).
func (w *WorkstreamManager) startLead(ws *Workstream) error {
	if w.launcher == nil {
		return nil
	}
	if err := w.template(RoleLead); err != nil {
		return err
	}
	ex, err := w.newExecution(ws, RoleLead, leadPrompt(ws))
	if err != nil {
		return err
	}
	if err := w.launcher.SubmitWorkstreamExecution(ex, ws.ID, RoleLead, ""); err != nil {
		return fmt.Errorf("start lead: %w", err)
	}
	if err := w.store.SetWorkstreamLead(ws.ID, ex.ID, ""); err != nil {
		return err
	}
	ws.LeadExecutionID = ex.ID
	return nil
}

func leadPrompt(ws *Workstream) string {
	goal := strings.TrimSpace(ws.Goal)
	if goal == "" {
		goal = ws.Title
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Workstream: %s\n\nGoal:\n%s\n", ws.Title, goal)
	if ws.RepoURL != "" {
		fmt.Fprintf(&b, "\nRepository: %s\n", ws.RepoURL)
	}
	b.WriteString("\nSplit the goal into tasks with create_task, then start a worker for each task with start_worker. Then end your turn.")
	return b.String()
}

// gitInstructions tells a worker how to reach the repo: only through the git
// proxy, pushing only its own branch.
func (w *WorkstreamManager) gitInstructions(ws *Workstream, t *Task) string {
	repo, err := ParseGitRepo(ws.RepoURL)
	if err != nil || w.gitBase == "" {
		return ""
	}
	return fmt.Sprintf("\n\nGit: clone %s/git-proxy/%s/%s/%s (no credentials needed), work on a branch named %s, push it with `git push origin %s`, then call open_pr. Pushes to any other branch are refused.",
		w.gitBase, ws.ID, repo.Owner, repo.Name, TaskBranch(ws.ID, t.ID), TaskBranch(ws.ID, t.ID))
}

func workerPrompt(ws *Workstream, t *Task, brief string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are the worker for %s: %s\n\nBrief from the lead:\n%s\n", t.ID, t.Title, strings.TrimSpace(brief))
	if t.Notes != "" {
		fmt.Fprintf(&b, "\nTask notes:\n%s\n", t.Notes)
	}
	if ws.RepoURL != "" {
		fmt.Fprintf(&b, "\nRepository: %s\n", ws.RepoURL)
	}
	fmt.Fprintf(&b, "\nThe shared folder is /home/agent/shared; your task file is tasks/%s/task.json (read only).", t.ID)
	return b.String()
}

// StartWorker creates a worker execution for a task, queues it and returns at
// once. The executor starts it when the workstream has a free worker slot (the
// cap is enforced there, so a fifth worker simply stays queued). The task
// moves to in_progress and records the execution as its owner.
func (w *WorkstreamManager) StartWorker(wsID, taskID, brief, templateID string) (*Execution, error) {
	if w.launcher == nil {
		return nil, ErrNoLauncher
	}
	if strings.TrimSpace(brief) == "" {
		return nil, fmt.Errorf("brief is required")
	}
	if templateID == "" {
		templateID = RoleWorker
	}
	tmpl := w.templates.Get(templateID)
	if tmpl == nil {
		return nil, fmt.Errorf("template %q not found", templateID)
	}
	if !hasString(tmpl.CredentialRequirements, "orchestrator") {
		return nil, fmt.Errorf("template %q cannot run in a workstream", templateID)
	}
	ws, err := w.store.GetWorkstream(wsID)
	if err != nil {
		return nil, err
	}
	if ws == nil {
		return nil, ErrWorkstreamNotFound
	}
	if ws.State != WorkstreamActive {
		return nil, fmt.Errorf("workstream is %s", ws.State)
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	t, err := w.store.GetTask(wsID, taskID)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, ErrTaskNotFound
	}
	if t.Status != TaskTodo {
		return nil, fmt.Errorf("%s is %s; only a todo task can get a worker", t.ID, t.Status)
	}
	ex, err := w.newExecution(ws, templateID, workerPrompt(ws, t, brief)+w.gitInstructions(ws, t))
	if err != nil {
		return nil, err
	}
	if err := w.launcher.SubmitWorkstreamExecution(ex, wsID, RoleWorker, t.ID); err != nil {
		return nil, fmt.Errorf("start worker: %w", err)
	}
	t.Status, t.OwnerExecutionID = TaskInProgress, ex.ID
	if err := w.store.SaveTask(t); err != nil {
		return nil, err
	}
	w.mirrorTask(t)
	w.publish(wsID, WorkstreamChange{Kind: "tasks", ID: t.ID})
	w.publish(wsID, WorkstreamChange{Kind: "agents", ID: ex.ID})
	return ex, nil
}

func hasString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
