// Package connectors holds the MCP server catalog (mcp_servers), the
// personal and shared connections to those servers (mcp_connections), and the
// one rule every caller uses to pick a connection: the caller's own, else the
// shared one, else none for servers without sign-in.
//
// Dependency direction: package internal imports connectors, never the
// reverse; connectors does not import internal/factory either. Callers
// describe who is asking with a Caller.
package connectors

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Auth types of a catalog server. Imported credentials may also carry basic
// and api_key; new servers use none or bearer (OAuth later).
const (
	AuthNone   = "none"
	AuthBearer = "bearer"
	AuthBasic  = "basic"
	AuthAPIKey = "api_key"
)

// Connection statuses.
const (
	StatusConnected = "connected"
	StatusFailing   = "failing"
)

// markUsedEvery bounds how often MarkUsed writes last_used_at for a healthy
// connection.
const markUsedEvery = time.Minute

const timeFormat = time.RFC3339

// TokenHelp tells a user where to create a token and which scopes to pick.
type TokenHelp struct {
	URL    string   `json:"url,omitempty"`
	Scopes []string `json:"scopes"` // always present in API views ([] when none)
}

// Server is one catalog entry.
type Server struct {
	Name        string            // what factories refer to; fixed after creation
	DisplayName string            //
	URL         string            // upstream MCP endpoint
	AuthType    string            // AuthNone | AuthBearer | AuthBasic | AuthAPIKey
	Headers     map[string]string // fixed, non-secret, sent on every call
	TokenHelp   TokenHelp         //
	BuiltIn     bool              // can't be removed (github)
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// Connection is a stored token for one server, owned by a user or shared
// (UserID ""). The token itself is never part of this struct.
type Connection struct {
	ID         string
	Server     string
	UserID     string // "" = shared
	Account    string // "@login", from the connection test
	Status     string // StatusConnected | StatusFailing
	LastError  string
	LastUsedAt time.Time // zero when never used
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Shared reports whether the connection is the server's shared one.
func (c *Connection) Shared() bool { return c.UserID == "" }

// Migrate creates the catalog and connection tables. It is additive and safe
// to run on every start. mcp_connections.user_id references users(id), which
// package internal creates.
func Migrate(db *sql.DB) error {
	_, err := db.Exec(`
	CREATE TABLE IF NOT EXISTS mcp_servers (
		name          TEXT PRIMARY KEY,
		display_name  TEXT NOT NULL,
		url           TEXT NOT NULL,
		auth_type     TEXT NOT NULL,
		headers       TEXT NOT NULL DEFAULT '{}',
		token_help    TEXT NOT NULL DEFAULT '{}',
		built_in      INTEGER NOT NULL DEFAULT 0,
		created_at    TEXT NOT NULL,
		updated_at    TEXT NOT NULL
	);

	CREATE TABLE IF NOT EXISTS mcp_connections (
		id              TEXT PRIMARY KEY,
		server          TEXT NOT NULL REFERENCES mcp_servers(name) ON DELETE CASCADE,
		user_id         TEXT REFERENCES users(id) ON DELETE CASCADE,
		encrypted_token BLOB NOT NULL,
		account         TEXT NOT NULL DEFAULT '',
		status          TEXT NOT NULL DEFAULT 'connected',
		last_error      TEXT NOT NULL DEFAULT '',
		last_used_at    TEXT,
		created_at      TEXT NOT NULL,
		updated_at      TEXT NOT NULL
	);

	CREATE UNIQUE INDEX IF NOT EXISTS mcp_conn_owner ON mcp_connections(server, IFNULL(user_id, ''));
	CREATE INDEX IF NOT EXISTS mcp_conn_user ON mcp_connections(user_id);
	`)
	if err != nil {
		return fmt.Errorf("connectors migrate: %w", err)
	}
	return nil
}

// Store reads and writes the catalog and connections. Tokens are encrypted
// with key (CREDENTIAL_MASTER_KEY).
type Store struct {
	db  *sql.DB
	key []byte
	now func() time.Time
}

// NewStore returns a Store over db (already migrated).
func NewStore(db *sql.DB, key []byte) *Store {
	return &Store{db: db, key: key, now: func() time.Time { return time.Now().UTC() }}
}

func (s *Store) stamp() string { return s.now().UTC().Format(timeFormat) }

// queryer is what both *sql.DB and *sql.Tx offer. The orchestrator's DB has
// one connection, so code inside a transaction must use the tx only.
type queryer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

const serverCols = `name, display_name, url, auth_type, headers, token_help, built_in, created_at, updated_at`

func scanServer(sc interface{ Scan(...any) error }) (*Server, error) {
	var srv Server
	var headers, help, created, updated string
	var builtIn int
	if err := sc.Scan(&srv.Name, &srv.DisplayName, &srv.URL, &srv.AuthType, &headers, &help, &builtIn, &created, &updated); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(headers), &srv.Headers)
	_ = json.Unmarshal([]byte(help), &srv.TokenHelp)
	srv.BuiltIn = builtIn != 0
	srv.CreatedAt = parseTime(created)
	srv.UpdatedAt = parseTime(updated)
	return &srv, nil
}

// GetServer returns the catalog entry, or nil when there is none.
func (s *Store) GetServer(ctx context.Context, name string) (*Server, error) {
	return getServer(ctx, s.db, name)
}

func getServer(ctx context.Context, q queryer, name string) (*Server, error) {
	srv, err := scanServer(q.QueryRowContext(ctx, `SELECT `+serverCols+` FROM mcp_servers WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return srv, err
}

// ListServers returns the catalog sorted by name.
func (s *Store) ListServers(ctx context.Context) ([]Server, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+serverCols+` FROM mcp_servers ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Server
	for rows.Next() {
		srv, err := scanServer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *srv)
	}
	return out, rows.Err()
}

// PutServer creates a catalog entry or updates every editable field of an
// existing one. created_at and built_in are kept on update. Connections stay
// unless the URL moves to another origin: then every connection to the server
// is deleted (see Dropped).
func (s *Store) PutServer(ctx context.Context, srv Server) error {
	_, err := s.putServerTx(ctx, srv)
	return err
}

// Dropped lists the connections a server write deleted because its URL moved
// to another origin (scheme, host or port). Their tokens were made for the
// old server and are never sent to the new one: their owners connect again.
type Dropped struct {
	Users  []string // usernames whose personal connection was deleted, sorted
	Shared bool     // the shared connection was deleted
}

// Any reports whether a connection was deleted.
func (d Dropped) Any() bool { return d.Shared || len(d.Users) > 0 }

func (s *Store) putServerTx(ctx context.Context, srv Server) (Dropped, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Dropped{}, err
	}
	defer tx.Rollback()
	d, err := putServer(ctx, tx, srv, s.stamp())
	if err != nil {
		return Dropped{}, err
	}
	return d, tx.Commit()
}

func putServer(ctx context.Context, q queryer, srv Server, now string) (Dropped, error) {
	if srv.Name == "" {
		return Dropped{}, errors.New("server name required")
	}
	if srv.DisplayName == "" {
		srv.DisplayName = srv.Name
	}
	if srv.AuthType == "" {
		srv.AuthType = AuthNone
	}
	headers, help, err := marshalMeta(srv)
	if err != nil {
		return Dropped{}, err
	}
	var dropped Dropped
	existing, err := getServer(ctx, q, srv.Name)
	if err != nil {
		return Dropped{}, err
	}
	if existing != nil && !SameOrigin(existing.URL, srv.URL) {
		if dropped, err = dropConnections(ctx, q, srv.Name); err != nil {
			return Dropped{}, err
		}
	}
	builtIn := 0
	if srv.BuiltIn {
		builtIn = 1
	}
	_, err = q.ExecContext(ctx, `
		INSERT INTO mcp_servers (`+serverCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			display_name = excluded.display_name, url = excluded.url, auth_type = excluded.auth_type,
			headers = excluded.headers, token_help = excluded.token_help, updated_at = excluded.updated_at`,
		srv.Name, srv.DisplayName, srv.URL, srv.AuthType, headers, help, builtIn, now, now)
	return dropped, err
}

// dropConnections deletes every connection to server and says whose they were.
func dropConnections(ctx context.Context, q queryer, server string) (Dropped, error) {
	var d Dropped
	rows, err := q.QueryContext(ctx, `
		SELECT c.user_id IS NULL, COALESCE(u.username, c.user_id, '') FROM mcp_connections c
		LEFT JOIN users u ON u.id = c.user_id
		WHERE c.server = ? ORDER BY 2`, server)
	if err != nil {
		return Dropped{}, err
	}
	for rows.Next() {
		var shared bool
		var user string
		if err := rows.Scan(&shared, &user); err != nil {
			rows.Close()
			return Dropped{}, err
		}
		if shared {
			d.Shared = true
		} else {
			d.Users = append(d.Users, user)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Dropped{}, err
	}
	if _, err := q.ExecContext(ctx, `DELETE FROM mcp_connections WHERE server = ?`, server); err != nil {
		return Dropped{}, err
	}
	return d, nil
}

// insertServerIfAbsent adds srv unless an entry with its name exists. It
// reports whether it added one.
func insertServerIfAbsent(ctx context.Context, q queryer, srv Server, now string) (bool, error) {
	headers, help, err := marshalMeta(srv)
	if err != nil {
		return false, err
	}
	builtIn := 0
	if srv.BuiltIn {
		builtIn = 1
	}
	res, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO mcp_servers (`+serverCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		srv.Name, srv.DisplayName, srv.URL, srv.AuthType, headers, help, builtIn, now, now)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func marshalMeta(srv Server) (string, string, error) {
	h := srv.Headers
	if h == nil {
		h = map[string]string{}
	}
	headers, err := json.Marshal(h)
	if err != nil {
		return "", "", err
	}
	help, err := json.Marshal(srv.TokenHelp)
	if err != nil {
		return "", "", err
	}
	return string(headers), string(help), nil
}

// EnsureServer makes sure a catalog entry named name exists. A new entry gets
// url and authType; an existing one gets url when url is not empty, and
// authType unless it is built in (GitHub stays bearer). Used by the
// credentials import and cmd/seed-credential.
func (s *Store) EnsureServer(ctx context.Context, name, url, authType string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := ensureServer(ctx, tx, name, url, authType, s.stamp()); err != nil {
		return err
	}
	return tx.Commit()
}

func ensureServer(ctx context.Context, q queryer, name, url, authType, now string) error {
	existing, err := getServer(ctx, q, name)
	if err != nil {
		return err
	}
	if existing == nil {
		if url == "" {
			return fmt.Errorf("server %s: no URL", name)
		}
		_, err := putServer(ctx, q, Server{Name: name, URL: url, AuthType: authType}, now)
		return err
	}
	if url != "" {
		existing.URL = url
	}
	if !existing.BuiltIn && authType != "" {
		existing.AuthType = authType
	}
	_, err = putServer(ctx, q, *existing, now)
	return err
}

// DeleteServer removes a catalog entry and, by cascade, its connections,
// built in or not. The admin API uses RemoveServer, which keeps built-ins.
func (s *Store) DeleteServer(ctx context.Context, name string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM mcp_servers WHERE name = ?`, name)
	return err
}

// ---- connections ----

const connCols = `id, server, user_id, account, status, last_error, last_used_at, created_at, updated_at`

func scanConn(sc interface{ Scan(...any) error }, extra ...any) (*Connection, error) {
	var c Connection
	var user, lastUsed sql.NullString
	var created, updated string
	dest := append([]any{&c.ID, &c.Server, &user, &c.Account, &c.Status, &c.LastError, &lastUsed, &created, &updated}, extra...)
	if err := sc.Scan(dest...); err != nil {
		return nil, err
	}
	c.UserID = user.String
	if lastUsed.Valid {
		c.LastUsedAt = parseTime(lastUsed.String)
	}
	c.CreatedAt = parseTime(created)
	c.UpdatedAt = parseTime(updated)
	return &c, nil
}

// ownerClause matches the connection of userID ("" = the shared one).
func ownerClause(userID string) (string, []any) {
	if userID == "" {
		return "user_id IS NULL", nil
	}
	return "user_id = ?", []any{userID}
}

// GetConnection returns userID's connection to server ("" = the shared one),
// or nil when there is none.
func (s *Store) GetConnection(ctx context.Context, server, userID string) (*Connection, error) {
	c, _, err := s.connectionWithToken(ctx, server, userID)
	return c, err
}

// ConnectionWithToken is GetConnection plus the decrypted token, for code
// that must call the server with it (the connection test). Never return the
// token to a client.
func (s *Store) ConnectionWithToken(ctx context.Context, server, userID string) (*Connection, string, error) {
	return s.connectionWithToken(ctx, server, userID)
}

// connectionWithToken is GetConnection plus the decrypted token.
func (s *Store) connectionWithToken(ctx context.Context, server, userID string) (*Connection, string, error) {
	where, args := ownerClause(userID)
	var enc []byte
	c, err := scanConn(s.db.QueryRowContext(ctx,
		`SELECT `+connCols+`, encrypted_token FROM mcp_connections WHERE server = ? AND `+where,
		append([]any{server}, args...)...), &enc)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	tok, err := DecryptToken(enc, s.key)
	if err != nil {
		return nil, "", fmt.Errorf("decrypt %s connection: %w", server, err)
	}
	return c, string(tok), nil
}

// ListConnections returns every connection to server, shared first.
func (s *Store) ListConnections(ctx context.Context, server string) ([]Connection, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+connCols+` FROM mcp_connections WHERE server = ? ORDER BY user_id IS NOT NULL, user_id`, server)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Connection
	for rows.Next() {
		c, err := scanConn(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// ListConnectionsFor returns userID's own connections and every shared
// one, sorted by server, shared first. Tokens are not read.
func (s *Store) ListConnectionsFor(ctx context.Context, userID string) ([]Connection, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+connCols+` FROM mcp_connections WHERE user_id IS NULL OR user_id = ?
		 ORDER BY server, user_id IS NOT NULL`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Connection
	for rows.Next() {
		c, err := scanConn(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// PutConnection stores token as userID's connection to server ("" = shared),
// replacing an existing one. The connection is marked connected.
func (s *Store) PutConnection(ctx context.Context, server, userID, token, account string) (*Connection, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	id, err := putConnection(ctx, tx, s.key, server, userID, token, account, s.stamp())
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	c, err := scanConn(s.db.QueryRowContext(ctx, `SELECT `+connCols+` FROM mcp_connections WHERE id = ?`, id))
	if err != nil {
		return nil, err
	}
	return c, nil
}

func putConnection(ctx context.Context, q queryer, key []byte, server, userID, token, account, now string) (string, error) {
	enc, err := EncryptToken([]byte(token), key)
	if err != nil {
		return "", fmt.Errorf("encrypt token: %w", err)
	}
	where, args := ownerClause(userID)
	var id string
	err = q.QueryRowContext(ctx, `SELECT id FROM mcp_connections WHERE server = ? AND `+where, append([]any{server}, args...)...).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		id = uuid.NewString()
		var user any
		if userID != "" {
			user = userID
		}
		_, err = q.ExecContext(ctx, `
			INSERT INTO mcp_connections (id, server, user_id, encrypted_token, account, status, last_error, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, '', ?, ?)`,
			id, server, user, enc, account, StatusConnected, now, now)
	case err == nil:
		_, err = q.ExecContext(ctx, `
			UPDATE mcp_connections SET encrypted_token = ?, account = ?, status = ?, last_error = '', updated_at = ?
			WHERE id = ?`, enc, account, StatusConnected, now, id)
	}
	if err != nil {
		return "", err
	}
	return id, nil
}

// DeleteConnection removes userID's connection to server ("" = shared).
func (s *Store) DeleteConnection(ctx context.Context, server, userID string) error {
	where, args := ownerClause(userID)
	_, err := s.db.ExecContext(ctx, `DELETE FROM mcp_connections WHERE server = ? AND `+where, append([]any{server}, args...)...)
	return err
}

// MarkUsed records a successful call through connection id. It writes at
// most once a minute for a healthy connection, and at once for a failing
// one, which becomes connected again.
func (s *Store) MarkUsed(ctx context.Context, id string) error {
	now := s.now().UTC()
	cutoff := now.Add(-markUsedEvery).Format(timeFormat)
	_, err := s.db.ExecContext(ctx, `
		UPDATE mcp_connections SET last_used_at = ?, status = ?, last_error = ''
		WHERE id = ? AND (status != ? OR last_used_at IS NULL OR last_used_at <= ?)`,
		now.Format(timeFormat), StatusConnected, id, StatusConnected, cutoff)
	return err
}

// MarkFailing records that the upstream refused connection id's token.
func (s *Store) MarkFailing(ctx context.Context, id, reason string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE mcp_connections SET status = ?, last_error = ?, updated_at = ? WHERE id = ?`,
		StatusFailing, reason, s.stamp(), id)
	return err
}

// RecordTest stores the outcome of testing connection id: connected with
// account (kept when account is ""), or failing with reason.
func (s *Store) RecordTest(ctx context.Context, id, account, reason string) error {
	if reason != "" {
		return s.MarkFailing(ctx, id, reason)
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE mcp_connections SET status = ?, last_error = '', account = CASE WHEN ? = '' THEN account ELSE ? END, updated_at = ?
		WHERE id = ?`, StatusConnected, account, account, s.stamp(), id)
	return err
}

// Username returns the username of userID, or "" when it has none or it
// can't be read. Messages use it to say whose connection is missing.
func (s *Store) Username(ctx context.Context, userID string) string {
	if userID == "" {
		return ""
	}
	var name sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT username FROM users WHERE id = ?`, userID).Scan(&name); err != nil {
		return ""
	}
	return name.String
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(timeFormat, s)
	return t
}
