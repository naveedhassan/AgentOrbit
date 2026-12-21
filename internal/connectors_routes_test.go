package internal

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"agentorbit/internal/connectors"
)

// connectorsAPI is a Server with the connectors routes on a real catalog, and
// one fake upstream that is both an MCP server and GitHub's REST API. It
// accepts tokens starting with "good-" (GitHub login = the rest) unless
// refuseAll is set.
type connectorsAPI struct {
	s         *Server
	e         *testEnv
	users     map[string]*User
	conns     *connectors.Store
	upstream  *httptest.Server
	refuseAll atomic.Bool
}

func newConnectorsAPI(t *testing.T) *connectorsAPI {
	t.Helper()
	s, e, users := newAuthServer(t)
	c := &connectorsAPI{s: s, e: e, users: users, conns: connectors.NewStore(e.store.DB(), testConnKey)}
	c.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if c.refuseAll.Load() || !strings.HasPrefix(tok, "good-") {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"message":"Bad credentials"}`)
			return
		}
		if r.URL.Path == "/user" {
			io.WriteString(w, `{"login":"`+strings.TrimPrefix(tok, "good-")+`"}`)
			return
		}
		// GitHub REST: every token sees o/r; only good-alice sees o/private.
		if strings.HasPrefix(r.URL.Path, "/repos/") {
			if repo := strings.TrimPrefix(r.URL.Path, "/repos/"); repo == "o/r" || (repo == "o/private" && tok == "good-alice") {
				io.WriteString(w, `{"full_name":"`+repo+`"}`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"Not Found"}`)
			return
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		json.NewDecoder(r.Body).Decode(&msg)
		if len(msg.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := map[string]any{}
		if msg.Method == "tools/list" {
			result["tools"] = []map[string]string{{"name": "get_me"}}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result})
	}))
	t.Cleanup(c.upstream.Close)

	ctx := context.Background()
	gh := connectors.GitHubServer()
	gh.URL = c.upstream.URL + "/mcp"
	for _, srv := range []connectors.Server{
		gh,
		{Name: "docs", DisplayName: "Docs search", URL: c.upstream.URL + "/docs", AuthType: connectors.AuthNone},
		{Name: "sentry", DisplayName: "Sentry", URL: c.upstream.URL + "/sentry", AuthType: connectors.AuthBearer,
			TokenHelp: connectors.TokenHelp{URL: "https://sentry.example/tokens"}},
	} {
		if err := c.conns.PutServer(ctx, srv); err != nil {
			t.Fatal(err)
		}
	}
	if err := connectors.SeedBuiltins(ctx, e.store.DB()); err != nil { // marks github built in
		t.Fatal(err)
	}
	s.SetConnectors(c.conns, connectors.NewTester(c.upstream.URL, nil))
	s.preflight.GitHubAPI = c.upstream.URL // the workstream preflight's repository check
	return c
}

func (c *connectorsAPI) list(t *testing.T, token string) (map[string]connectorView, []string, string) {
	t.Helper()
	w := do(c.s, "GET", "/api/connectors", token, "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/connectors = %d %s", w.Code, w.Body)
	}
	var views []connectorView
	decodeData(t, w.Body.Bytes(), &views)
	byName := map[string]connectorView{}
	var order []string
	for _, v := range views {
		byName[v.Name] = v
		order = append(order, v.Name)
	}
	return byName, order, w.Body.String()
}

func TestMeRoute(t *testing.T) {
	c := newConnectorsAPI(t)
	for tok, want := range map[string]struct {
		name  string
		admin bool
	}{"tok-a": {"alice", false}, "tok-admin": {"root", true}} {
		w := do(c.s, "GET", "/api/me", tok, "")
		var me struct {
			ID       string `json:"id"`
			Username string `json:"username"`
			IsAdmin  bool   `json:"is_admin"`
		}
		decodeData(t, w.Body.Bytes(), &me)
		if me.Username != want.name || me.IsAdmin != want.admin || me.ID == "" {
			t.Errorf("%s: %+v", tok, me)
		}
	}
	if w := do(c.s, "GET", "/api/me", "", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("anonymous /api/me = %d", w.Code)
	}
}

func TestConnectorsRoutesNeedAuth(t *testing.T) {
	c := newConnectorsAPI(t)
	for _, r := range [][3]string{
		{"GET", "/api/connectors", ""},
		{"PUT", "/api/connectors/github/connection", `{"token":"good-x"}`},
		{"POST", "/api/connectors/github/connection/test", ""},
		{"DELETE", "/api/connectors/github/connection", ""},
	} {
		if w := do(c.s, r[0], r[1], "", r[2]); w.Code != http.StatusUnauthorized {
			t.Errorf("anonymous %s %s = %d", r[0], r[1], w.Code)
		}
	}
	// Without a master key the routes say so.
	s, _, _ := newAuthServer(t)
	if w := do(s, "GET", "/api/connectors", "tok-a", ""); w.Code != http.StatusServiceUnavailable {
		t.Errorf("no catalog = %d", w.Code)
	}
}

func TestConnectorsListShowsMineAndSharedWithoutTokens(t *testing.T) {
	c := newConnectorsAPI(t)
	ctx := context.Background()
	alice, bob := c.users["a"], c.users["b"]
	c.conns.PutConnection(ctx, "github", alice.ID, "ghp-alice-secret", "@alice")
	c.conns.PutConnection(ctx, "sentry", "", "sentry-shared-secret", "@bot")
	c.conns.PutConnection(ctx, "sentry", bob.ID, "sentry-bob-secret", "bob@x")

	views, order, raw := c.list(t, "tok-a")
	if strings.Join(order, ",") != "github,docs,sentry" {
		t.Errorf("order = %v (built-in first, then by display name)", order)
	}
	gh := views["github"]
	if gh.Mine == nil || gh.Mine.Account != "@alice" || gh.Mine.Status != "connected" || gh.Mine.CreatedAt == "" || gh.Shared != nil ||
		!gh.BuiltIn || gh.AuthType != "bearer" || gh.TokenHelp.URL == "" || len(gh.TokenHelp.Scopes) == 0 || gh.NeededBy == nil {
		t.Errorf("github = %+v", gh)
	}
	if s := views["sentry"]; s.Mine != nil || s.Shared == nil || s.Shared.Account != "@bot" {
		t.Errorf("alice's sentry = %+v", s)
	}
	if d := views["docs"]; d.AuthType != "none" || d.Mine != nil || d.Shared != nil {
		t.Errorf("docs = %+v", d)
	}
	for _, secret := range []string{"ghp-alice-secret", "sentry-shared-secret", "sentry-bob-secret", "encrypted"} {
		if strings.Contains(raw, secret) {
			t.Errorf("GET /api/connectors leaks %q", secret)
		}
	}
	// Bob sees his own sentry connection, not alice's GitHub one.
	views, _, _ = c.list(t, "tok-b")
	if views["github"].Mine != nil || views["sentry"].Mine == nil || views["sentry"].Mine.Account != "bob@x" {
		t.Errorf("bob = %+v / %+v", views["github"], views["sentry"])
	}
}

func TestConnectorsPutTestsTokenBeforeStoring(t *testing.T) {
	c := newConnectorsAPI(t)
	ctx := context.Background()
	alice := c.users["a"]

	// A failing token is refused and not stored.
	w := do(c.s, "PUT", "/api/connectors/github/connection", "tok-a", `{"token":"bad-token-123"}`)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "401 Unauthorized") || strings.Contains(w.Body.String(), "bad-token-123") {
		t.Fatalf("bad token = %d %s", w.Code, w.Body)
	}
	if conn, _ := c.conns.GetConnection(ctx, "github", alice.ID); conn != nil {
		t.Fatalf("failing token stored: %+v", conn)
	}

	// A working token is stored with the account the test found.
	w = do(c.s, "PUT", "/api/connectors/github/connection", "tok-a", `{"token":"  good-alice-gh  "}`)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "good-alice-gh") {
		t.Fatalf("good token = %d %s", w.Code, w.Body)
	}
	var res connectionResult
	decodeData(t, w.Body.Bytes(), &res)
	if res.Account != "@alice-gh" || res.Status != "connected" || res.Error != "" {
		t.Errorf("result = %+v", res)
	}
	conn, tok, err := c.conns.ConnectionWithToken(ctx, "github", alice.ID)
	if err != nil || conn == nil || tok != "good-alice-gh" || conn.Account != "@alice-gh" {
		t.Fatalf("stored = %+v %q %v", conn, tok, err)
	}

	// Replacing it with a failing token keeps the working one.
	if w := do(c.s, "PUT", "/api/connectors/github/connection", "tok-a", `{"token":"bad-2"}`); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("bad replacement = %d", w.Code)
	}
	if _, tok, _ := c.conns.ConnectionWithToken(ctx, "github", alice.ID); tok != "good-alice-gh" {
		t.Errorf("token after a failed replace = %q", tok)
	}
	// It is personal: the shared connection is untouched.
	if shared, _ := c.conns.GetConnection(ctx, "github", ""); shared != nil {
		t.Errorf("PUT wrote the shared connection: %+v", shared)
	}

	for name, req := range map[string][2]string{
		"empty token":    {"/api/connectors/github/connection", `{"token":"  "}`},
		"unknown field":  {"/api/connectors/github/connection", `{"token":"good-x","user_id":""}`},
		"no sign-in":     {"/api/connectors/docs/connection", `{"token":"good-x"}`},
		"unknown server": {"/api/connectors/ghost/connection", `{"token":"good-x"}`},
	} {
		w := do(c.s, "PUT", req[0], "tok-a", req[1])
		want := http.StatusBadRequest
		if name == "unknown server" {
			want = http.StatusNotFound
		}
		if w.Code != want {
			t.Errorf("%s = %d %s, want %d", name, w.Code, w.Body, want)
		}
	}
}

func TestConnectorsTestAndDisconnect(t *testing.T) {
	c := newConnectorsAPI(t)
	ctx := context.Background()
	alice := c.users["a"]
	if w := do(c.s, "POST", "/api/connectors/sentry/connection/test", "tok-a", ""); w.Code != http.StatusNotFound {
		t.Errorf("test without a connection = %d", w.Code)
	}
	if w := do(c.s, "PUT", "/api/connectors/sentry/connection", "tok-a", `{"token":"good-al"}`); w.Code != http.StatusOK {
		t.Fatalf("connect = %d %s", w.Code, w.Body)
	}

	// The token stops working: the test reports and records it.
	c.refuseAll.Store(true)
	w := do(c.s, "POST", "/api/connectors/sentry/connection/test", "tok-a", "")
	var res connectionResult
	decodeData(t, w.Body.Bytes(), &res)
	if res.Status != "failing" || !strings.Contains(res.Error, "sentry answered 401") {
		t.Errorf("failing test = %+v", res)
	}
	views, _, _ := c.list(t, "tok-a")
	if m := views["sentry"].Mine; m == nil || m.Status != "failing" || !strings.Contains(m.LastError, "401") {
		t.Errorf("after failing test: %+v", m)
	}

	// It works again: connected, error cleared.
	c.refuseAll.Store(false)
	w = do(c.s, "POST", "/api/connectors/sentry/connection/test", "tok-a", "")
	decodeData(t, w.Body.Bytes(), &res)
	if res.Status != "connected" || res.Error != "" {
		t.Errorf("passing test = %+v", res)
	}

	// Disconnect removes only alice's connection.
	c.conns.PutConnection(ctx, "sentry", "", "shared", "")
	if w := do(c.s, "DELETE", "/api/connectors/sentry/connection", "tok-a", ""); w.Code != http.StatusOK {
		t.Fatalf("disconnect = %d %s", w.Code, w.Body)
	}
	if conn, _ := c.conns.GetConnection(ctx, "sentry", alice.ID); conn != nil {
		t.Errorf("still connected: %+v", conn)
	}
	if shared, _ := c.conns.GetConnection(ctx, "sentry", ""); shared == nil {
		t.Error("disconnect removed the shared connection")
	}
	if w := do(c.s, "DELETE", "/api/connectors/ghost/connection", "tok-a", ""); w.Code != http.StatusNotFound {
		t.Errorf("disconnect unknown = %d", w.Code)
	}
}

// Agents never reach the connectors API, even with a user's cookie.
func TestConnectorsRefuseSandboxRequests(t *testing.T) {
	c := newConnectorsAPI(t)
	c.e.store.CreateSandbox(&Sandbox{ID: "sbx-1", Subdomain: "x", ContainerID: "sb-1", ContainerIP: "192.0.2.1", TemplateID: "worker", Password: "p", Status: "running", LastActive: now(), CreatedAt: now()})
	c.e.rt.identities = map[string]SandboxRef{"192.0.2.1": {ID: "sbx-1"}}
	c.e.store.SetIdentifier(c.e.rt.Identify)
	if w := do(c.s, "GET", "/api/connectors", "tok-a", ""); w.Code != http.StatusForbidden {
		t.Errorf("sandbox GET = %d, want 403", w.Code)
	}
	if w := do(c.s, "PUT", "/api/connectors/github/connection", "tok-a", `{"token":"good-x"}`); w.Code != http.StatusForbidden {
		t.Errorf("sandbox PUT = %d, want 403", w.Code)
	}
}
