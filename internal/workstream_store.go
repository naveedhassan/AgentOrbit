package internal

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Workstream states.
const (
	WorkstreamActive    = "active"
	WorkstreamPaused    = "paused"
	WorkstreamCompleted = "completed"
	WorkstreamArchived  = "archived"
)

// Execution roles inside a workstream, the default worker cap, and the
// continuation caps stored on each execution row (lead is woken often, workers rarely).
const (
	RoleLead              = "lead"
	RoleWorker            = "worker"
	DefaultWorkerCap      = 4
	LeadContinuationCap   = 200
	WorkerContinuationCap = 20
)

// Task statuses (factory.ai's set).
const (
	TaskTodo       = "todo"
	TaskInProgress = "in_progress"
	TaskInReview   = "in_review"
	TaskDone       = "done"
	TaskCanceled   = "canceled"
)

var (
	ErrWorkstreamNotFound = errors.New("workstream not found")
	ErrTaskNotFound       = errors.New("task not found")
	ErrInvalidTaskStatus  = errors.New("invalid task status")
	ErrTaskTransition     = errors.New("task status transition not allowed")
	ErrInvalidWorkstream  = errors.New("invalid workstream")
)

type Workstream struct {
	ID              string `json:"id"`
	UserID          string `json:"user_id,omitempty"`
	Title           string `json:"title"`
	RepoURL         string `json:"repo_url,omitempty"`
	Goal            string `json:"goal,omitempty"`
	LeadExecutionID string `json:"lead_execution_id,omitempty"`
	LeadSessionRef  string `json:"lead_session_ref,omitempty"`
	WorkerCap       int    `json:"worker_cap"`
	State           string `json:"state"`
	Pinned          bool   `json:"pinned"`
	// FactoryVersionID pins the factory version the workstream was created
	// with ("" for a workstream that runs the legacy lead/worker templates).
	FactoryVersionID string    `json:"factory_version_id,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

type Task struct {
	ID               string   `json:"id"` // TASK-n, unique within the workstream
	WorkstreamID     string   `json:"workstream_id"`
	Title            string   `json:"title"`
	Notes            string   `json:"notes"`
	Status           string   `json:"status"`
	OwnerExecutionID string   `json:"owner_execution_id,omitempty"`
	PRURL            string   `json:"pr_url,omitempty"`
	DependsOn        []string `json:"depends_on"`       // task ids that must be done before a worker starts
	Worker           string   `json:"worker,omitempty"` // factory worker that runs (or last ran) the task
	// Blueprint state ("" / empty without a blueprint): the qualified stage
	// the task is in, the outputs recorded when each stage was left, and the
	// human gates by name: the last answer of each gate the task met, null
	// while a gate of the current stage is open (gates reopen on entry).
	Stage        string             `json:"stage,omitempty"`
	StageOutputs map[string]string  `json:"stage_outputs,omitempty"`
	GateAnswers  map[string]*string `json:"gate_answers,omitempty"`
	// OpenGates (not stored) is filled for API readers: the current stage's
	// gates that wait for the user.
	OpenGates []string  `json:"open_gates,omitempty"`
	SortOrder int       `json:"sort_order"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// WorkstreamEvent is a row of the lead's inbox.
type WorkstreamEvent struct {
	ID           int64      `json:"id"`
	WorkstreamID string     `json:"workstream_id"`
	Kind         string     `json:"kind"`
	Payload      string     `json:"payload"`
	CreatedAt    time.Time  `json:"created_at"`
	DeliveredAt  *time.Time `json:"delivered_at,omitempty"`
}

func (s *Store) migrateWorkstreams() error {
	ddl := `
	CREATE TABLE IF NOT EXISTS workstreams (
		id                TEXT PRIMARY KEY,
		user_id           TEXT REFERENCES users(id),
		title             TEXT NOT NULL,
		repo_url          TEXT NOT NULL DEFAULT '',
		goal              TEXT NOT NULL DEFAULT '',
		lead_execution_id TEXT NOT NULL DEFAULT '',
		lead_session_ref  TEXT NOT NULL DEFAULT '',
		state             TEXT NOT NULL DEFAULT 'active',
		worker_cap        INTEGER NOT NULL DEFAULT 4,
		task_seq          INTEGER NOT NULL DEFAULT 0,
		created_at        TEXT NOT NULL,
		updated_at        TEXT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_workstreams_user ON workstreams(user_id);

	CREATE TABLE IF NOT EXISTS tasks (
		id                 TEXT NOT NULL,
		workstream_id      TEXT NOT NULL REFERENCES workstreams(id) ON DELETE CASCADE,
		title              TEXT NOT NULL,
		notes              TEXT NOT NULL DEFAULT '',
		status             TEXT NOT NULL DEFAULT 'todo',
		owner_execution_id TEXT NOT NULL DEFAULT '',
		pr_url             TEXT NOT NULL DEFAULT '',
		created_at         TEXT NOT NULL,
		updated_at         TEXT NOT NULL,
		PRIMARY KEY (workstream_id, id)
	);

	CREATE TABLE IF NOT EXISTS events (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		workstream_id TEXT NOT NULL REFERENCES workstreams(id) ON DELETE CASCADE,
		kind          TEXT NOT NULL,
		payload       TEXT NOT NULL DEFAULT '',
		created_at    TEXT NOT NULL,
		delivered_at  TEXT
	);
	CREATE INDEX IF NOT EXISTS idx_events_ws ON events(workstream_id, delivered_at);

	CREATE TABLE IF NOT EXISTS activity (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		workstream_id TEXT NOT NULL REFERENCES workstreams(id) ON DELETE CASCADE,
		execution_id  TEXT NOT NULL DEFAULT '',
		role          TEXT NOT NULL DEFAULT '',
		kind          TEXT NOT NULL,
		name          TEXT NOT NULL DEFAULT '',
		summary       TEXT NOT NULL DEFAULT '',
		created_at    TEXT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_activity_ws ON activity(workstream_id, id);

	CREATE TABLE IF NOT EXISTS notifications (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		workstream_id TEXT NOT NULL REFERENCES workstreams(id) ON DELETE CASCADE,
		kind          TEXT NOT NULL,
		title         TEXT NOT NULL DEFAULT '',
		body          TEXT NOT NULL DEFAULT '',
		execution_id  TEXT NOT NULL DEFAULT '',
		created_at    TEXT NOT NULL,
		acked_at      TEXT
	);
	CREATE INDEX IF NOT EXISTS idx_notifications_ws ON notifications(workstream_id, acked_at, id);
	`
	if _, err := s.db.Exec(ddl); err != nil {
		return fmt.Errorf("workstream tables: %w", err)
	}
	var capCols int
	s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('workstreams') WHERE name='worker_cap'").Scan(&capCols)
	if capCols == 0 {
		if _, err := s.db.Exec("ALTER TABLE workstreams ADD COLUMN worker_cap INTEGER NOT NULL DEFAULT 4"); err != nil {
			return fmt.Errorf("add workstreams.worker_cap column: %w", err)
		}
	}
	for _, col := range []string{
		"settings TEXT NOT NULL DEFAULT '{}'", "pinned INTEGER NOT NULL DEFAULT 0",
		"factory_version_id TEXT NOT NULL DEFAULT ''",
	} {
		name := strings.Fields(col)[0]
		var count int
		s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('workstreams') WHERE name=?", name).Scan(&count)
		if count == 0 {
			if _, err := s.db.Exec("ALTER TABLE workstreams ADD COLUMN " + col); err != nil {
				return fmt.Errorf("add workstreams.%s column: %w", name, err)
			}
		}
	}
	var turnCols int
	s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('events') WHERE name='delivered_turn'").Scan(&turnCols)
	if turnCols == 0 {
		if _, err := s.db.Exec("ALTER TABLE events ADD COLUMN delivered_turn TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("add events.delivered_turn column: %w", err)
		}
	}
	for _, col := range []string{
		"depends_on TEXT NOT NULL DEFAULT '[]'", "sort_order INTEGER NOT NULL DEFAULT 0",
		"worker TEXT NOT NULL DEFAULT ''",
		"stage TEXT NOT NULL DEFAULT ''", "stage_outputs TEXT NOT NULL DEFAULT '{}'",
		"gate_answers TEXT NOT NULL DEFAULT '{}'",
	} {
		name := strings.Fields(col)[0]
		var count int
		s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('tasks') WHERE name=?", name).Scan(&count)
		if count == 0 {
			if _, err := s.db.Exec("ALTER TABLE tasks ADD COLUMN " + col); err != nil {
				return fmt.Errorf("add tasks.%s column: %w", name, err)
			}
		}
	}
	for _, col := range []string{
		"workstream_id TEXT", "role TEXT", "task_id TEXT", "last_activity_at TEXT", "resume_message TEXT",
		"agent_config TEXT",
	} {
		name := col[:len(col)-len(" TEXT")]
		var count int
		s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('executions') WHERE name=?", name).Scan(&count)
		if count == 0 {
			if _, err := s.db.Exec("ALTER TABLE executions ADD COLUMN " + col); err != nil {
				return fmt.Errorf("add executions.%s column: %w", name, err)
			}
		}
	}
	if _, err := s.db.Exec("CREATE INDEX IF NOT EXISTS idx_exec_workstream ON executions(workstream_id)"); err != nil {
		return fmt.Errorf("executions workstream index: %w", err)
	}
	return s.migrateAutomations()
}

func (s *Store) CreateWorkstream(ws *Workstream) error {
	var userID any
	if ws.UserID != "" {
		userID = ws.UserID
	}
	_, err := s.db.Exec(
		`INSERT INTO workstreams (id, user_id, title, repo_url, goal, lead_execution_id, lead_session_ref, worker_cap, state, factory_version_id, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ws.ID, userID, ws.Title, ws.RepoURL, ws.Goal, ws.LeadExecutionID, ws.LeadSessionRef, ws.WorkerCap, ws.State, ws.FactoryVersionID,
		ws.CreatedAt.Format(timeFormat), ws.UpdatedAt.Format(timeFormat),
	)
	return err
}

const workstreamCols = `id, COALESCE(user_id,''), title, repo_url, goal, lead_execution_id, lead_session_ref, worker_cap, state, pinned, factory_version_id, created_at, updated_at`

func scanWorkstream(sc interface{ Scan(...any) error }) (*Workstream, error) {
	ws := &Workstream{}
	var created, updated string
	var pinned int
	if err := sc.Scan(&ws.ID, &ws.UserID, &ws.Title, &ws.RepoURL, &ws.Goal, &ws.LeadExecutionID,
		&ws.LeadSessionRef, &ws.WorkerCap, &ws.State, &pinned, &ws.FactoryVersionID, &created, &updated); err != nil {
		return nil, err
	}
	ws.Pinned = pinned != 0
	ws.CreatedAt = parseTime(created)
	ws.UpdatedAt = parseTime(updated)
	return ws, nil
}

// GetWorkstream returns nil when absent. It does no ownership check.
func (s *Store) GetWorkstream(id string) (*Workstream, error) {
	ws, err := scanWorkstream(s.db.QueryRow(`SELECT `+workstreamCols+` FROM workstreams WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return ws, err
}

// ListWorkstreams returns the workstreams u may see, newest first. A nil user
// sees all (internal callers only).
func (s *Store) ListWorkstreams(u *User) ([]*Workstream, error) {
	cond, args := ownerClause(u, "user_id")
	rows, err := s.db.Query(`SELECT `+workstreamCols+` FROM workstreams WHERE `+cond+` ORDER BY created_at DESC, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Workstream
	for rows.Next() {
		ws, err := scanWorkstream(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ws)
	}
	return out, rows.Err()
}

func (s *Store) UpdateWorkstreamState(id, state string) error {
	res, err := s.db.Exec(`UPDATE workstreams SET state = ?, updated_at = ? WHERE id = ?`,
		state, now().Format(timeFormat), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrWorkstreamNotFound
	}
	return nil
}

func (s *Store) SetWorkstreamLead(id, executionID, sessionRef string) error {
	_, err := s.db.Exec(`UPDATE workstreams SET lead_execution_id = ?, lead_session_ref = ?, updated_at = ? WHERE id = ?`,
		executionID, sessionRef, now().Format(timeFormat), id)
	return err
}

// CreateTask allocates the next TASK-n for the workstream. The counter lives on
// the workstream row, so deleted IDs are never reused.
func (s *Store) CreateTask(wsID, title, notes string) (*Task, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	res, err := tx.Exec(`UPDATE workstreams SET task_seq = task_seq + 1 WHERE id = ?`, wsID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrWorkstreamNotFound
	}
	var seq int
	if err := tx.QueryRow(`SELECT task_seq FROM workstreams WHERE id = ?`, wsID).Scan(&seq); err != nil {
		return nil, err
	}
	t := &Task{
		ID: fmt.Sprintf("TASK-%d", seq), WorkstreamID: wsID, Title: title, Notes: notes,
		Status: TaskTodo, DependsOn: []string{}, SortOrder: seq, CreatedAt: now(), UpdatedAt: now(),
	}
	_, err = tx.Exec(
		`INSERT INTO tasks (id, workstream_id, title, notes, status, sort_order, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, wsID, title, notes, t.Status, t.SortOrder, t.CreatedAt.Format(timeFormat), t.UpdatedAt.Format(timeFormat),
	)
	if err != nil {
		return nil, err
	}
	return t, tx.Commit()
}

const taskCols = `id, workstream_id, title, notes, status, owner_execution_id, pr_url, depends_on, sort_order, worker, stage, stage_outputs, gate_answers, created_at, updated_at`

func scanTask(sc interface{ Scan(...any) error }) (*Task, error) {
	t := &Task{}
	var created, updated, deps, outputs, gates string
	if err := sc.Scan(&t.ID, &t.WorkstreamID, &t.Title, &t.Notes, &t.Status, &t.OwnerExecutionID, &t.PRURL, &deps, &t.SortOrder, &t.Worker,
		&t.Stage, &outputs, &gates, &created, &updated); err != nil {
		return nil, err
	}
	if outputs != "" && outputs != "{}" {
		_ = json.Unmarshal([]byte(outputs), &t.StageOutputs)
	}
	if gates != "" && gates != "{}" {
		_ = json.Unmarshal([]byte(gates), &t.GateAnswers)
	}
	t.DependsOn = []string{}
	if deps != "" {
		_ = json.Unmarshal([]byte(deps), &t.DependsOn)
		if t.DependsOn == nil {
			t.DependsOn = []string{}
		}
	}
	t.CreatedAt = parseTime(created)
	t.UpdatedAt = parseTime(updated)
	return t, nil
}

// GetTask returns nil when absent.
func (s *Store) GetTask(wsID, id string) (*Task, error) {
	t, err := scanTask(s.db.QueryRow(`SELECT `+taskCols+` FROM tasks WHERE workstream_id = ? AND id = ?`, wsID, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return t, err
}

// ListTasks returns the workstream's tasks in creation order (never nil).
func (s *Store) ListTasks(wsID string) ([]*Task, error) {
	rows, err := s.db.Query(`SELECT `+taskCols+` FROM tasks WHERE workstream_id = ? ORDER BY sort_order, CAST(SUBSTR(id, 6) AS INTEGER)`, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Task{}
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) SaveTask(t *Task) error {
	t.UpdatedAt = now()
	_, err := s.db.Exec(
		`UPDATE tasks SET title = ?, notes = ?, status = ?, owner_execution_id = ?, pr_url = ?, depends_on = ?, sort_order = ?, worker = ?,
		        stage = ?, stage_outputs = ?, gate_answers = ?, updated_at = ?
		 WHERE workstream_id = ? AND id = ?`,
		t.Title, t.Notes, t.Status, t.OwnerExecutionID, t.PRURL, depsJSON(t.DependsOn), t.SortOrder, t.Worker,
		t.Stage, mapJSON(t.StageOutputs), mapJSON(t.GateAnswers), t.UpdatedAt.Format(timeFormat), t.WorkstreamID, t.ID)
	return err
}

// PinUnpinnedWorkstreams pins every workstream without a factory version
// (created before factories existed) to versionID. Their running executions
// keep the legacy lead/worker template ids.
func (s *Store) PinUnpinnedWorkstreams(versionID string) (int64, error) {
	res, err := s.db.Exec(`UPDATE workstreams SET factory_version_id = ? WHERE factory_version_id = ''`, versionID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ReferencedFactoryVersions lists the factory versions pinned by workstreams
// that are not archived.
func (s *Store) ReferencedFactoryVersions() ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT factory_version_id FROM workstreams WHERE factory_version_id != '' AND state != ?`, WorkstreamArchived)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *Store) DeleteTask(wsID, id string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM tasks WHERE workstream_id = ? AND id = ?`, wsID, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SetExecutionWorkstream links an execution to a workstream role and task.
func (s *Store) SetExecutionWorkstream(execID, wsID, role, taskID string) error {
	_, err := s.db.Exec(`UPDATE executions SET workstream_id = ?, role = ?, task_id = ? WHERE id = ?`,
		wsID, role, taskID, execID)
	return err
}

// ExecutionWorkstreamID returns the workstream an execution belongs to, or "".
func (s *Store) ExecutionWorkstreamID(execID string) string {
	var id sql.NullString
	s.db.QueryRow(`SELECT workstream_id FROM executions WHERE id = ?`, execID).Scan(&id)
	return id.String
}

// DeleteWorkstream removes a workstream row (tasks and events cascade).
func (s *Store) DeleteWorkstream(id string) error {
	_, err := s.db.Exec(`DELETE FROM workstreams WHERE id = ?`, id)
	return err
}

// ExecutionWorkstreamRole returns the workstream, role and task of the live
// (non-terminal) execution running in the sandbox. Empty when the sandbox runs
// no workstream execution.
func (s *Store) ExecutionWorkstreamRole(sandboxID string) (execID, wsID, role, taskID string) {
	id := s.ExecutionForSandbox(sandboxID)
	if id == "" {
		return "", "", "", ""
	}
	var ws, r, t sql.NullString
	if err := s.db.QueryRow(
		`SELECT id, workstream_id, role, task_id FROM executions
		 WHERE id = ? AND workstream_id IS NOT NULL AND workstream_id != ''`, id).Scan(&execID, &ws, &r, &t); err != nil {
		return "", "", "", ""
	}
	return execID, ws.String, r.String, t.String
}

// ExecutionForSandbox returns the execution a sandbox's requests run for, ""
// when none: the active execution whose sandbox it is, else, for a running
// continuation container (sc-<execution id>, a resumed turn), that
// execution whatever its state. Proxies use it to attribute calls, audit rows
// and token spend, so resumed turns count like first turns.
func (s *Store) ExecutionForSandbox(sandboxID string) string {
	if sandboxID == "" {
		return ""
	}
	var execID string
	err := s.db.QueryRow(
		`SELECT id FROM executions
		 WHERE sandbox_id = ? AND state NOT IN ('completed', 'failed', 'rejected', 'dead_letter')
		 ORDER BY created_at DESC LIMIT 1`, sandboxID).Scan(&execID)
	if err == nil {
		return execID
	}
	var container sql.NullString
	s.db.QueryRow(`SELECT container_id FROM sandboxes WHERE id = ? AND status = 'running'`, sandboxID).Scan(&container)
	id := strings.TrimPrefix(container.String, "sc-")
	if id == container.String || id == "" {
		return ""
	}
	if err := s.db.QueryRow(`SELECT id FROM executions WHERE id = ?`, id).Scan(&execID); err != nil {
		return ""
	}
	return execID
}

// WorkerSlots reports, for a queued execution, whether it is a workstream
// worker, how many of that workstream's workers hold a sandbox, and its cap.
// launched lists, per workstream, the workers the executor started this tick
// whose goroutines may not have left queued yet; they count once, whatever
// their stored state.
func (s *Store) WorkerSlots(execID string, launchedByWS map[string][]string) (wsID string, active, workerCap int, isWorker bool) {
	var ws, role sql.NullString
	if err := s.db.QueryRow(`SELECT workstream_id, role FROM executions WHERE id = ?`, execID).Scan(&ws, &role); err != nil {
		return "", 0, 0, false
	}
	if ws.String == "" || role.String != RoleWorker {
		return "", 0, 0, false
	}
	s.db.QueryRow(`SELECT worker_cap FROM workstreams WHERE id = ?`, ws.String).Scan(&workerCap)
	if workerCap <= 0 {
		workerCap = DefaultWorkerCap
	}
	launched := launchedByWS[ws.String]
	q := `SELECT COUNT(*) FROM executions WHERE workstream_id = ? AND role = 'worker'
		 AND state IN ('provisioning', 'executing', 'awaiting_approval', 'collecting', 'delivering')`
	args := []any{ws.String}
	for _, id := range launched {
		q += ` AND id != ?`
		args = append(args, id)
	}
	s.db.QueryRow(q, args...).Scan(&active)
	return ws.String, active + len(launched), workerCap, true
}

// ExecutionWorkstreamInfo says which workstream an execution belongs to and
// what part it plays, for labelling it outside the workstream UI. ok is false
// for an execution that is not part of a workstream.
type ExecutionWorkstreamInfo struct {
	WorkstreamID string
	Title        string
	Role         string
	TaskID       string
}

func (s *Store) ExecutionWorkstreamInfo(execID string) (ExecutionWorkstreamInfo, bool) {
	var info ExecutionWorkstreamInfo
	var role, task sql.NullString
	err := s.db.QueryRow(`SELECT w.id, w.title, e.role, e.task_id FROM executions e
		JOIN workstreams w ON w.id = e.workstream_id WHERE e.id = ?`, execID).
		Scan(&info.WorkstreamID, &info.Title, &role, &task)
	if err != nil {
		return ExecutionWorkstreamInfo{}, false
	}
	info.Role, info.TaskID = role.String, task.String
	return info, true
}

// Label is the sidebar name: "Title · worker TASK-1" or "Title · lead".
func (i ExecutionWorkstreamInfo) Label() string {
	l := i.Title + " · " + i.Role
	if i.TaskID != "" {
		l += " " + i.TaskID
	}
	return l
}

// SetResumeMessage records the message a resumed (answered or woken) turn is
// running on, so recovery can redo that turn if the orchestrator restarts
// before it ends. transition clears it when the execution leaves the run.
func (s *Store) SetResumeMessage(execID, message string) error {
	_, err := s.db.Exec(`UPDATE executions SET resume_message = ? WHERE id = ?`, message, execID)
	return err
}

// ResumeMessage returns the message of the resumed turn in flight, or "".
func (s *Store) ResumeMessage(execID string) string {
	var m sql.NullString
	s.db.QueryRow(`SELECT resume_message FROM executions WHERE id = ?`, execID).Scan(&m)
	return m.String
}

// WorkstreamHasLiveAgents reports whether any lead or worker of the workstream
// is in a non-terminal state. A lead between turns is completed, so it counts
// as finished here.
func (s *Store) WorkstreamHasLiveAgents(wsID string) bool {
	q := `SELECT COUNT(*) FROM executions WHERE workstream_id = ? AND state NOT IN (`
	args := []any{wsID}
	for st := range TerminalStates {
		if len(args) > 1 {
			q += ","
		}
		q += "?"
		args = append(args, string(st))
	}
	var n int
	s.db.QueryRow(q+")", args...).Scan(&n)
	return n > 0
}

// WorkstreamHasLiveWorkers reports whether any worker of the workstream is
// still in a non-terminal state (running, retrying, or waiting on the user).
func (s *Store) WorkstreamHasLiveWorkers(wsID string) bool {
	var states []any
	q := `SELECT COUNT(*) FROM executions WHERE workstream_id = ? AND role = ? AND state NOT IN (`
	args := []any{wsID, RoleWorker}
	for st := range TerminalStates {
		states = append(states, string(st))
	}
	for i := range states {
		if i > 0 {
			q += ","
		}
		q += "?"
	}
	q += ")"
	var n int
	s.db.QueryRow(q, append(args, states...)...).Scan(&n)
	return n > 0
}

func depsJSON(d []string) string {
	if len(d) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(d)
	return string(b)
}

// mapJSON encodes a task's stage map ("{}" when empty).
func mapJSON[V any](m map[string]V) string {
	if len(m) == 0 {
		return "{}"
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(b)
}
