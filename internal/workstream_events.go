package internal

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ---- lead inbox (events table) ----

// InsertEvent adds an undelivered event to the workstream's lead inbox.
func (s *Store) InsertEvent(wsID, kind, payload string, at time.Time) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO events (workstream_id, kind, payload, created_at) VALUES (?, ?, ?, ?)`,
		wsID, kind, payload, at.Format(timeFormat))
	if err != nil {
		return 0, err
	}
	// The feed shares one source with the inbox: every event is also an activity
	// row (human messages log their own, with the text).
	if kind == EventHumanMessage {
		return res.LastInsertId()
	}
	var p eventPayload
	json.Unmarshal([]byte(payload), &p)
	role, _ := s.ExecutionRoleWorkstream(p.ExecutionID)
	s.InsertActivity(Activity{WorkstreamID: wsID, ExecutionID: p.ExecutionID, Role: role,
		Kind: ActivityEvent, Name: kind, Summary: truncateActivity(payload), CreatedAt: at})
	return res.LastInsertId()
}

// UndeliveredEvents returns the workstream's events not yet shown to the lead, oldest first.
func (s *Store) UndeliveredEvents(wsID string) ([]WorkstreamEvent, error) {
	rows, err := s.db.Query(`SELECT id, workstream_id, kind, payload, created_at FROM events
		WHERE workstream_id = ? AND delivered_at IS NULL ORDER BY id`, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkstreamEvent
	for rows.Next() {
		var e WorkstreamEvent
		var created string
		if err := rows.Scan(&e.ID, &e.WorkstreamID, &e.Kind, &e.Payload, &created); err != nil {
			return nil, err
		}
		e.CreatedAt = parseTime(created)
		out = append(out, e)
	}
	return out, rows.Err()
}

// MarkEventsDelivered stamps the events as delivered.
func (s *Store) MarkEventsDelivered(ids []int64, at time.Time) error {
	for _, id := range ids {
		if _, err := s.db.Exec(`UPDATE events SET delivered_at = ? WHERE id = ?`, at.Format(timeFormat), id); err != nil {
			return err
		}
	}
	return nil
}

// WorkstreamsWithUndeliveredEvents lists workstreams that have a pending inbox (startup recovery).
func (s *Store) WorkstreamsWithUndeliveredEvents() ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT workstream_id FROM events WHERE delivered_at IS NULL`)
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

// HasEventFrom reports whether an event of the kind from the execution exists.
func (s *Store) HasEventFrom(wsID, kind, execID string) bool {
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM events WHERE workstream_id = ? AND kind = ? AND payload LIKE ?`,
		wsID, kind, `%"execution_id":"`+execID+`"%`).Scan(&n)
	return n > 0
}

// HasEventFromSince is HasEventFrom limited to events at or after since (to
// the second, as events are stored).
func (s *Store) HasEventFromSince(wsID, kind, execID string, since time.Time) bool {
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM events WHERE workstream_id = ? AND kind = ? AND payload LIKE ? AND created_at >= ?`,
		wsID, kind, `%"execution_id":"`+execID+`"%`, since.UTC().Format(timeFormat)).Scan(&n)
	return n > 0
}

// ---- activity feed ----

// Activity kinds.
const (
	ActivityToolCall     = "tool_call"
	ActivityEvent        = "event"
	ActivityHumanMessage = "human_message"
	ActivityStateChange  = "state_change"
)

const maxActivitySummary = 500

// Activity is one row of a workstream's durable feed.
type Activity struct {
	ID           int64     `json:"id"`
	WorkstreamID string    `json:"workstream_id"`
	ExecutionID  string    `json:"execution_id"`
	Role         string    `json:"role"`
	Kind         string    `json:"kind"`
	Name         string    `json:"name"`
	Summary      string    `json:"summary"`
	CreatedAt    time.Time `json:"created_at"`
}

// truncateActivity cuts s to 500 characters.
func truncateActivity(s string) string {
	if r := []rune(s); len(r) > maxActivitySummary {
		return string(r[:maxActivitySummary])
	}
	return s
}

// summarizeActivity cuts a row's summary; a lead's reply is the one row kept longer.
func summarizeActivity(a Activity) string {
	if a.Kind == ActivityEvent && a.Name == "message" {
		return a.Summary // already capped by recordLeadReply
	}
	return truncateActivity(a.Summary)
}

// InsertActivity appends a row to the workstream's activity feed.
func (s *Store) InsertActivity(a Activity) (int64, error) {
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now()
	}
	res, err := s.db.Exec(`INSERT INTO activity (workstream_id, execution_id, role, kind, name, summary, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, a.WorkstreamID, a.ExecutionID, a.Role, a.Kind, a.Name,
		summarizeActivity(a), a.CreatedAt.UTC().Format(timeFormat))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListActivity returns up to limit rows newest first; before > 0 returns only rows with a smaller id.
func (s *Store) ListActivity(wsID string, before int64, limit int) ([]Activity, error) {
	q := `SELECT id, workstream_id, execution_id, role, kind, name, summary, created_at FROM activity WHERE workstream_id = ?`
	args := []any{wsID}
	if before > 0 {
		q += ` AND id < ?`
		args = append(args, before)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Activity{}
	for rows.Next() {
		var a Activity
		var created string
		if err := rows.Scan(&a.ID, &a.WorkstreamID, &a.ExecutionID, &a.Role, &a.Kind, &a.Name, &a.Summary, &created); err != nil {
			return nil, err
		}
		a.CreatedAt = parseTime(created)
		out = append(out, a)
	}
	return out, rows.Err()
}

// ---- execution activity ----

// TouchActivity records agent activity for an execution.
func (s *Store) TouchActivity(execID string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE executions SET last_activity_at = ? WHERE id = ?`, at.Format(timeFormat), execID)
	return err
}

// ExecutionTimeoutInfo returns the execution's workstream role ("" outside
// workstreams) and its last recorded activity (zero when none).
func (s *Store) ExecutionTimeoutInfo(execID string) (role string, lastActivity time.Time) {
	var r, la sql.NullString
	s.db.QueryRow(`SELECT role, last_activity_at FROM executions WHERE id = ?`, execID).Scan(&r, &la)
	if strings.TrimSpace(la.String) != "" {
		lastActivity = parseTime(la.String)
	}
	return r.String, lastActivity
}

// UnmarkEventsDelivered puts events back in the inbox (a resume that failed to start).
func (s *Store) UnmarkEventsDelivered(ids []int64) {
	for _, id := range ids {
		s.db.Exec(`UPDATE events SET delivered_at = NULL, delivered_turn = '' WHERE id = ?`, id)
	}
}

// LeadTurnKey names one lead turn: the lead and its continuation count at
// the wake that started it (a restart's redo of the turn keeps it).
func LeadTurnKey(leadExecID string, continuation int) string {
	return fmt.Sprintf("%s#%d", leadExecID, continuation)
}

// MarkEventsDeliveredTo stamps events as delivered to a lead turn.
func (s *Store) MarkEventsDeliveredTo(ids []int64, at time.Time, turn string) error {
	for _, id := range ids {
		if _, err := s.db.Exec(`UPDATE events SET delivered_at = ?, delivered_turn = ? WHERE id = ?`, at.Format(timeFormat), turn, id); err != nil {
			return err
		}
	}
	return nil
}

// UnmarkTurnEvents puts back in the inbox the events delivered to a lead
// turn that failed after it started; it returns how many.
func (s *Store) UnmarkTurnEvents(wsID, turn string) int {
	if turn == "" {
		return 0
	}
	res, err := s.db.Exec(`UPDATE events SET delivered_at = NULL, delivered_turn = ''
		WHERE workstream_id = ? AND delivered_turn = ? AND delivered_at IS NOT NULL`, wsID, turn)
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return int(n)
}

// ExecutionRole returns an execution's workstream role ("" when none).
func (s *Store) ExecutionRole(execID string) string {
	role, _ := s.ExecutionRoleWorkstream(execID)
	return role
}

// ExecutionRoleWorkstream returns an execution's role and workstream ("" when none).
func (s *Store) ExecutionRoleWorkstream(execID string) (role, wsID string) {
	var r, w sql.NullString
	s.db.QueryRow(`SELECT role, workstream_id FROM executions WHERE id = ?`, execID).Scan(&r, &w)
	return r.String, w.String
}

// ExecutionTaskID returns the task an execution works on, or "".
func (s *Store) ExecutionTaskID(execID string) string {
	var t sql.NullString
	s.db.QueryRow(`SELECT task_id FROM executions WHERE id = ?`, execID).Scan(&t)
	return t.String
}
