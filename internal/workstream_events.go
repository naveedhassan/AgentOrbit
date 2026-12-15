package internal

import (
	"database/sql"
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

// ---- activity ----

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
		s.db.Exec(`UPDATE events SET delivered_at = NULL WHERE id = ?`, id)
	}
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
