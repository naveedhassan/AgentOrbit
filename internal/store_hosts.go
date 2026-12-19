package internal

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Host kinds. Kubernetes would be another kind with its own ContainerRuntime.
const (
	HostKindLocal     = "local"
	HostKindDockerSSH = "docker-ssh"
	HostKindDockerTLS = "docker-tls"
)

// Host statuses. Only an active host receives new placements; a draining host
// keeps what it runs; offline is set by the health check.
const (
	HostActive   = "active"
	HostDraining = "draining"
	HostDisabled = "disabled"
	HostOffline  = "offline"
)

// LocalHostID is the default host: the orchestrator's own Docker daemon.
const LocalHostID = "local"

// ErrHostNotFound is returned for an unknown host id.
var ErrHostNotFound = errors.New("host not found")

// HostOptions are non-secret settings of a host. Credentials (SSH key, TLS
// material) never live here or in the hosts table: they are in the credential
// store under HostCredentialService(id).
type HostOptions struct {
	// ProxyURL is the base URL of the orchestrator as reachable from sandboxes
	// on this host (set by the operator, e.g. a VPN address, or by a Tunnel).
	ProxyURL string `json:"proxy_url,omitempty"`
	// EgressProxyURL is the egress proxy as reachable from this host.
	EgressProxyURL string `json:"egress_proxy_url,omitempty"`
	// DockerSocket is the unix socket path for docker-ssh hosts.
	DockerSocket string `json:"docker_socket,omitempty"`
	// Image overrides the sandbox image name on this host.
	Image string `json:"image,omitempty"`
	// BindIP is the address the sandbox's agent port is published on. A remote
	// host must set it (a private or VPN address): the agent port speaks plain
	// HTTP with the agent password.
	BindIP string `json:"bind_ip,omitempty"`
	// AllowWorkstreams lets workstream executions run on this remote host. It is
	// off by default because a remote host mounts no /home/agent/shared.
	AllowWorkstreams bool `json:"allow_workstreams,omitempty"`
}

// Host is one place sandboxes can run. It is runtime-agnostic: Kind picks the
// ContainerRuntime implementation in the HostRegistry's factory.
type Host struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Kind      string            `json:"kind"`
	Endpoint  string            `json:"endpoint"`
	Labels    map[string]string `json:"labels"`
	Capacity  int               `json:"capacity"` // max concurrent sandboxes; 0 = unlimited
	Status    string            `json:"status"`
	Options   HostOptions       `json:"options"`
	CreatedAt time.Time         `json:"created_at"`
}

// HostCredentialService is the credential-store name of a host's credential.
func HostCredentialService(id string) string { return "host:" + id }

// IsHostCredential reports whether a credential-store service name belongs to
// a host. Those credentials are never served to sandboxes or the credentials API.
func IsHostCredential(service string) bool { return strings.HasPrefix(service, "host:") }

func (s *Store) migrateHosts() error {
	if _, err := s.db.Exec(`
	CREATE TABLE IF NOT EXISTS hosts (
		id         TEXT PRIMARY KEY,
		name       TEXT NOT NULL UNIQUE,
		kind       TEXT NOT NULL,
		endpoint   TEXT NOT NULL DEFAULT '',
		labels     TEXT NOT NULL DEFAULT '{}',
		capacity   INTEGER NOT NULL DEFAULT 0,
		status     TEXT NOT NULL DEFAULT 'active',
		options    TEXT NOT NULL DEFAULT '{}',
		created_at TEXT NOT NULL
	);
	CREATE TABLE IF NOT EXISTS host_settings (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	);`); err != nil {
		return fmt.Errorf("hosts tables: %w", err)
	}
	var n int
	s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('executions') WHERE name='host_id'").Scan(&n)
	if n == 0 {
		if _, err := s.db.Exec("ALTER TABLE executions ADD COLUMN host_id TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("add executions.host_id column: %w", err)
		}
	}
	if _, err := s.db.Exec("CREATE INDEX IF NOT EXISTS idx_exec_host ON executions(host_id)"); err != nil {
		return fmt.Errorf("executions host index: %w", err)
	}
	// The local Docker daemon is always a host, capacity unlimited by default.
	_, err := s.db.Exec(`INSERT OR IGNORE INTO hosts (id, name, kind, endpoint, labels, capacity, status, options, created_at)
		VALUES (?, 'local', ?, '', '{}', 0, 'active', '{}', ?)`, LocalHostID, HostKindLocal, now().Format(timeFormat))
	return err
}

const hostCols = `id, name, kind, endpoint, labels, capacity, status, options, created_at`

func scanHost(row scannable) (*Host, error) {
	var h Host
	var labels, options, created string
	if err := row.Scan(&h.ID, &h.Name, &h.Kind, &h.Endpoint, &labels, &h.Capacity, &h.Status, &options, &created); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	h.Labels = map[string]string{}
	json.Unmarshal([]byte(labels), &h.Labels)
	json.Unmarshal([]byte(options), &h.Options)
	h.CreatedAt = parseTime(created)
	return &h, nil
}

// GetHost returns nil, nil for an unknown id.
func (s *Store) GetHost(id string) (*Host, error) {
	return scanHost(s.db.QueryRow(`SELECT `+hostCols+` FROM hosts WHERE id = ?`, id))
}

// ListHosts returns every host, the local one first.
func (s *Store) ListHosts() ([]*Host, error) {
	rows, err := s.db.Query(`SELECT ` + hostCols + ` FROM hosts ORDER BY (id = 'local') DESC, created_at, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Host
	for rows.Next() {
		h, err := scanHost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// CreateHost inserts a validated host.
func (s *Store) CreateHost(h *Host) error {
	labels, _ := json.Marshal(h.Labels)
	opts, _ := json.Marshal(h.Options)
	_, err := s.db.Exec(`INSERT INTO hosts (`+hostCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		h.ID, h.Name, h.Kind, h.Endpoint, string(labels), h.Capacity, h.Status, string(opts), h.CreatedAt.Format(timeFormat))
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return fmt.Errorf("%w: a host named %q exists", ErrInvalidHost, h.Name)
	}
	return err
}

// UpdateHost rewrites the mutable fields of a host.
func (s *Store) UpdateHost(h *Host) error {
	labels, _ := json.Marshal(h.Labels)
	opts, _ := json.Marshal(h.Options)
	res, err := s.db.Exec(`UPDATE hosts SET name=?, endpoint=?, labels=?, capacity=?, status=?, options=? WHERE id=?`,
		h.Name, h.Endpoint, string(labels), h.Capacity, h.Status, string(opts), h.ID)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return fmt.Errorf("%w: a host named %q exists", ErrInvalidHost, h.Name)
		}
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrHostNotFound
	}
	return nil
}

// SetHostStatus changes only the status (the health check uses it).
func (s *Store) SetHostStatus(id, status string) error {
	_, err := s.db.Exec(`UPDATE hosts SET status = ? WHERE id = ?`, status, id)
	return err
}

// DeleteHost removes a host row.
func (s *Store) DeleteHost(id string) error {
	_, err := s.db.Exec(`DELETE FROM hosts WHERE id = ?`, id)
	return err
}

// hostLoadStates are the execution states that hold (or are about to take) a
// slot on their host: a queued row with a host_id is a reservation.
const hostLoadStates = `('queued','provisioning','executing','awaiting_approval','collecting')`

// HostLoad returns the number of slots in use per host id. A container kept
// idle after its turn (idle_until in the future) still holds its slot: it
// uses the host's memory until GC removes it.
func (s *Store) HostLoad() (map[string]int, error) {
	rows, err := s.db.Query(`SELECT host_id, COUNT(*) FROM executions
		WHERE host_id != '' AND (state IN `+hostLoadStates+`
		   OR sandbox_id IN (SELECT id FROM sandboxes WHERE idle_until > ?))
		GROUP BY host_id`, now().Format(timeFormat))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// ExecutionHost returns the host an execution is assigned to ("" if none).
func (s *Store) ExecutionHost(execID string) string {
	var id sql.NullString
	s.db.QueryRow(`SELECT host_id FROM executions WHERE id = ?`, execID).Scan(&id)
	return id.String
}

// SetExecutionHost persists the placement of an execution.
func (s *Store) SetExecutionHost(execID, hostID string) error {
	_, err := s.db.Exec(`UPDATE executions SET host_id = ? WHERE id = ?`, hostID, execID)
	return err
}

// ClearExecutionHost releases the placement of an execution that has no
// sandbox left (a queued retry may then be placed again).
func (s *Store) ClearExecutionHost(execID string) error { return s.SetExecutionHost(execID, "") }

// CountExecutionsOnHost counts executions of any state assigned to a host.
func (s *Store) CountExecutionsOnHost(hostID string) int {
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM executions WHERE host_id = ?`, hostID).Scan(&n)
	return n
}

// HostSetting reads a key of the host settings table ("" when unset).
func (s *Store) HostSetting(key string) string {
	var v string
	s.db.QueryRow(`SELECT value FROM host_settings WHERE key = ?`, key).Scan(&v)
	return v
}

// SetHostSetting writes a host setting.
func (s *Store) SetHostSetting(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO host_settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// ExecutionHostLabels returns the placement labels a workstream's settings ask
// for (settings.host_labels); nil for non-workstream executions.
func (s *Store) ExecutionHostLabels(execID string) map[string]string {
	wsID := s.ExecutionWorkstreamID(execID)
	if wsID == "" {
		return nil
	}
	raw, err := s.rawSettings(wsID)
	if err != nil {
		return nil
	}
	st, err := settingsFromMap(raw)
	if err != nil {
		return nil
	}
	return st.HostLabels
}

// GetSandboxByContainerID finds a sandbox row by its container name.
func (s *Store) GetSandboxByContainerID(name string) (*Sandbox, error) {
	return scanSandbox(s.db.QueryRow(
		`SELECT id, user_id, subdomain, container_id, container_ip, template_id, password, status, last_active, created_at, idle_until
		 FROM sandboxes WHERE container_id = ? ORDER BY created_at DESC LIMIT 1`, name))
}
