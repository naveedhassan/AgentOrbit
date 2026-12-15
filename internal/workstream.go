package internal

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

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
	store    *Store
	dataRoot string

	mu   sync.Mutex // serializes task writes with their mirror
	subM sync.Mutex
	subs map[string]map[chan WorkstreamChange]struct{}
}

func NewWorkstreamManager(store *Store, cfg *Config) *WorkstreamManager {
	return &WorkstreamManager{
		store:    store,
		dataRoot: cfg.DataRoot,
		subs:     map[string]map[chan WorkstreamChange]struct{}{},
	}
}

// SharedDir is the workstream's read-write folder, mounted into its sandboxes
// at /home/agent/shared.
func (w *WorkstreamManager) SharedDir(wsID string) string {
	return filepath.Join(w.dataRoot, "workstreams", wsID)
}

// CreateWorkstream inserts a workstream for the user and creates its shared
// folder. The lead execution is started in a later phase.
func (w *WorkstreamManager) CreateWorkstream(userID, title, repoURL, goal string) (*Workstream, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return nil, fmt.Errorf("%w: title is required", ErrInvalidWorkstream)
	}
	t := now()
	ws := &Workstream{
		ID: uuid.New().String(), UserID: userID, Title: title,
		RepoURL: strings.TrimSpace(repoURL), Goal: goal, State: WorkstreamActive,
		CreatedAt: t, UpdatedAt: t,
	}
	if err := w.ensureSharedDir(ws.ID); err != nil {
		return nil, err
	}
	if err := w.store.CreateWorkstream(ws); err != nil {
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
	return t, nil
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
