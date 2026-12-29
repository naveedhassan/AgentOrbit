package connectors

import (
	"bytes"
	"context"
	"database/sql"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

var testKey = bytes.Repeat([]byte{7}, 32)

// newTestDB opens an in-memory SQLite database shaped like the
// orchestrator's: one connection, foreign keys on, the users and credentials
// tables package internal creates, then Migrate.
func newTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	for _, q := range []string{
		`PRAGMA foreign_keys = ON`,
		`CREATE TABLE users (id TEXT PRIMARY KEY, username TEXT)`,
		`CREATE TABLE credentials (
			service_name TEXT PRIMARY KEY, auth_type TEXT NOT NULL, encrypted_token BLOB NOT NULL,
			allowed_templates TEXT NOT NULL DEFAULT '[]', scopes TEXT DEFAULT '',
			created_at TEXT NOT NULL, updated_at TEXT NOT NULL)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db); err != nil { // additive: safe to run twice
		t.Fatalf("second migrate: %v", err)
	}
	return db
}

func newTestStore(t *testing.T) (*Store, *sql.DB) {
	t.Helper()
	db := newTestDB(t)
	return NewStore(db, testKey), db
}

func addUser(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO users (id) VALUES (?)`, id); err != nil {
		t.Fatal(err)
	}
}

func addServer(t *testing.T, s *Store, name, auth string) {
	t.Helper()
	if err := s.PutServer(context.Background(), Server{Name: name, URL: "https://" + name + ".example/mcp", AuthType: auth}); err != nil {
		t.Fatal(err)
	}
}

func countConns(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM mcp_connections`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestStoreServerRoundTrip(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	in := Server{Name: "docs", DisplayName: "Docs", URL: "https://docs.example/mcp", AuthType: AuthBearer,
		Headers: map[string]string{"X-A": "1"}, TokenHelp: TokenHelp{URL: "https://t", Scopes: []string{"read"}}}
	if err := s.PutServer(ctx, in); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetServer(ctx, "docs")
	if err != nil || got == nil {
		t.Fatalf("get: %v %v", got, err)
	}
	if got.DisplayName != "Docs" || got.Headers["X-A"] != "1" || got.TokenHelp.Scopes[0] != "read" || got.CreatedAt.IsZero() {
		t.Errorf("server = %+v", got)
	}
	if missing, err := s.GetServer(ctx, "nope"); missing != nil || err != nil {
		t.Errorf("missing server = %v %v", missing, err)
	}
	list, err := s.ListServers(ctx)
	if err != nil || len(list) != 1 {
		t.Errorf("list = %v %v", list, err)
	}
}

func TestStoreOneConnectionPerOwner(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	addServer(t, s, "gh", AuthBearer)
	addUser(t, db, "u1")

	a, err := s.PutConnection(ctx, "gh", "u1", "tok-1", "@one")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.PutConnection(ctx, "gh", "u1", "tok-2", "@one")
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != b.ID {
		t.Errorf("replacing a token made a new connection: %s vs %s", a.ID, b.ID)
	}
	if _, err := s.PutConnection(ctx, "gh", "", "shared-1", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutConnection(ctx, "gh", "", "shared-2", ""); err != nil {
		t.Fatal(err)
	}
	if n := countConns(t, db); n != 2 {
		t.Errorf("connections = %d, want 2 (one personal, one shared)", n)
	}

	// The index itself refuses a second shared or a second personal row.
	now := time.Now().UTC().Format(timeFormat)
	for i, user := range []any{nil, "u1"} {
		if _, err := db.Exec(`INSERT INTO mcp_connections (id, server, user_id, encrypted_token, created_at, updated_at) VALUES (?, 'gh', ?, x'00', ?, ?)`,
			"dup-"+string(rune('a'+i)), user, now, now); err == nil {
			t.Errorf("duplicate connection for owner %v was accepted", user)
		}
	}

	_, tok, err := s.connectionWithToken(ctx, "gh", "")
	if err != nil || tok != "shared-2" {
		t.Errorf("shared token = %q %v", tok, err)
	}
	if err := s.DeleteConnection(ctx, "gh", ""); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.GetConnection(ctx, "gh", ""); c != nil {
		t.Errorf("shared connection still there: %+v", c)
	}
	if c, _ := s.GetConnection(ctx, "gh", "u1"); c == nil {
		t.Error("deleting the shared connection removed the personal one")
	}
}

func TestStoreCascadeDeletes(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	addServer(t, s, "gh", AuthBearer)
	addServer(t, s, "docs", AuthBearer)
	addUser(t, db, "u1")
	addUser(t, db, "u2")
	for _, c := range []struct{ server, user string }{{"gh", "u1"}, {"gh", "u2"}, {"gh", ""}, {"docs", "u1"}} {
		if _, err := s.PutConnection(ctx, c.server, c.user, "t", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteServer(ctx, "gh"); err != nil {
		t.Fatal(err)
	}
	if n := countConns(t, db); n != 1 {
		t.Errorf("after deleting server: %d connections, want 1", n)
	}
	if _, err := db.Exec(`DELETE FROM users WHERE id = 'u1'`); err != nil {
		t.Fatal(err)
	}
	if n := countConns(t, db); n != 0 {
		t.Errorf("after deleting user: %d connections, want 0", n)
	}
}

func TestStoreTokenIsEncrypted(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	addServer(t, s, "gh", AuthBearer)
	if _, err := s.PutConnection(ctx, "gh", "", "ghp_secret", ""); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := db.QueryRow(`SELECT encrypted_token FROM mcp_connections`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("ghp_secret")) {
		t.Error("token stored in plain text")
	}
	if _, tok, err := s.connectionWithToken(ctx, "gh", ""); err != nil || tok != "ghp_secret" {
		t.Errorf("round trip = %q %v", tok, err)
	}
	wrong := NewStore(db, bytes.Repeat([]byte{8}, 32))
	if _, _, err := wrong.connectionWithToken(ctx, "gh", ""); err == nil {
		t.Error("decrypting with the wrong key succeeded")
	}
}

func TestStoreMarkUsedAndFailing(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	clock := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }
	addServer(t, s, "gh", AuthBearer)
	c, err := s.PutConnection(ctx, "gh", "", "t", "")
	if err != nil {
		t.Fatal(err)
	}
	get := func() *Connection {
		t.Helper()
		got, err := s.GetConnection(ctx, "gh", "")
		if err != nil || got == nil {
			t.Fatalf("get: %v", err)
		}
		return got
	}

	if err := s.MarkUsed(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if got := get(); !got.LastUsedAt.Equal(clock) {
		t.Errorf("last used = %v, want %v", got.LastUsedAt, clock)
	}
	clock = clock.Add(30 * time.Second)
	s.MarkUsed(ctx, c.ID)
	if got := get(); got.LastUsedAt.Equal(clock) {
		t.Error("last_used_at written twice within a minute")
	}
	clock = clock.Add(31 * time.Second)
	s.MarkUsed(ctx, c.ID)
	if got := get(); !got.LastUsedAt.Equal(clock) {
		t.Errorf("last used = %v, want %v after a minute", got.LastUsedAt, clock)
	}

	if err := s.MarkFailing(ctx, c.ID, "upstream answered 401"); err != nil {
		t.Fatal(err)
	}
	if got := get(); got.Status != StatusFailing || got.LastError != "upstream answered 401" {
		t.Errorf("after failure: %+v", got)
	}
	clock = clock.Add(time.Second) // within the minute: a failing connection recovers at once
	s.MarkUsed(ctx, c.ID)
	if got := get(); got.Status != StatusConnected || got.LastError != "" {
		t.Errorf("after success: %+v", got)
	}
}

func TestEnsureServerKeepsBuiltIn(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	if err := SeedBuiltins(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureServer(ctx, GitHub, "https://ghe.example/mcp", AuthNone); err != nil {
		t.Fatal(err)
	}
	gh, _ := s.GetServer(ctx, GitHub)
	if gh.URL != "https://ghe.example/mcp" || gh.AuthType != AuthBearer || !gh.BuiltIn || gh.Headers["X-MCP-Toolsets"] == "" {
		t.Errorf("github = %+v", gh)
	}
	if err := s.EnsureServer(ctx, "nourl", "", AuthBearer); err == nil {
		t.Error("new server without a URL accepted")
	}
}
