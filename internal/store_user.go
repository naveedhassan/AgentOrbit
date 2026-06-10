package internal

import (
	"database/sql"
)

func (s *Store) CreateUser(id, sessionToken string) error {
	_, err := s.db.Exec(
		`INSERT INTO users (id, session_token, created_at) VALUES (?, ?, ?)`,
		id, sessionToken, now().Format(timeFormat),
	)
	return err
}

func (s *Store) GetUserBySession(token string) (*User, error) {
	u := &User{}
	var createdAt string
	err := s.db.QueryRow(
		`SELECT id, session_token, created_at FROM users WHERE session_token = ?`, token,
	).Scan(&u.ID, &u.SessionToken, &createdAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	u.CreatedAt = parseTime(createdAt)
	return u, nil
}
