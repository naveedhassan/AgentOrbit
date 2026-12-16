package internal

import (
	"database/sql"
	"fmt"
	"net"
	"log"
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
	// A continuation reuses the sc-<execution> container name and subdomain, so
	// an earlier row for the same container is stale. Retire it (freeing the
	// unique subdomain and its IP) instead of failing the insert.
	if _, err := s.db.Exec(
		`UPDATE sandboxes SET status = 'stopped', container_ip = '', subdomain = subdomain || '~' || id
		 WHERE (subdomain = ? OR (container_id = ? AND container_id != '')) AND id != ?`,
		sb.Subdomain, sb.ContainerID, sb.ID,
	); err != nil {
		return err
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

// ListSandboxes returns the sandboxes visible to u (all when u is nil).
func (s *Store) ListSandboxes(u *User) ([]*Sandbox, error) {
	where, args := ownerClause(u, "user_id")
	rows, err := s.db.Query(
		`SELECT id, user_id, subdomain, container_id, container_ip, template_id, password, status, last_active, created_at
		 FROM sandboxes WHERE `+where+` ORDER BY created_at DESC`, args...,
	)
	return s.listSandboxRows(rows, err)
}

func (s *Store) GetSandboxByContainerIP(ip string) (*Sandbox, error) {
	return scanSandbox(s.db.QueryRow(
		`SELECT id, user_id, subdomain, container_id, container_ip, template_id, password, status, last_active, created_at
		 FROM sandboxes WHERE container_ip = ?
		 ORDER BY (status = 'running') DESC, created_at DESC LIMIT 1`, ip,
	))
}

func (s *Store) ResolveSandboxFromRequest(r *http.Request) (*Sandbox, error) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return nil, fmt.Errorf("extract remote addr: %w", err)
	}
	return s.GetSandboxByContainerIP(host)
}

// proxySandbox resolves the sandbox a proxy request came from. When it cannot,
// it returns the status and message to answer with: 401 for a caller that is
// not a running sandbox (a stale or foreign address), 500 when the lookup itself
// failed, instead of a 502 that reads like an upstream outage.
func (s *Store) proxySandbox(r *http.Request) (sb *Sandbox, status int, msg string) {
	sb, err := s.ResolveSandboxFromRequest(r)
	if err != nil {
		log.Printf("proxy: resolve sandbox for %s: %v", r.RemoteAddr, err)
		return nil, http.StatusInternalServerError, "sandbox lookup failed"
	}
	if sb == nil {
		log.Printf("proxy: no sandbox owns %s", r.RemoteAddr)
		return nil, http.StatusUnauthorized, "unknown sandbox: this request did not come from a running sandbox"
	}
	return sb, 0, ""
}

// UserCanAccessSandbox allows the owner, and for ownerless sandboxes (pool
// containers) any user who has an execution on that sandbox, or an admin.
func (s *Store) UserCanAccessSandbox(u *User, sb *Sandbox) bool {
	if u == nil || sb == nil {
		return false
	}
	if sb.UserID != "" {
		return sb.UserID == u.ID
	}
	if u.IsAdmin {
		return true
	}
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM executions WHERE sandbox_id = ? AND user_id = ?`, sb.ID, u.ID).Scan(&n)
	return n > 0
}
