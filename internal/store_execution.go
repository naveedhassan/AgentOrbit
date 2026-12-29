package internal

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"modernc.org/sqlite"
)

var ErrDuplicateEventID = fmt.Errorf("duplicate event_id")
var ErrStateConflict = fmt.Errorf("state transition conflict")

func (s *Store) CreateExecution(ex *Execution) error {
	var sandboxID any
	if ex.SandboxID != "" {
		sandboxID = ex.SandboxID
	}
	var nextRetryAt any
	if ex.NextRetryAt != nil {
		nextRetryAt = ex.NextRetryAt.Format(timeFormat)
	}
	var userID any
	if ex.UserID != "" {
		userID = ex.UserID
	}
	_, err := s.db.Exec(
		`INSERT INTO executions (
			id, event_id, trigger_type, trigger_source, template_id,
			state, attempt, max_attempts,
			sandbox_id, params, raw_event,
			created_at, updated_at, next_retry_at, user_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ex.ID, ex.EventID, ex.TriggerType, ex.TriggerSource, ex.TemplateID,
		ex.State, ex.Attempt, ex.MaxAttempts,
		sandboxID, string(ex.Params), string(ex.RawEvent),
		ex.CreatedAt.Format(timeFormat), ex.UpdatedAt.Format(timeFormat),
		nextRetryAt, userID,
	)
	if err != nil {
		var sqlErr *sqlite.Error
		if errors.As(err, &sqlErr) && sqlErr.Code() == 2067 {
			return ErrDuplicateEventID
		}
		return err
	}
	return nil
}

func (s *Store) GetExecution(id string) (*Execution, error) {
	return scanExecution(s.db.QueryRow(
		`SELECT id, event_id, trigger_type, trigger_source, template_id,
		        state, attempt, max_attempts,
		        COALESCE(sandbox_id,''), COALESCE(session_id,''),
		        COALESCE(params,''), COALESCE(raw_event,''),
		        COALESCE(pending_action,''), COALESCE(review_decision,''),
		        COALESCE(confidence,0), COALESCE(output,''), COALESCE(chat_log,''), COALESCE(artifacts,''),
		        COALESCE(error,''),
		        created_at, updated_at,
		        COALESCE(started_at,''), COALESCE(completed_at,''), COALESCE(next_retry_at,''),
		        COALESCE(session_path,''), COALESCE(conversation,''),
		        COALESCE(user_id,'')
		 FROM executions WHERE id = ?`, id,
	))
}

func (s *Store) GetByState(state ExecutionState, extra string, args ...any) ([]*Execution, error) {
	q := `SELECT id, event_id, trigger_type, trigger_source, template_id,
	             state, attempt, max_attempts,
	             COALESCE(sandbox_id,''), COALESCE(session_id,''),
	             COALESCE(params,''), COALESCE(raw_event,''),
	             COALESCE(pending_action,''), COALESCE(review_decision,''),
	             COALESCE(confidence,0), COALESCE(output,''), COALESCE(chat_log,''), COALESCE(artifacts,''),
	             COALESCE(error,''),
	             created_at, updated_at,
	             COALESCE(started_at,''), COALESCE(completed_at,''), COALESCE(next_retry_at,''),
	             COALESCE(session_path,''), COALESCE(conversation,''),
		        COALESCE(user_id,'')
	      	     FROM executions WHERE state = ?`
	if extra != "" {
		q += " AND " + extra
	}

	allArgs := append([]any{state}, args...)
	rows, err := s.db.Query(q, allArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []*Execution
	for rows.Next() {
		ex, err := scanExecution(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, ex)
	}
	return result, rows.Err()
}

// GetByStateFor is GetByState limited to executions visible to u.
func (s *Store) GetByStateFor(u *User, state ExecutionState, extra string, args ...any) ([]*Execution, error) {
	where, oargs := ownerClause(u, "user_id")
	if extra != "" {
		where = "(" + extra + ") AND " + where
	}
	return s.GetByState(state, where, append(args, oargs...)...)
}

// ListExecutions returns the newest executions visible to u (all when u is nil).
func (s *Store) ListExecutions(u *User, limit int) ([]*Execution, error) {
	where, args := ownerClause(u, "user_id")
	rows, err := s.db.Query(
		`SELECT id, event_id, trigger_type, trigger_source, template_id,
		        state, attempt, max_attempts,
		        COALESCE(sandbox_id,''), COALESCE(session_id,''),
		        COALESCE(params,''), COALESCE(raw_event,''),
		        COALESCE(pending_action,''), COALESCE(review_decision,''),
		        COALESCE(confidence,0), COALESCE(output,''), COALESCE(chat_log,''), COALESCE(artifacts,''),
		        COALESCE(error,''),
		        created_at, updated_at,
		        COALESCE(started_at,''), COALESCE(completed_at,''), COALESCE(next_retry_at,''),
		        COALESCE(session_path,''), COALESCE(conversation,''),
		        COALESCE(user_id,'')
		 FROM executions WHERE `+where+` ORDER BY created_at DESC LIMIT ?`, append(args, limit)...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []*Execution
	for rows.Next() {
		ex, err := scanExecution(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, ex)
	}
	return result, rows.Err()
}

func (s *Store) GetNonTerminal() ([]*Execution, error) {
	rows, err := s.db.Query(
		`SELECT id, event_id, trigger_type, trigger_source, template_id,
		        state, attempt, max_attempts,
		        COALESCE(sandbox_id,''), COALESCE(session_id,''),
		        COALESCE(params,''), COALESCE(raw_event,''),
		        COALESCE(pending_action,''), COALESCE(review_decision,''),
		        COALESCE(confidence,0), COALESCE(output,''), COALESCE(chat_log,''), COALESCE(artifacts,''),
		        COALESCE(error,''),
		        created_at, updated_at,
		        COALESCE(started_at,''), COALESCE(completed_at,''), COALESCE(next_retry_at,''),
		        COALESCE(session_path,''), COALESCE(conversation,''),
		        COALESCE(user_id,'')
		 FROM executions
		 WHERE state NOT IN ('completed', 'failed', 'rejected', 'dead_letter')`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []*Execution
	for rows.Next() {
		ex, err := scanExecution(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, ex)
	}
	return result, rows.Err()
}

func (s *Store) UpdateExecution(ex *Execution) error {
	var sandboxID any
	if ex.SandboxID != "" {
		sandboxID = ex.SandboxID
	}
	var sessionID any
	if ex.SessionID != "" {
		sessionID = ex.SessionID
	}
	_, err := s.db.Exec(
		`UPDATE executions SET
			state = ?, attempt = ?, sandbox_id = ?, session_id = ?,
			params = ?, raw_event = ?, pending_action = ?,
			review_decision = ?, confidence = ?, output = ?, chat_log = ?, artifacts = ?,
			error = ?, updated_at = ?, started_at = ?, completed_at = ?, next_retry_at = ?,
			session_path = ?, conversation = ?
		 WHERE id = ?`,
		ex.State, ex.Attempt, sandboxID, sessionID,
		string(ex.Params), string(ex.RawEvent), pendingActionJSON(ex.PendingAction),
		ex.ReviewDecision, ex.Confidence, string(ex.Output), string(ex.ChatLog), artifactListJSON(ex.Artifacts),
		ex.Error, ex.UpdatedAt.Format(timeFormat),
		timePtrFormat(ex.StartedAt), timePtrFormat(ex.CompletedAt), timePtrFormat(ex.NextRetryAt),
		ex.SessionPath, string(ex.Conversation),
		ex.ID,
	)
	return err
}

type scannable interface {
	Scan(dest ...any) error
}

func scanExecution(row scannable) (*Execution, error) {
	ex := &Execution{}
	var params, rawEvent, pendingAction, output, chatLog, artifacts, errStr string
	var createdAt, updatedAt, startedAt, completedAt, nextRetryAt string
	var sessionPath, conversation string
	err := row.Scan(
		&ex.ID, &ex.EventID, &ex.TriggerType, &ex.TriggerSource, &ex.TemplateID,
		&ex.State, &ex.Attempt, &ex.MaxAttempts,
		&ex.SandboxID, &ex.SessionID,
		&params, &rawEvent, &pendingAction, &ex.ReviewDecision,
		&ex.Confidence, &output, &chatLog, &artifacts, &errStr,
		&createdAt, &updatedAt, &startedAt, &completedAt, &nextRetryAt,
		&sessionPath, &conversation, &ex.UserID,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	ex.Params = json.RawMessage(params)
	ex.RawEvent = json.RawMessage(rawEvent)
	ex.Output = json.RawMessage(output)
	ex.ChatLog = json.RawMessage(chatLog)
	ex.Error = errStr

	if pendingAction != "" {
		json.Unmarshal([]byte(pendingAction), &ex.PendingAction)
	}
	if artifacts != "" {
		json.Unmarshal([]byte(artifacts), &ex.Artifacts)
	}

	ex.CreatedAt = parseTime(createdAt)
	ex.UpdatedAt = parseTime(updatedAt)
	ex.StartedAt = parseTimePtr(startedAt)
	ex.CompletedAt = parseTimePtr(completedAt)
	ex.NextRetryAt = parseTimePtr(nextRetryAt)

	ex.SessionPath = sessionPath
	ex.Conversation = json.RawMessage(conversation)

	return ex, nil
}

func parseTimePtr(s string) *time.Time {
	if s == "" {
		return nil
	}
	t := parseTime(s)
	return &t
}

func pendingActionJSON(a *PendingAction) string {
	if a == nil {
		return ""
	}
	b, _ := json.Marshal(a)
	return string(b)
}

func artifactListJSON(a []string) string {
	if a == nil {
		return ""
	}
	b, _ := json.Marshal(a)
	return string(b)
}

func (s *Store) UpdateExecutionTemplateID(id, templateID string) error {
	_, err := s.db.Exec(`UPDATE executions SET template_id = ? WHERE id = ?`, templateID, id)
	return err
}

func (s *Store) UpdateSessionPath(id, sessionPath string) error {
	_, err := s.db.Exec(`UPDATE executions SET session_path = ?, updated_at = ? WHERE id = ?`,
		sessionPath, time.Now().UTC().Format(timeFormat), id)
	return err
}

func timePtrFormat(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format(timeFormat)
}

// TryIncrementContinuation atomically counts one more continuation unless the
// row's cap (continuation_cap, or defaultCap when 0) is reached. It returns
// the count after the attempt and whether the increment happened.
func (s *Store) TryIncrementContinuation(id string, defaultCap int) (int, bool, error) {
	res, err := s.db.Exec(
		`UPDATE executions SET continuations = continuations + 1
		 WHERE id = ? AND continuations < CASE WHEN continuation_cap > 0 THEN continuation_cap ELSE ? END`,
		id, defaultCap)
	if err != nil {
		return 0, false, err
	}
	n, _ := res.RowsAffected()
	count, err := s.GetContinuations(id)
	return count, n == 1, err
}

// GetContinuations returns how many continuations the execution has used.
func (s *Store) GetContinuations(id string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT continuations FROM executions WHERE id = ?`, id).Scan(&n)
	return n, err
}

// SetContinuationCap stores a per-execution cap (0 restores the default).
func (s *Store) SetContinuationCap(id string, cap int) error {
	_, err := s.db.Exec(`UPDATE executions SET continuation_cap = ? WHERE id = ?`, cap, id)
	return err
}

// SetExecutionSandboxSession records the sandbox and agent session an
// execution's current turn runs in (a resumed turn gets new ones).
func (s *Store) SetExecutionSandboxSession(execID, sandboxID, sessionID string) error {
	_, err := s.db.Exec(`UPDATE executions SET sandbox_id = ?, session_id = ?, updated_at = ? WHERE id = ?`,
		sandboxID, sessionID, now().Format(timeFormat), execID)
	return err
}
