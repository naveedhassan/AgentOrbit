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

	"agentorbit/internal/connectors"
	"agentorbit/internal/factory"
)

// WorkstreamChange is what SSE subscribers of a workstream receive: the kind of
// thing that changed ("tasks", "workstream") and its ID. Clients refetch.
type WorkstreamChange struct {
	Kind string `json:"kind"`
	ID   string `json:"id,omitempty"`
	// Text is the full text so far of the lead's open message (kind "draft");
	// empty clears it. Drafts are not sequenced or replayed: each one stands alone.
	Text string `json:"text,omitempty"`
	Seq  int64  `json:"-"` // per-workstream sequence, set by publish; the SSE event id (0 for a draft)
}

// changeRingSize bounds the per-workstream replay buffer for Last-Event-ID.
const changeRingSize = 64

// WorkstreamManager owns workstreams and their tasks. SQLite is the source of
// truth; every task change is mirrored to tasks/<id>/task.json in the
// workstream's shared folder, which only the orchestrator writes.
type WorkstreamManager struct {
	store      *Store
	dataRoot   string
	workerCap  int
	maxAttempt int
	gitBase    string // orchestrator URL as seen from a sandbox; the git proxy lives under it
	// removeWorkspace deletes an execution's working tree (the runtime's,
	// set with the launcher; DataRoot/workspaces/<exec> without one).
	removeWorkspace func(key string) error
	// releaseIdle removes an execution's kept idle container (it still
	// mounts the working tree).
	releaseIdle func(execID string)

	launcher  ExecutionLauncher // nil until SetLauncher: no lead or worker is started
	templates *TemplateRegistry
	factories *factory.Registry // nil: workstreams run the legacy lead/worker templates
	// connResolver says which connection an agent's MCP servers resolve to
	// (the Agents dock); nil without a connectors catalog.
	connResolver connectors.Resolver

	mu     sync.Mutex // serializes task writes with their mirror
	fileMu sync.Mutex // serializes shared-folder writes
	subM   sync.Mutex
	subs   map[string]map[chan WorkstreamChange]struct{}
	ring   map[string][]WorkstreamChange // recent changes per workstream, oldest first
	seq    map[string]int64

	// lead wake-ups (workstream_wake.go)
	clock     Clock
	debounce  time.Duration
	resumer   executionResumer
	asker     executionAsker
	answerer  executionAnswerer
	ctl       executionController
	wakeMu    sync.Mutex
	scheduled map[string]bool // a wake is waiting out its debounce
	leadBusy  map[string]bool // a resumed lead turn is running
	wakeFails map[string]int  // consecutive failed lead resumes, for the retry limit

	notifyChannels map[string]NotifyChannel // outbound adapters by name (workstream_notify.go)
	notifyWG       sync.WaitGroup
}

func NewWorkstreamManager(store *Store, cfg *Config) *WorkstreamManager {
	wc := cfg.WorkerCap
	if wc <= 0 {
		wc = DefaultWorkerCap
	}
	notifyAllowPrivate.Store(cfg.NotifyAllowPrivateWebhooks)
	return &WorkstreamManager{
		store:      store,
		dataRoot:   cfg.DataRoot,
		workerCap:  wc,
		maxAttempt: cfg.MaxAttempts,
		gitBase:    strings.TrimRight(cfg.OrchestratorInternalURL, "/"),
		subs:       map[string]map[chan WorkstreamChange]struct{}{},
		ring:       map[string][]WorkstreamChange{},
		seq:        map[string]int64{},
		clock:      realClock{},
		debounce:   DefaultWakeDebounce,
		scheduled:  map[string]bool{},
		leadBusy:   map[string]bool{},
		wakeFails:  map[string]int{},

		notifyChannels: defaultNotifyChannels(),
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
	if a, ok := l.(executionAnswerer); ok {
		w.answerer = a
	}
	if c, ok := l.(executionController); ok {
		w.ctl = c
	}
	if o, ok := l.(*Orchestrator); ok {
		o.SetWorkstreamHooks(w.onExecutionTransition, w.onResumeDone)
		o.onResumeFailed = w.onResumeFailed
		o.SetWIPHook(w.onWIP)
		w.removeWorkspace = o.manager.RemoveWorkspace
		w.releaseIdle = o.releaseIdle
		o.narrator = w.leadNarrator
		o.onGateAnswer = w.onGateAnswer
		o.resumeNote = func(execID string) string {
			if role, wsID := w.store.ExecutionRoleWorkstream(execID); role == RoleLead && wsID != "" {
				return w.prStateNote(wsID)
			}
			return ""
		}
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
	if ex.AgentConfig != nil {
		if err := o.store.SetExecutionAgentConfig(ex.ID, *ex.AgentConfig); err != nil {
			return err
		}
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
	return w.CreateWorkstreamWith(userID, title, repoURL, goal, nil)
}

// CreateWorkstreamWith is CreateWorkstream plus initial settings (the
// wizard's autonomy, say). When factories are enabled the workstream is
// pinned to the default factory's published version; its x-agentorbit
// settings are not applied (CreateWorkstreamFrom callers pass them).
func (w *WorkstreamManager) CreateWorkstreamWith(userID, title, repoURL, goal string, settings map[string]any) (*Workstream, error) {
	versionID := ""
	if w.factories != nil {
		c, err := w.factories.Published(DefaultFactory)
		if err != nil {
			return nil, fmt.Errorf("%w: default factory %s: %v", ErrInvalidWorkstream, DefaultFactory, err)
		}
		versionID = c.Version.ID
	}
	return w.CreateWorkstreamFrom(userID, title, repoURL, goal, versionID, settings)
}

// CreateWorkstreamFrom creates a workstream pinned to a factory version
// ("" runs the legacy lead/worker templates). The settings go through the
// settings validator before anything is created and are stored before the
// lead starts, so the lead's first prompt sees the chosen autonomy.
func (w *WorkstreamManager) CreateWorkstreamFrom(userID, title, repoURL, goal, factoryVersionID string, settings map[string]any) (*Workstream, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return nil, fmt.Errorf("%w: title is required", ErrInvalidWorkstream)
	}
	if len(settings) > 0 {
		if _, err := settingsFromMap(settings); err != nil {
			return nil, err
		}
	}
	t := now()
	ws := &Workstream{
		ID: uuid.New().String(), UserID: userID, Title: title,
		RepoURL: strings.TrimSpace(repoURL), Goal: goal, State: WorkstreamActive, WorkerCap: w.workerCap,
		FactoryVersionID: factoryVersionID, CreatedAt: t, UpdatedAt: t,
	}
	if factoryVersionID != "" {
		if _, err := w.compiledFor(ws); err != nil {
			return nil, fmt.Errorf("%w: factory version: %v", ErrInvalidWorkstream, err)
		}
	}
	if err := w.ensureSharedDir(ws.ID); err != nil {
		return nil, err
	}
	if err := w.store.CreateWorkstream(ws); err != nil {
		os.RemoveAll(w.SharedDir(ws.ID))
		return nil, err
	}
	if len(settings) > 0 {
		if err := w.store.PatchSettings(ws.ID, settings); err != nil {
			w.store.DeleteWorkstream(ws.ID)
			os.RemoveAll(w.SharedDir(ws.ID))
			return nil, err
		}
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
	execIDs, err := w.store.WorkstreamExecutionIDs(ws.ID)
	if err != nil {
		return err
	}
	// Workspace keys (a task's key is shared by its workers) and the
	// releases are read before the rows go.
	keys := map[string]bool{}
	for _, id := range execIDs {
		keys[w.store.WorkspaceKey(id)] = true
		if w.releaseIdle != nil {
			w.releaseIdle(id)
		}
	}
	if err := w.store.DeleteWorkstream(ws.ID); err != nil {
		return err
	}
	for _, key := range sortedKeys(keys) {
		var err error
		if w.removeWorkspace != nil {
			err = w.removeWorkspace(key)
		} else {
			err = removeLocalWorkspace(w.dataRoot, key)
		}
		if err != nil {
			log.Printf("workstream %s: remove workspace %s: %v", ws.ID, key, err)
		}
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
	case WorkstreamActive, WorkstreamPaused, WorkstreamCompleted, WorkstreamArchived, WorkstreamFailed:
		return true
	}
	return false
}

func (w *WorkstreamManager) SetState(id, state string) error {
	if !validWorkstreamState(state) {
		return fmt.Errorf("%w: unknown state %q", ErrInvalidWorkstream, state)
	}
	prev, _ := w.store.GetWorkstream(id)
	if err := w.store.UpdateWorkstreamState(id, state); err != nil {
		return err
	}
	w.publish(id, WorkstreamChange{Kind: "workstream", ID: id})
	// Pausing parks the lead (wake() skips paused workstreams); resuming
	// re-runs scheduleWake so events queued meanwhile are delivered.
	if prev != nil && prev.State == WorkstreamPaused && state == WorkstreamActive {
		w.scheduleWake(id)
	}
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
	return w.CreateTaskWith(wsID, title, notes, nil)
}

// CreateTaskWith creates a task that depends on the given task ids.
func (w *WorkstreamManager) CreateTaskWith(wsID, title, notes string, dependsOn []string) (*Task, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return nil, fmt.Errorf("task title is required")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	deps := dedupe(dependsOn)
	if err := w.checkDeps(wsID, "", deps); err != nil {
		return nil, err
	}
	t, err := w.store.CreateTask(wsID, title, notes)
	if err != nil {
		return nil, err
	}
	w.initialStage(t)
	if len(deps) > 0 || t.Stage != "" {
		if len(deps) > 0 {
			t.DependsOn = deps
		}
		if err := w.store.SaveTask(t); err != nil {
			return nil, err
		}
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
	DependsOn        *[]string
	SortOrder        *int
}

// ErrTaskDependency means a dependency list is invalid or a dependency is not done.
var ErrTaskDependency = errors.New("task dependency")

// checkDeps validates a dependency list for task id (empty for a new task):
// every dependency exists in the workstream, none is the task itself, and the
// list creates no cycle.
func (w *WorkstreamManager) checkDeps(wsID, id string, deps []string) error {
	if len(deps) == 0 {
		return nil
	}
	tasks, err := w.store.ListTasks(wsID)
	if err != nil {
		return err
	}
	byID := map[string]*Task{}
	for _, t := range tasks {
		byID[t.ID] = t
	}
	for _, d := range deps {
		if d == id {
			return fmt.Errorf("%w: %s cannot depend on itself", ErrTaskDependency, id)
		}
		if byID[d] == nil {
			return fmt.Errorf("%w: %s does not exist", ErrTaskDependency, d)
		}
	}
	if id == "" {
		return nil
	}
	// A cycle exists when id is reachable from one of its new dependencies.
	seen := map[string]bool{}
	var reach func(string) bool
	reach = func(n string) bool {
		if n == id {
			return true
		}
		if seen[n] {
			return false
		}
		seen[n] = true
		if t := byID[n]; t != nil {
			for _, d := range t.DependsOn {
				if reach(d) {
					return true
				}
			}
		}
		return false
	}
	for _, d := range deps {
		if reach(d) {
			return fmt.Errorf("%w: depending on %s would make a cycle", ErrTaskDependency, d)
		}
	}
	return nil
}

// unmetDeps lists the task's dependencies that are not done.
func unmetDeps(t *Task, tasks []*Task) []string {
	status := map[string]string{}
	for _, x := range tasks {
		status[x.ID] = x.Status
	}
	var out []string
	for _, d := range t.DependsOn {
		if status[d] != TaskDone {
			out = append(out, fmt.Sprintf("%s (%s)", d, firstNonEmpty(status[d], "missing")))
		}
	}
	return out
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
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
	if u.DependsOn != nil {
		deps := dedupe(*u.DependsOn)
		if err := w.checkDeps(wsID, id, deps); err != nil {
			return nil, err
		}
		t.DependsOn = deps
		if t.DependsOn == nil {
			t.DependsOn = []string{}
		}
	}
	if u.SortOrder != nil {
		t.SortOrder = *u.SortOrder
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
// to review or mark it done while that task's worker is still running (unless
// the worker's current turn already reported done: it is only winding down,
// and the report that woke the lead is its last word), and may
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
	if !owner.State.IsTerminal() && !w.reportedDoneThisTurn(wsID, t, owner) {
		return fmt.Errorf("%s's worker is still running (%s); wait for its report, which wakes you, or cancel the task to stop waiting", taskID, owner.State)
	}
	if status == TaskDone && t.Status != TaskInReview {
		return fmt.Errorf("%s's worker ended (%s) but did not report done, and the task is %s. If the work is not finished, start a new worker; if you finished it yourself, set the status to in_review first, then done", taskID, owner.State, t.Status)
	}
	return nil
}

// reportedDoneThisTurn reports whether owner, still running, reported done on
// t in its current turn: the report moved t to in_review and woke the lead,
// and the worker is only ending (endWorkerAfterDone). Its wind-down must not
// make the lead's close fail, since nothing wakes the lead again when it ends.
// A done report from an earlier turn does not count: a resumed worker is
// working again.
func (w *WorkstreamManager) reportedDoneThisTurn(wsID string, t *Task, owner *Execution) bool {
	if t.Status != TaskInReview || owner.StartedAt == nil {
		return false
	}
	return w.store.HasEventFromSince(wsID, EventDone, owner.ID, *owner.StartedAt)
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
	if t != nil && t.Stage != "" {
		_, g := w.blueprint(wsID)
		t.OpenGates = openGates(g, t)
	}
	return t, err
}

func (w *WorkstreamManager) ListTasks(wsID string) ([]*Task, error) {
	tasks, err := w.store.ListTasks(wsID)
	var g *factory.StageGraph
	for _, t := range tasks {
		if t.Stage == "" {
			continue
		}
		if g == nil {
			if _, g = w.blueprint(wsID); g == nil {
				break
			}
		}
		t.OpenGates = openGates(g, t)
	}
	return tasks, err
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

// ChangesSince returns the buffered changes with Seq > last, and false when
// the buffer no longer reaches back to last+1 (the client must refetch).
func (w *WorkstreamManager) ChangesSince(wsID string, last int64) ([]WorkstreamChange, bool) {
	w.subM.Lock()
	defer w.subM.Unlock()
	var out []WorkstreamChange
	for _, c := range w.ring[wsID] {
		if c.Seq > last {
			out = append(out, c)
		}
	}
	if last == w.seq[wsID] {
		return nil, true
	}
	if last > w.seq[wsID] { // ids restarted (server restart)
		return nil, false
	}
	return out, len(out) > 0 && out[0].Seq == last+1
}

func (w *WorkstreamManager) publish(wsID string, c WorkstreamChange) {
	w.subM.Lock()
	defer w.subM.Unlock()
	w.seq[wsID]++
	c.Seq = w.seq[wsID]
	r := append(w.ring[wsID], c)
	if len(r) > changeRingSize {
		r = append([]WorkstreamChange(nil), r[len(r)-changeRingSize:]...)
	}
	w.ring[wsID] = r
	for ch := range w.subs[wsID] {
		select {
		case ch <- c:
		default: // slow client; it refetches on its next event
		}
	}
}

// publishDraft sends the lead's half-written message to open chats. It has no
// sequence number and is not kept for replay: a reconnecting client refetches
// the feed, and the next draft carries the whole text again.
func (w *WorkstreamManager) publishDraft(wsID, partID, text string) {
	c := WorkstreamChange{Kind: "draft", ID: partID, Text: text}
	w.subM.Lock()
	defer w.subM.Unlock()
	for ch := range w.subs[wsID] {
		select {
		case ch <- c:
		default: // a slow client gets the next, longer draft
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

// startLead queues the lead execution with the goal: from the pinned
// factory's foreman, or the legacy lead template for an unpinned workstream.
// Without a launcher it does nothing (workstream data model only).
func (w *WorkstreamManager) startLead(ws *Workstream) error {
	if w.launcher == nil {
		return nil
	}
	templateID := RoleLead
	var c *factory.Compiled
	if ws.FactoryVersionID != "" {
		var err error
		if c, err = w.compiledFor(ws); err != nil {
			return err
		}
		templateID = c.TemplateID(c.Foreman)
	}
	if err := w.template(templateID); err != nil {
		return err
	}
	autonomy := AutonomyLow
	if st, err := w.store.GetSettings(ws.ID); err == nil {
		autonomy = st.Autonomy
	}
	var g *factory.StageGraph
	if c != nil {
		g = c.Graph()
	}
	ex, err := w.newExecution(ws, templateID, leadPrompt(ws, autonomy)+workerMenu(c)+blueprintGuide(g))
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

func leadPrompt(ws *Workstream, autonomy string) string {
	goal := strings.TrimSpace(ws.Goal)
	if goal == "" {
		goal = ws.Title
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Workstream: %s\n\nGoal:\n%s\n", ws.Title, goal)
	if ws.RepoURL != "" {
		fmt.Fprintf(&b, "\nRepository: %s\n", ws.RepoURL)
	}
	b.WriteString("\n" + autonomyGuidance(autonomy) + "\n")
	b.WriteString("\nSplit the goal into tasks with create_task, then start a worker for each task with start_worker. Then end your turn.")
	return b.String()
}

// workerMenu lists the workers the lead can start when the factory has more
// than one (with a single worker, start_worker's default is enough).
func workerMenu(c *factory.Compiled) string {
	if c == nil {
		return ""
	}
	ws := c.SpawnableWorkers()
	if len(ws) < 2 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\nWorkers you can start (pass worker to start_worker; default " + c.DefaultWorker() + "):")
	for _, cw := range ws {
		fmt.Fprintf(&b, "\n- %s", cw.Worker)
		if d := strings.TrimSpace(cw.Description); d != "" {
			fmt.Fprintf(&b, ": %s", d)
		}
	}
	return b.String()
}

// gitInstructions tells a worker how to reach the repo: only through the git
// proxy, pushing only its own branch.
func (w *WorkstreamManager) gitInstructions(ws *Workstream, t *Task) string {
	repo, err := ParseGitRepo(ws.RepoURL)
	if err != nil || w.gitBase == "" {
		return ""
	}
	branch := TaskBranch(ws.ID, t.ID)
	return fmt.Sprintf("\n\nGit: your repo is already cloned at %s/%s on branch %s (remote origin is %s/git-proxy/%s/%s/%s; no credentials needed). Commit your work and push it with `git push origin %s`, then call open_pr. Pushes to any other branch are refused. %s survives a restart of your sandbox; if you end without pushing, your uncommitted work is pushed to %s-wip for the lead.",
		WorkspaceMount, repo.Name, branch, w.gitBase, ws.ID, repo.Owner, repo.Name, branch, WorkspaceMount, branch)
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
	fmt.Fprintf(&b, "\n\n%s is %s's working directory, shared by every worker of this task: files an earlier worker or stage of %s left there are still there, and what you leave there reaches the next one.", WorkspaceMount, t.ID, t.ID)
	if ws.RepoURL == "" {
		b.WriteString(" Put anything the lead or other tasks need in /home/agent/shared.")
	}
	return b.String()
}

// StartWorker creates a worker execution for a task, queues it and returns at
// once. The executor starts it when the workstream has a free worker slot (the
// cap is enforced there, so a fifth worker simply stays queued). The task
// moves to in_progress and records the execution as its owner.
func (w *WorkstreamManager) StartWorker(wsID, taskID, brief, worker string) (*Execution, error) {
	return w.StartWorkerWith(wsID, taskID, brief, worker, AgentConfig{})
}

// StartWorkerWith is StartWorker with a model, skills and MCP override. Every
// requested value must be on the workstream's allow-list (settings
// agent_allow); the default empty list allows none.
//
// worker names a worker of the workstream's pinned factory version (default:
// its first spawnable non-foreman worker). An unpinned workstream takes a
// template id instead (default "worker"), as before factories.
func (w *WorkstreamManager) StartWorkerWith(wsID, taskID, brief, worker string, cfg AgentConfig) (*Execution, error) {
	return w.startWorker(wsID, taskID, brief, worker, cfg, false)
}

// startWorker starts a worker. forStage is a blueprint stage start: the graph
// chose the worker (spawnableBy does not apply), and a task that left an
// earlier stage (in_review, or in progress with its worker ended) may get the
// next stage's worker.
func (w *WorkstreamManager) startWorker(wsID, taskID, brief, worker string, cfg AgentConfig, forStage bool) (*Execution, error) {
	if w.launcher == nil {
		return nil, ErrNoLauncher
	}
	if strings.TrimSpace(brief) == "" {
		return nil, fmt.Errorf("brief is required")
	}
	ws, err := w.store.GetWorkstream(wsID)
	if err != nil {
		return nil, err
	}
	if ws == nil {
		return nil, ErrWorkstreamNotFound
	}
	templateID, workerName, err := w.workerTemplate(ws, strings.TrimSpace(worker), forStage)
	if err != nil {
		return nil, err
	}
	if ws.State != WorkstreamActive {
		return nil, fmt.Errorf("workstream is %s", ws.State)
	}

	cfg.Model = strings.TrimSpace(cfg.Model)
	cfg.Skills, cfg.MCP = dedupe(cfg.Skills), dedupe(cfg.MCP)
	// Naming a server the worker's template already has (its factory's
	// connectors) adds nothing, so it needs no allow-list entry. Leads do
	// this: "start a worker with github" when the factory declares github.
	cfg.MCP = w.withoutTemplateMCP(templateID, cfg.MCP)
	if !cfg.IsZero() {
		st, err := w.store.GetSettings(wsID)
		if err != nil {
			return nil, err
		}
		if err := checkAgentConfig(st.AgentAllow, cfg); err != nil {
			return nil, err
		}
	}

	if err := w.checkBudget(wsID); err != nil {
		return nil, err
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
	if forStage {
		if err := w.stageStartAllowed(t); err != nil {
			return nil, err
		}
	} else if t.Status != TaskTodo {
		return nil, fmt.Errorf("%s is %s; only a todo task can get a worker", t.ID, t.Status)
	}
	if len(t.DependsOn) > 0 && t.Status == TaskTodo {
		all, err := w.store.ListTasks(wsID)
		if err != nil {
			return nil, err
		}
		if unmet := unmetDeps(t, all); len(unmet) > 0 {
			return nil, fmt.Errorf("%w: %s waits for %s; start its worker once they are done", ErrTaskDependency, t.ID, strings.Join(unmet, ", "))
		}
	}
	ex, err := w.newExecution(ws, templateID, workerPrompt(ws, t, brief)+w.gitInstructions(ws, t))
	if err != nil {
		return nil, err
	}
	if !cfg.IsZero() {
		ex.AgentConfig = &cfg
	}
	if err := w.launcher.SubmitWorkstreamExecution(ex, wsID, RoleWorker, t.ID); err != nil {
		return nil, fmt.Errorf("start worker: %w", err)
	}
	t.Status, t.OwnerExecutionID, t.Worker = TaskInProgress, ex.ID, workerName
	if err := w.store.SaveTask(t); err != nil {
		return nil, err
	}
	w.mirrorTask(t)
	w.publish(wsID, WorkstreamChange{Kind: "tasks", ID: t.ID})
	w.publish(wsID, WorkstreamChange{Kind: "agents", ID: ex.ID})
	return ex, nil
}

// workerTemplate resolves the template a new worker runs and the factory
// worker name ("" for an unpinned workstream).
func (w *WorkstreamManager) workerTemplate(ws *Workstream, worker string, forStage bool) (templateID, workerName string, err error) {
	if ws.FactoryVersionID == "" {
		templateID = worker
		if templateID == "" {
			templateID = RoleWorker
		}
		tmpl := w.templates.Get(templateID)
		if tmpl == nil {
			return "", "", fmt.Errorf("template %q not found", templateID)
		}
		if !hasString(tmpl.CredentialRequirements, "orchestrator") {
			return "", "", fmt.Errorf("template %q cannot run in a workstream", templateID)
		}
		return templateID, "", nil
	}
	c, err := w.compiledFor(ws)
	if err != nil {
		return "", "", err
	}
	if worker == "" {
		worker = c.DefaultWorker()
		if worker == "" {
			return "", "", fmt.Errorf("factory %s has no worker the foreman can start", c.Factory.Name)
		}
	}
	cw := c.Workers[worker]
	if cw == nil {
		names := make([]string, 0)
		for _, s := range c.SpawnableWorkers() {
			names = append(names, s.Worker)
		}
		return "", "", fmt.Errorf("no worker %q in factory %s (workers you can start: %s)", worker, c.Factory.Name, strings.Join(names, ", "))
	}
	if forStage && cw.Foreman {
		return "", "", fmt.Errorf("worker %q is the foreman; it is not started as a worker", worker)
	}
	if !cw.Spawnable && !forStage {
		return "", "", fmt.Errorf("worker %q cannot be started by the lead (foreman, or excluded by spawnableBy)", worker)
	}
	if w.templates.Get(cw.TemplateID) == nil {
		return "", "", fmt.Errorf("template %q not found", cw.TemplateID)
	}
	return cw.TemplateID, worker, nil
}

func hasString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
