package internal

import (
	"database/sql"
	"fmt"
	"net"
	"net/http"
	"time"
)

func (s *Store) CreateSandbox(sb *Sandbox) error {
	var userID any
	if sb.UserID != "" {
		userID = sb.UserID
	}
	containerIP := sb.ContainerIP
	if containerIP == "" {
		containerIP = ""
	}
	_, err := s.db.Exec(
		`INSERT INTO sandboxes (id, user_id, subdomain, container_id, container_ip, template_id, password, status, last_active, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sb.ID, userID, sb.Subdomain, sb.ContainerID, containerIP, sb.TemplateID,
		sb.Password, sb.Status, sb.LastActive.Format(timeFormat), sb.CreatedAt.Format(timeFormat),
	)
	return err
}

func scanSandbox(row scannable) (*Sandbox, error) {
	sb := &Sandbox{}
	var lastActive, createdAt string
	var userID *string
	err := row.Scan(&sb.ID, &userID, &sb.Subdomain, &sb.ContainerID, &sb.ContainerIP, &sb.TemplateID,
		&sb.Password, &sb.Status, &lastActive, &createdAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if userID != nil {
		sb.UserID = *userID
	}
	sb.LastActive = parseTime(lastActive)
	sb.CreatedAt = parseTime(createdAt)
	return sb, nil
}

func (s *Store) GetSandbox(id string) (*Sandbox, error) {
	return scanSandbox(s.db.QueryRow(
		`SELECT id, user_id, subdomain, container_id, container_ip, template_id, password, status, last_active, created_at
		 FROM sandboxes WHERE id = ?`, id,
	))
}

func (s *Store) GetSandboxByUserID(userID string) (*Sandbox, error) {
	return scanSandbox(s.db.QueryRow(
		`SELECT id, user_id, subdomain, container_id, container_ip, template_id, password, status, last_active, created_at
		 FROM sandboxes WHERE user_id = ? ORDER BY created_at DESC LIMIT 1`, userID,
	))
}

func (s *Store) GetSandboxBySubdomain(subdomain string) (*Sandbox, error) {
	return scanSandbox(s.db.QueryRow(
		`SELECT id, user_id, subdomain, container_id, container_ip, template_id, password, status, last_active, created_at
		 FROM sandboxes WHERE subdomain = ?`, subdomain,
	))
}

func (s *Store) listSandboxRows(rows *sql.Rows, err error) ([]*Sandbox, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []*Sandbox
	for rows.Next() {
		sb, err := scanSandbox(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, sb)
	}
	return result, rows.Err()
}

func (s *Store) UpdateSandboxStatus(id, status string) error {
	_, err := s.db.Exec(`UPDATE sandboxes SET status = ? WHERE id = ?`, status, id)
	return err
}

func (s *Store) UpdateSandboxLastActive(id string) error {
	_, err := s.db.Exec(`UPDATE sandboxes SET last_active = ? WHERE id = ?`,
		now().Format(timeFormat), id)
	return err
}

func (s *Store) ListIdleSandboxes(timeout time.Duration) ([]*Sandbox, error) {
	cutoff := now().Add(-timeout).Format(timeFormat)
	rows, err := s.db.Query(
		`SELECT s.id, s.user_id, s.subdomain, s.container_id, s.container_ip, s.template_id,
		        s.password, s.status, s.last_active, s.created_at
		 FROM sandboxes s
		 LEFT JOIN executions e ON e.sandbox_id = s.id
		     AND e.state NOT IN ('completed', 'failed', 'rejected', 'dead_letter')
		 WHERE s.last_active < ? AND s.status IN ('running', 'idle') AND e.id IS NULL`, cutoff,
	)
	return s.listSandboxRows(rows, err)
}

func (s *Store) DeleteSandbox(id string) error {
	_, err := s.db.Exec(`DELETE FROM sandboxes WHERE id = ?`, id)
	return err
}

func (s *Store) ListSandboxes() ([]*Sandbox, error) {
	rows, err := s.db.Query(
		`SELECT id, user_id, subdomain, container_id, container_ip, template_id, password, status, last_active, created_at
		 FROM sandboxes ORDER BY created_at DESC`,
	)
	return s.listSandboxRows(rows, err)
}

func (s *Store) GetSandboxByContainerIP(ip string) (*Sandbox, error) {
	return scanSandbox(s.db.QueryRow(
		`SELECT id, user_id, subdomain, container_id, container_ip, template_id, password, status, last_active, created_at
		 FROM sandboxes WHERE container_ip = ?`, ip,
	))
}

func (s *Store) ResolveSandboxFromRequest(r *http.Request) (*Sandbox, error) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return nil, fmt.Errorf("extract remote addr: %w", err)
	}
	return s.GetSandboxByContainerIP(host)
}
