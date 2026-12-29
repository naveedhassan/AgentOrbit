package internal

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"modernc.org/sqlite"
)

const sessionLifetime = 30 * 24 * time.Hour

var ErrUsernameTaken = fmt.Errorf("username already exists")

// CreateAccount inserts a local account. users.session_token predates local
// accounts (one anonymous user per login) and is still NOT NULL UNIQUE, so it
// holds an unusable placeholder; real sessions live in the sessions table.
func (s *Store) CreateAccount(id, username, passwordHash string, isAdmin bool) error {
	admin := 0
	if isAdmin {
		admin = 1
	}
	_, err := s.db.Exec(
		`INSERT INTO users (id, session_token, created_at, username, password_hash, is_admin)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		id, "account:"+id, now().Format(timeFormat), username, passwordHash, admin,
	)
	if err != nil {
		var sqlErr *sqlite.Error
		if errors.As(err, &sqlErr) && sqlErr.Code() == 2067 {
			return ErrUsernameTaken
		}
	}
	return err
}

// GetUserByUsername returns the account and its bcrypt hash, or nil if absent.
func (s *Store) GetUserByUsername(username string) (*User, string, error) {
	u := &User{}
	var createdAt string
	var hash sql.NullString
	var admin int
	err := s.db.QueryRow(
		`SELECT id, username, password_hash, is_admin, created_at FROM users WHERE username = ?`, username,
	).Scan(&u.ID, &u.Username, &hash, &admin, &createdAt)
	if err == sql.ErrNoRows {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	u.IsAdmin = admin == 1
	u.CreatedAt = parseTime(createdAt)
	return u, hash.String, nil
}

func (s *Store) ListUsers() ([]*User, error) {
	rows, err := s.db.Query(
		`SELECT id, username, is_admin, created_at FROM users WHERE username IS NOT NULL ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u := &User{}
		var admin int
		var createdAt string
		if err := rows.Scan(&u.ID, &u.Username, &admin, &createdAt); err != nil {
			return nil, err
		}
		u.IsAdmin = admin == 1
		u.CreatedAt = parseTime(createdAt)
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) CreateSession(token, userID string) error {
	t := now()
	_, err := s.db.Exec(
		`INSERT INTO sessions (token, user_id, created_at, expires_at) VALUES (?, ?, ?, ?)`,
		token, userID, t.Format(timeFormat), t.Add(sessionLifetime).Format(timeFormat),
	)
	return err
}

func (s *Store) DeleteSession(token string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token = ?`, token)
	return err
}

// GetUserBySession resolves a session cookie to its account; expired or
// unknown tokens and anonymous legacy users return nil.
func (s *Store) GetUserBySession(token string) (*User, error) {
	u := &User{}
	var createdAt, expiresAt string
	var admin int
	err := s.db.QueryRow(
		`SELECT u.id, u.username, u.is_admin, u.created_at, s.expires_at
		 FROM sessions s JOIN users u ON u.id = s.user_id
		 WHERE s.token = ? AND u.username IS NOT NULL`, token,
	).Scan(&u.ID, &u.Username, &admin, &createdAt, &expiresAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !parseTime(expiresAt).After(now()) {
		s.DeleteSession(token)
		return nil, nil
	}
	u.IsAdmin = admin == 1
	u.CreatedAt = parseTime(createdAt)
	return u, nil
}

// ownerClause returns a SQL condition limiting rows to those u may see: a
// regular user sees only their own; an admin also sees system-owned rows
// (webhook and cron executions have no user). A nil user sees everything and is
// for internal callers only.
func ownerClause(u *User, col string) (string, []any) {
	switch {
	case u == nil:
		return "1=1", nil
	case u.IsAdmin:
		return "(" + col + " = ? OR " + col + " IS NULL OR " + col + " = '')", []any{u.ID}
	default:
		return col + " = ?", []any{u.ID}
	}
}

// CanAccess reports whether u may act on a resource owned by ownerID.
func (u *User) CanAccess(ownerID string) bool {
	if u == nil {
		return false
	}
	return ownerID == u.ID || (ownerID == "" && u.IsAdmin)
}

// UserIsAdmin reports whether the account id is an admin (false when there is
// no such account or it cannot be read).
func (s *Store) UserIsAdmin(id string) bool {
	var admin int
	if err := s.db.QueryRow(`SELECT is_admin FROM users WHERE id = ?`, id).Scan(&admin); err != nil {
		return false
	}
	return admin == 1
}
