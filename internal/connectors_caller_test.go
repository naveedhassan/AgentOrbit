package internal

import (
	"context"
	"crypto/rand"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"agentorbit/internal/connectors"
)

// /api/credentials keeps non-MCP secrets only: MCP fields are ignored and a
// catalog server's name is refused.
func TestCredentialsAPIRefusesCatalogNamesAndIgnoresMCPFields(t *testing.T) {
	_, e, _ := newAuthServer(t)
	key := make([]byte, 32)
	rand.Read(key)
	creds := NewSQLiteCredentialStore(e.store.DB(), key)
	conns := connectors.NewStore(e.store.DB(), key)
	if err := connectors.SeedBuiltins(context.Background(), e.store.DB()); err != nil {
		t.Fatal(err)
	}
	s := NewServer(e.cfg, e.store, e.o, e.tmpls, nil, e.broker, NewMCPProxy(creds, conns, e.tmpls, e.store, nil, e.cfg), nil, nil, nil, nil, nil)

	w := do(s, "POST", "/api/credentials", "tok-admin", `{"service_name":"github","auth_type":"Bearer","token":"ghp"}`)
	if w.Code != http.StatusConflict {
		t.Errorf("POST github = %d %s, want 409", w.Code, w.Body)
	}
	if c, _ := creds.GetCredential("github"); c != nil {
		t.Error("a credential named after a connector was stored")
	}

	w = do(s, "POST", "/api/credentials", "tok-admin",
		`{"service_name":"regcred","auth_type":"None","token":"u:p","allowed_templates":["x"],"scopes":{"base_url":"https://mcp.example"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("POST regcred = %d %s", w.Code, w.Body)
	}
	c, err := creds.GetCredential("regcred")
	if err != nil || c == nil {
		t.Fatalf("regcred = %v %v", c, err)
	}
	if len(c.AllowedTemplates) != 0 || len(c.Scopes) != 0 || string(c.Token) != "u:p" {
		t.Errorf("stored MCP fields: %+v", c)
	}
	// A registry secret stays a credential across the startup import.
	if _, err := connectors.ImportCredentials(context.Background(), e.store.DB(), key); err != nil {
		t.Fatal(err)
	}
	user, pw, err := CredentialRegistryAuth(creds)("regcred")
	if err != nil || user != "u" || pw != "p" {
		t.Errorf("registry auth after import = %q %q %v", user, pw, err)
	}
}

// The old global "github" credential keeps working: the startup import makes
// it the shared github connection, which every GitHub call falls back to.
func TestGitHubUsesImportedSharedConnection(t *testing.T) {
	store := newTestStore(t)
	key := make([]byte, 32)
	rand.Read(key)
	ctx := context.Background()
	creds := NewSQLiteCredentialStore(store.DB(), key)
	conns := connectors.NewStore(store.DB(), key)
	if err := connectors.SeedBuiltins(ctx, store.DB()); err != nil {
		t.Fatal(err)
	}
	gh := NewGitHubClient(conns, "").For(callerForWorkstream(&Workstream{}))
	if gh.HasToken() {
		t.Fatal("token without any github connection")
	}
	if err := creds.CreateCredential(&Credential{ServiceName: GitHubCredential, AuthType: "None", Token: []byte("ghp_old\n")}); err != nil {
		t.Fatal(err)
	}
	if n, err := connectors.ImportCredentials(ctx, store.DB(), key); err != nil || n != 1 {
		t.Fatalf("import = %d %v", n, err)
	}
	if c, _ := creds.GetCredential(GitHubCredential); c != nil {
		t.Fatal("the github row was not moved")
	}
	if tok, err := resolveGitHubToken(ctx, conns, connectors.Caller{}); err != nil || tok != "ghp_old" {
		t.Errorf("token = %q %v", tok, err)
	}
	if !gh.HasToken() {
		t.Error("PR client sees no token")
	}
}

func TestCallerForWorkstream(t *testing.T) {
	if c := callerForWorkstream(&Workstream{UserID: "u1"}); c.UserID != "u1" || c.Allowed != nil {
		t.Errorf("caller = %+v, want the owner and no allowed list", c)
	}
	if c := callerForWorkstream(nil); c.UserID != "" || c.Allowed != nil {
		t.Errorf("nil workstream caller = %+v", c)
	}
}

func TestCallerForSandbox(t *testing.T) {
	e := newTestEnv(t)
	e.tmpls.templates["auto"].Connectors = []string{"docs"}
	ex := e.newExec(t, "auto", StateExecuting)
	sb := e.newSandbox(t, ex, "10.0.0.9")
	sb.UserID = "owner-1"

	c := callerForSandbox(e.tmpls, e.store, sb, "")
	if c.UserID != "owner-1" || !reflect.DeepEqual(c.Allowed, []string{"docs"}) {
		t.Errorf("caller = %+v", c)
	}
	if err := e.store.SetExecutionAgentConfig(ex.ID, AgentConfig{MCP: []string{"sentry"}}); err != nil {
		t.Fatal(err)
	}
	if c := callerForSandbox(e.tmpls, e.store, sb, ex.ID); !reflect.DeepEqual(c.Allowed, []string{"docs", "sentry"}) {
		t.Errorf("with override = %+v", c.Allowed)
	}
	sb.TemplateID = "unknown"
	if c := callerForSandbox(e.tmpls, e.store, sb, ""); c.Allowed == nil || len(c.Allowed) != 0 {
		t.Errorf("unknown template: allowed = %#v, want empty and non-nil", c.Allowed)
	}
}

func TestLoadTemplateConnectorsFromOpencodeJSON(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("template.json", `{"id":"t","name":"T"}`)
	write("opencode.json", `{"mcp":{
		"orchestrator":{"type":"remote","url":"http://orchestrator:8080/mcp-proxy/orchestrator/sse"},
		"docs":{"type":"remote","url":"https://docs.example/mcp"},
		"ctx":{"url":"https://ctx.example/mcp"},
		"fs":{"type":"local","command":["fs-server"]}}}`)
	tmpl, err := loadTemplate(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(tmpl.Connectors, []string{"ctx", "docs"}) {
		t.Errorf("connectors = %v", tmpl.Connectors)
	}
	if got := RemoteMCPServers(dir); got["docs"] != "https://docs.example/mcp" || len(got) != 2 {
		t.Errorf("remote servers = %v", got)
	}
}
