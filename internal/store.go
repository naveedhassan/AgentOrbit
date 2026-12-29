package internal

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"agentorbit/internal/connectors"

	_ "modernc.org/sqlite"
)

const timeFormat = time.RFC3339

type Store struct {
	db       *sql.DB
	identify func(remoteAddr, token string) (SandboxRef, bool)
	// secretKey (the credential master key) seals secrets stored in rows,
	// such as webhook automation signing secrets. nil: stored as plain text.
	secretKey []byte
}

func NewStore(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("sql open: %w", err)
	}

	db.SetMaxOpenConns(1)

	if _, err := db.Exec("PRAGMA journal_mode = WAL"); err != nil {
		return nil, fmt.Errorf("wal pragma: %w", err)
	}
	if _, err := db.Exec("PRAGMA synchronous = FULL"); err != nil {
		return nil, fmt.Errorf("sync pragma: %w", err)
	}
	if _, err := db.Exec("PRAGMA wal_autocheckpoint = 1000"); err != nil {
		return nil, fmt.Errorf("checkpoint pragma: %w", err)
	}
	if _, err := db.Exec("PRAGMA foreign_keys = ON"); err != nil {
		return nil, fmt.Errorf("fk pragma: %w", err)
	}

	s := &Store{db: db}
	if err := s.createTables(); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

func (s *Store) Begin() (*sql.Tx, error) {
	return s.db.Begin()
}

func (s *Store) Close() error {
	s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	return s.db.Close()
}

func (s *Store) DB() *sql.DB {
	return s.db
}

func (s *Store) Checkpoint() {
	s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
}

func (s *Store) createTables() error {
	ddl := `
	CREATE TABLE IF NOT EXISTS users (
		id            TEXT PRIMARY KEY,
		session_token TEXT NOT NULL UNIQUE,
		created_at    TEXT NOT NULL
	);

	CREATE TABLE IF NOT EXISTS sessions (
		token      TEXT PRIMARY KEY,
		user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		created_at TEXT NOT NULL,
		expires_at TEXT NOT NULL
	);

	CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id);

	CREATE TABLE IF NOT EXISTS sandboxes (
		id            TEXT PRIMARY KEY,
		user_id       TEXT REFERENCES users(id),
		subdomain     TEXT NOT NULL UNIQUE,
		container_id  TEXT,
		template_id   TEXT NOT NULL,
		password      TEXT NOT NULL,
		status        TEXT NOT NULL DEFAULT 'creating',
		last_active   TEXT NOT NULL,
		created_at    TEXT NOT NULL
	);

	CREATE INDEX IF NOT EXISTS idx_sandbox_user   ON sandboxes(user_id);
	CREATE INDEX IF NOT EXISTS idx_sandbox_status ON sandboxes(status);

	CREATE TABLE IF NOT EXISTS executions (
		id              TEXT PRIMARY KEY,
		event_id        TEXT NOT NULL UNIQUE,
		trigger_type    TEXT NOT NULL,
		trigger_source  TEXT NOT NULL,
		template_id     TEXT NOT NULL,
		state           TEXT NOT NULL DEFAULT 'received',
		attempt         INTEGER NOT NULL DEFAULT 1,
		max_attempts    INTEGER NOT NULL DEFAULT 3,
		sandbox_id      TEXT REFERENCES sandboxes(id) ON DELETE SET NULL,
		session_id      TEXT,
		params          TEXT,
		raw_event       TEXT,
		pending_action  TEXT,
		review_decision TEXT,
		confidence      REAL,
		output          TEXT,
		chat_log        TEXT,
		artifacts       TEXT,
		error           TEXT,
		created_at      TEXT NOT NULL,
		updated_at      TEXT NOT NULL,
		started_at      TEXT,
		completed_at    TEXT,
		next_retry_at   TEXT
	);

	CREATE INDEX IF NOT EXISTS idx_exec_state    ON executions(state);
	CREATE INDEX IF NOT EXISTS idx_exec_retry    ON executions(next_retry_at) WHERE state = 'retrying';
	CREATE INDEX IF NOT EXISTS idx_exec_sandbox  ON executions(sandbox_id);

	CREATE TABLE IF NOT EXISTS state_log (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		execution_id  TEXT NOT NULL REFERENCES executions(id),
		from_state    TEXT NOT NULL,
		to_state      TEXT NOT NULL,
		reason        TEXT,
		timestamp     TEXT NOT NULL
	);

	CREATE INDEX IF NOT EXISTS idx_state_log_exec ON state_log(execution_id);

	CREATE TABLE IF NOT EXISTS proxy_audit_log (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		execution_id  TEXT NOT NULL,
		sandbox_id    TEXT NOT NULL,
		service       TEXT NOT NULL,
		tool          TEXT NOT NULL,
		timestamp     TEXT NOT NULL
	);

	CREATE INDEX IF NOT EXISTS idx_proxy_audit_exec ON proxy_audit_log(execution_id);
	CREATE INDEX IF NOT EXISTS idx_proxy_audit_ts  ON proxy_audit_log(timestamp);

	CREATE TABLE IF NOT EXISTS credentials (
		service_name     TEXT PRIMARY KEY,
		auth_type        TEXT NOT NULL,
		encrypted_token  BLOB NOT NULL,
		allowed_templates TEXT NOT NULL DEFAULT '[]',
		scopes           TEXT DEFAULT '',
		created_at       TEXT NOT NULL,
		updated_at       TEXT NOT NULL
	);

	CREATE TABLE IF NOT EXISTS triggers (
		id               TEXT PRIMARY KEY,
		source           TEXT NOT NULL,
		template_id      TEXT NOT NULL,
		event_filter     TEXT DEFAULT '',
		webhook_secret   BLOB,
		param_extractors TEXT DEFAULT '',
		cron_expr        TEXT DEFAULT '',
		enabled          INTEGER DEFAULT 1,
		created_at       TEXT NOT NULL,
		updated_at       TEXT NOT NULL
	);

	CREATE INDEX IF NOT EXISTS idx_triggers_source ON triggers(source);
	CREATE INDEX IF NOT EXISTS idx_triggers_template ON triggers(template_id);

	CREATE INDEX IF NOT EXISTS idx_exec_delivery_retry
		ON executions(next_retry_at)
		WHERE state = 'delivery_retrying';

	CREATE INDEX IF NOT EXISTS idx_exec_awaiting_approval
		ON executions(updated_at)
		WHERE state = 'awaiting_approval';

	CREATE TABLE IF NOT EXISTS metrics (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		execution_id  TEXT NOT NULL,
		template_id   TEXT NOT NULL,
		metric_name   TEXT NOT NULL,
		metric_value  REAL NOT NULL,
		recorded_at   TEXT NOT NULL
	);

	CREATE INDEX IF NOT EXISTS idx_metrics_template ON metrics(template_id, metric_name, recorded_at);
	CREATE INDEX IF NOT EXISTS idx_metrics_exec ON metrics(execution_id);
	`
	if _, err := s.db.Exec(ddl); err != nil {
		return err
	}

	var count int
	s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('executions') WHERE name='chat_log'").Scan(&count)
	if count == 0 {
		if _, err := s.db.Exec("ALTER TABLE executions ADD COLUMN chat_log TEXT"); err != nil {
			return fmt.Errorf("add chat_log column: %w", err)
		}
	}

	s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('sandboxes') WHERE name='container_ip'").Scan(&count)
	if count == 0 {
		if _, err := s.db.Exec("ALTER TABLE sandboxes ADD COLUMN container_ip TEXT DEFAULT ''"); err != nil {
			return fmt.Errorf("add container_ip column: %w", err)
		}
	}

	s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('sandboxes') WHERE name='idle_until'").Scan(&count)
	if count == 0 {
		// Set when a turn ends and the container is kept for the template's
		// idle timeout; '' while in use or when it is not kept.
		if _, err := s.db.Exec("ALTER TABLE sandboxes ADD COLUMN idle_until TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("add idle_until column: %w", err)
		}
	}

	s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('executions') WHERE name='permission_id'").Scan(&count)
	if count == 0 {
		if _, err := s.db.Exec("ALTER TABLE executions ADD COLUMN permission_id TEXT DEFAULT ''"); err != nil {
			return fmt.Errorf("add permission_id column: %w", err)
		}
	}

	s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('executions') WHERE name='classification'").Scan(&count)
	if count == 0 {
		if _, err := s.db.Exec("ALTER TABLE executions ADD COLUMN classification TEXT DEFAULT ''"); err != nil {
			return fmt.Errorf("add classification column: %w", err)
		}
	}

	s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('executions') WHERE name='priority'").Scan(&count)
	if count == 0 {
		if _, err := s.db.Exec("ALTER TABLE executions ADD COLUMN priority TEXT DEFAULT 'medium'"); err != nil {
			return fmt.Errorf("add priority column: %w", err)
		}
	}

	s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('executions') WHERE name='session_path'").Scan(&count)
	if count == 0 {
		if _, err := s.db.Exec("ALTER TABLE executions ADD COLUMN session_path TEXT DEFAULT ''"); err != nil {
			return fmt.Errorf("add session_path column: %w", err)
		}
	}

	s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('executions') WHERE name='conversation'").Scan(&count)
	if count == 0 {
		if _, err := s.db.Exec("ALTER TABLE executions ADD COLUMN conversation TEXT DEFAULT ''"); err != nil {
			return fmt.Errorf("add conversation column: %w", err)
		}
	}

	for _, col := range []string{"continuations", "continuation_cap"} {
		s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('executions') WHERE name=?", col).Scan(&count)
		if count == 0 {
			if _, err := s.db.Exec("ALTER TABLE executions ADD COLUMN " + col + " INTEGER NOT NULL DEFAULT 0"); err != nil {
				return fmt.Errorf("add %s column: %w", col, err)
			}
		}
	}

	// Local accounts (phase 4). Legacy anonymous user rows keep NULL username.
	for _, col := range []string{"username TEXT", "password_hash TEXT", "is_admin INTEGER NOT NULL DEFAULT 0"} {
		name := strings.Fields(col)[0]
		s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('users') WHERE name=?", name).Scan(&count)
		if count == 0 {
			if _, err := s.db.Exec("ALTER TABLE users ADD COLUMN " + col); err != nil {
				return fmt.Errorf("add users.%s column: %w", name, err)
			}
		}
	}
	if _, err := s.db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_users_username ON users(username)"); err != nil {
		return fmt.Errorf("users username index: %w", err)
	}

	// Per-user ownership of executions. Empty/NULL means system-owned
	// (webhook, cron).
	s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('executions') WHERE name='user_id'").Scan(&count)
	if count == 0 {
		if _, err := s.db.Exec("ALTER TABLE executions ADD COLUMN user_id TEXT REFERENCES users(id)"); err != nil {
			return fmt.Errorf("add executions.user_id column: %w", err)
		}
	}
	if _, err := s.db.Exec("CREATE INDEX IF NOT EXISTS idx_exec_user ON executions(user_id)"); err != nil {
		return fmt.Errorf("executions user index: %w", err)
	}

	if err := s.migrateWorkstreams(); err != nil {
		return err
	}
	if err := s.migratePRs(); err != nil {
		return err
	}
	if err := s.migrateHosts(); err != nil {
		return err
	}

	// MCP connectors: the catalog, connections, and which connection each
	// proxied call used.
	if err := connectors.Migrate(s.db); err != nil {
		return err
	}
	s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('proxy_audit_log') WHERE name='connection_id'").Scan(&count)
	if count == 0 {
		if _, err := s.db.Exec("ALTER TABLE proxy_audit_log ADD COLUMN connection_id TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("add proxy_audit_log.connection_id column: %w", err)
		}
	}

	return nil
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(timeFormat, s)
	return t
}
