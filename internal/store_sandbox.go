package internal

import (
	"database/sql"
	"encoding/base64"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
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
		`UPDATE sandboxes SET status = 'stopped', container_ip = '', idle_until = '', subdomain = subdomain || '~' || id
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
	var lastActive, createdAt, idleUntil string
	var userID *string
	err := row.Scan(&sb.ID, &userID, &sb.Subdomain, &sb.ContainerID, &sb.ContainerIP, &sb.TemplateID,
		&sb.Password, &sb.Status, &lastActive, &createdAt, &idleUntil)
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
	if idleUntil != "" {
		sb.IdleUntil = parseTime(idleUntil)
	}
	return sb, nil
}

func (s *Store) GetSandbox(id string) (*Sandbox, error) {
	return scanSandbox(s.db.QueryRow(
		`SELECT id, user_id, subdomain, container_id, container_ip, template_id, password, status, last_active, created_at, idle_until
		 FROM sandboxes WHERE id = ?`, id,
	))
}

func (s *Store) GetSandboxByUserID(userID string) (*Sandbox, error) {
	return scanSandbox(s.db.QueryRow(
		`SELECT id, user_id, subdomain, container_id, container_ip, template_id, password, status, last_active, created_at, idle_until
		 FROM sandboxes WHERE user_id = ? ORDER BY created_at DESC LIMIT 1`, userID,
	))
}

func (s *Store) GetSandboxBySubdomain(subdomain string) (*Sandbox, error) {
	return scanSandbox(s.db.QueryRow(
		`SELECT id, user_id, subdomain, container_id, container_ip, template_id, password, status, last_active, created_at, idle_until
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

// UpdateSandboxStatus sets a sandbox's status. Stopping it also clears its
// address, which Docker may give to another container.
func (s *Store) UpdateSandboxStatus(id, status string) error {
	if status == "stopped" {
		_, err := s.db.Exec(`UPDATE sandboxes SET status = ?, container_ip = '' WHERE id = ?`, status, id)
		return err
	}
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
		        s.password, s.status, s.last_active, s.created_at, s.idle_until
		 FROM sandboxes s
		 LEFT JOIN executions e ON e.sandbox_id = s.id
		     AND e.state NOT IN ('completed', 'failed', 'rejected', 'dead_letter')
		 WHERE s.last_active < ? AND s.status IN ('running', 'idle') AND e.id IS NULL
		   -- An idle-kept container lives until its idle_until (ListExpiredIdleSandboxes).
		   AND s.idle_until = ''

		   -- A resumed turn runs in a restore container (sc-<exec>) that no
		   -- execution row points at; it is in use while its execution is.
		   AND NOT EXISTS (
		       SELECT 1 FROM executions r
		       WHERE r.state NOT IN ('completed', 'failed', 'rejected', 'dead_letter')
		         AND s.container_id IN ('sb-' || r.id, 'sc-' || r.id)
		   )`, cutoff,
	)
	return s.listSandboxRows(rows, err)
}

// SetSandboxIdleUntil keeps a sandbox's container alive until t after its
// execution's turn ended (the zero time clears it: the container is in use).
func (s *Store) SetSandboxIdleUntil(id string, t time.Time) error {
	v := ""
	if !t.IsZero() {
		v = t.UTC().Format(timeFormat)
	}
	_, err := s.db.Exec(`UPDATE sandboxes SET idle_until = ?, last_active = ? WHERE id = ?`,
		v, now().Format(timeFormat), id)
	return err
}

// ListExpiredIdleSandboxes returns idle-kept sandboxes whose idle_until has
// passed, unless an execution is running in them again.
func (s *Store) ListExpiredIdleSandboxes(at time.Time) ([]*Sandbox, error) {
	rows, err := s.db.Query(
		`SELECT s.id, s.user_id, s.subdomain, s.container_id, s.container_ip, s.template_id,
		        s.password, s.status, s.last_active, s.created_at, s.idle_until
		 FROM sandboxes s
		 WHERE s.idle_until != '' AND s.idle_until < ?`, at.UTC().Format(timeFormat))
	return s.listSandboxRows(rows, err)
}

// SetExecutionSandbox points an execution at the sandbox and session its
// container keeps (a continuation container kept idle after a resumed turn).
func (s *Store) SetExecutionSandbox(execID, sandboxID, sessionID string) error {
	_, err := s.db.Exec(`UPDATE executions SET sandbox_id = ?, session_id = ? WHERE id = ?`, sandboxID, sessionID, execID)
	return err
}

func (s *Store) DeleteSandbox(id string) error {
	_, err := s.db.Exec(`DELETE FROM sandboxes WHERE id = ?`, id)
	return err
}

// ListSandboxes returns the sandboxes visible to u (all when u is nil).
func (s *Store) ListSandboxes(u *User) ([]*Sandbox, error) {
	where, args := ownerClause(u, "user_id")
	rows, err := s.db.Query(
		`SELECT id, user_id, subdomain, container_id, container_ip, template_id, password, status, last_active, created_at, idle_until
		 FROM sandboxes WHERE `+where+` ORDER BY created_at DESC`, args...,
	)
	return s.listSandboxRows(rows, err)
}

// GetSandboxByContainerIP returns the running sandbox with this address, or
// nil. A stopped, paused or pooled row never matches: Docker reuses addresses,
// and a request from another container that now holds a stale row's address
// must not act as that sandbox (its workstream, git proxy and tokens).
func (s *Store) GetSandboxByContainerIP(ip string) (*Sandbox, error) {
	if ip == "" {
		return nil, nil
	}
	return scanSandbox(s.db.QueryRow(
		`SELECT id, user_id, subdomain, container_id, container_ip, template_id, password, status, last_active, created_at, idle_until
		 FROM sandboxes WHERE container_ip = ? AND status = 'running'
		 ORDER BY created_at DESC LIMIT 1`, ip,
	))
}

// SetIdentifier wires the runtime's Identify (ContainerRuntime.Identify) as how
// proxies map a request to its sandbox. Unset, the store falls back to the
// source-IP lookup, which is what the Docker runtime does.
func (s *Store) SetIdentifier(f func(remoteAddr, token string) (SandboxRef, bool)) {
	s.identify = f
}

// IdentifySandbox resolves the sandbox a request's remote address belongs to
// (nil, nil when none does). It carries no token; see IdentifyRequest.
func (s *Store) IdentifySandbox(remoteAddr string) (*Sandbox, error) {
	return s.identifySandbox(remoteAddr, "")
}

func (s *Store) identifySandbox(remoteAddr, token string) (*Sandbox, error) {
	if s.identify != nil {
		ref, ok := s.identify(remoteAddr, token)
		if !ok {
			return nil, nil
		}
		return s.GetSandbox(ref.ID)
	}
	if token != "" {
		return nil, nil
	}
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return nil, fmt.Errorf("extract remote addr: %w", err)
	}
	return s.GetSandboxByContainerIP(host)
}

// RequestIdentityToken reads the sandbox identity token of a request: the
// X-Sandbox-Token header, or the password of Proxy-Authorization: Basic (how an
// HTTP proxy URL with credentials presents it). Empty when there is none.
func RequestIdentityToken(r *http.Request) string {
	if t := strings.TrimSpace(r.Header.Get(IdentityTokenHeader)); t != "" {
		return t
	}
	if h := r.Header.Get("Proxy-Authorization"); strings.HasPrefix(h, "Basic ") {
		if raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(h[len("Basic "):])); err == nil {
			if _, pw, ok := strings.Cut(string(raw), ":"); ok {
				return pw
			}
		}
	}
	return ""
}

// IdentifyRequest resolves the sandbox behind a request, by its identity token
// when it carries one and by source address otherwise.
func (s *Store) IdentifyRequest(r *http.Request) (*Sandbox, error) {
	return s.identifySandbox(r.RemoteAddr, RequestIdentityToken(r))
}

func (s *Store) ResolveSandboxFromRequest(r *http.Request) (*Sandbox, error) {
	return s.IdentifyRequest(r)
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
