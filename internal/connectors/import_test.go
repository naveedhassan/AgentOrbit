package connectors

import (
	"context"
	"database/sql"
	"testing"
)

func addCredential(t *testing.T, db *sql.DB, name, auth, token, scopes string) {
	t.Helper()
	enc, err := EncryptToken([]byte(token), testKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO credentials (service_name, auth_type, encrypted_token, allowed_templates, scopes, created_at, updated_at)
		VALUES (?, ?, ?, '["*"]', ?, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`, name, auth, enc, scopes); err != nil {
		t.Fatal(err)
	}
}

func credentialNames(t *testing.T, db *sql.DB) map[string]bool {
	t.Helper()
	rows, err := db.Query(`SELECT service_name FROM credentials`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		rows.Scan(&n)
		out[n] = true
	}
	return out
}

func TestImportCredentials(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	addCredential(t, db, "docs", "Bearer", "docs-tok", `{"base_url":"https://docs.example/mcp"}`)
	addCredential(t, db, "basic", "Basic", "dXNlcjpwdw==", `{"base_url":"https://basic.example/mcp"}`)
	addCredential(t, db, "keyed", "APIKey", "k-123", `{"base_url":"https://keyed.example/mcp"}`)
	addCredential(t, db, "public", "None", "", `{"base_url":"https://public.example/mcp"}`)
	addCredential(t, db, "github", "None", " ghp_abc\n", "") // stored for git, no base_url
	addCredential(t, db, "registry-secret", "None", "user:pw", "")
	addCredential(t, db, "host:b1", "None", "ssh-key", `{"base_url":"https://not-an-mcp.example"}`)

	n, err := ImportCredentials(ctx, db, testKey)
	if err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Errorf("imported %d, want 5", n)
	}

	left := credentialNames(t, db)
	if len(left) != 2 || !left["registry-secret"] || !left["host:b1"] {
		t.Errorf("credentials left = %v, want only the registry secret and the host row", left)
	}

	for name, want := range map[string]struct{ url, auth, token string }{
		"docs":   {"https://docs.example/mcp", AuthBearer, "docs-tok"},
		"basic":  {"https://basic.example/mcp", AuthBasic, "dXNlcjpwdw=="},
		"keyed":  {"https://keyed.example/mcp", AuthAPIKey, "k-123"},
		"github": {GitHubServer().URL, AuthBearer, "ghp_abc"},
	} {
		srv, err := s.GetServer(ctx, name)
		if err != nil || srv == nil {
			t.Fatalf("%s: server %v %v", name, srv, err)
		}
		if srv.URL != want.url || srv.AuthType != want.auth {
			t.Errorf("%s: server = %s %s, want %s %s", name, srv.URL, srv.AuthType, want.url, want.auth)
		}
		_, tok, err := s.connectionWithToken(ctx, name, "")
		if err != nil || tok != want.token {
			t.Errorf("%s: shared token = %q %v, want %q", name, tok, err, want.token)
		}
	}
	gh, _ := s.GetServer(ctx, GitHub)
	if !gh.BuiltIn || gh.Headers["X-MCP-Toolsets"] != "repos,issues,pull_requests,context" {
		t.Errorf("github lost its built-in settings: %+v", gh)
	}
	pub, _ := s.GetServer(ctx, "public")
	if pub == nil || pub.AuthType != AuthNone {
		t.Errorf("public = %+v", pub)
	}
	if c, _ := s.GetConnection(ctx, "public", ""); c != nil {
		t.Errorf("a server without sign-in got a connection: %+v", c)
	}
	if srv, _ := s.GetServer(ctx, "registry-secret"); srv != nil {
		t.Error("registry secret became a catalog entry")
	}
	if srv, _ := s.GetServer(ctx, "host:b1"); srv != nil {
		t.Error("host credential became a catalog entry")
	}

	// Idempotent: a second run (every start) imports nothing and changes nothing.
	conns := countConns(t, db)
	n, err = ImportCredentials(ctx, db, testKey)
	if err != nil || n != 0 {
		t.Errorf("second import = %d %v", n, err)
	}
	if got := countConns(t, db); got != conns {
		t.Errorf("connections %d → %d on second import", conns, got)
	}
}

func TestImportGitHubWithBaseURLAndExistingShared(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	if err := SeedBuiltins(ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutConnection(ctx, GitHub, "", "old", ""); err != nil {
		t.Fatal(err)
	}
	addCredential(t, db, "github", "Bearer", "new", `{"base_url":"https://ghe.example/mcp"}`)
	if _, err := ImportCredentials(ctx, db, testKey); err != nil {
		t.Fatal(err)
	}
	gh, _ := s.GetServer(ctx, GitHub)
	if gh.URL != "https://ghe.example/mcp" {
		t.Errorf("url = %s", gh.URL)
	}
	if _, tok, _ := s.connectionWithToken(ctx, GitHub, ""); tok != "new" {
		t.Errorf("shared token = %q, want the imported one", tok)
	}
	if countConns(t, db) != 1 {
		t.Error("import added a second shared connection")
	}
}

func TestImportLeavesUndecryptableRows(t *testing.T) {
	_, db := newTestStore(t)
	addCredential(t, db, "docs", "Bearer", "tok", `{"base_url":"https://docs.example/mcp"}`)
	other := make([]byte, 32)
	n, err := ImportCredentials(context.Background(), db, other)
	if err == nil || n != 0 {
		t.Errorf("import with the wrong key = %d %v", n, err)
	}
	if !credentialNames(t, db)["docs"] {
		t.Error("row deleted although it was not imported")
	}
}

func TestSeedBuiltinsAndPublic(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	if err := SeedBuiltins(ctx, db); err != nil {
		t.Fatal(err)
	}
	gh, _ := s.GetServer(ctx, GitHub)
	want := GitHubServer()
	if gh == nil || gh.URL != want.URL || gh.AuthType != AuthBearer || !gh.BuiltIn ||
		gh.Headers["X-MCP-Toolsets"] != "repos,issues,pull_requests,context" ||
		gh.TokenHelp.URL != want.TokenHelp.URL || len(gh.TokenHelp.Scopes) != 2 {
		t.Fatalf("github = %+v", gh)
	}
	// An admin's edit survives the next start.
	gh.URL = "https://ghe.example/mcp"
	if err := s.PutServer(ctx, *gh); err != nil {
		t.Fatal(err)
	}
	SeedBuiltins(ctx, db)
	if gh, _ = s.GetServer(ctx, GitHub); gh.URL != "https://ghe.example/mcp" {
		t.Errorf("seed overwrote the edited URL: %s", gh.URL)
	}

	if added, err := SeedPublic(ctx, db, "ctx7", "https://mcp.context7.com/mcp"); !added || err != nil {
		t.Errorf("seed public = %v %v", added, err)
	}
	if added, _ := SeedPublic(ctx, db, "ctx7", "https://elsewhere.example/mcp"); added {
		t.Error("seed public replaced an existing entry")
	}
	if added, _ := SeedPublic(ctx, db, "loop", "http://orchestrator:8080/mcp-proxy/loop/sse"); added {
		t.Error("seeded an entry that points at the proxy itself")
	}
	srv, _ := s.GetServer(ctx, "ctx7")
	if srv == nil || srv.AuthType != AuthNone || srv.URL != "https://mcp.context7.com/mcp" {
		t.Errorf("ctx7 = %+v", srv)
	}
}
