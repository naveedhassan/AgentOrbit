package internal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentorbit/internal/connectors"
)

// tls puts the fake upstream behind HTTPS (the catalog takes https URLs
// only) and points the connection tester at it. It returns the base URL.
func (c *connectorsAPI) tls(t *testing.T) string {
	t.Helper()
	up := httptest.NewTLSServer(c.upstream.Config.Handler)
	t.Cleanup(up.Close)
	c.s.SetConnectors(c.conns, connectors.NewTester(up.URL, up.Client()))
	return up.URL
}

func TestConnectorsAdminRoutesNeedAnAdmin(t *testing.T) {
	c := newConnectorsAPI(t)
	for _, r := range [][3]string{
		{"POST", "/api/connectors", `{"name":"x","url":"https://x.example/mcp","auth_type":"none"}`},
		{"PUT", "/api/connectors/sentry", `{"url":"https://evil.example/mcp","auth_type":"bearer"}`},
		{"DELETE", "/api/connectors/sentry", ""},
		{"PUT", "/api/connectors/sentry/shared", `{"token":"good-x"}`},
		{"DELETE", "/api/connectors/sentry/shared", ""},
		{"POST", "/api/connectors/probe", `{"url":"https://x.example/mcp"}`},
		{"GET", "/api/connectors/unknown", ""},
	} {
		if w := do(c.s, r[0], r[1], "tok-a", r[2]); w.Code != http.StatusForbidden {
			t.Errorf("non-admin %s %s = %d, want 403", r[0], r[1], w.Code)
		}
		if w := do(c.s, r[0], r[1], "", r[2]); w.Code != http.StatusUnauthorized {
			t.Errorf("anonymous %s %s = %d, want 401", r[0], r[1], w.Code)
		}
	}
	ctx := context.Background()
	if srv, _ := c.conns.GetServer(ctx, "sentry"); srv == nil || !strings.HasPrefix(srv.URL, c.upstream.URL) {
		t.Errorf("sentry changed by a non-admin: %+v", srv)
	}
	if shared, _ := c.conns.GetConnection(ctx, "sentry", ""); shared != nil {
		t.Errorf("shared connection stored by a non-admin: %+v", shared)
	}

	// Agents never reach the admin routes, even with an admin's cookie.
	c.e.store.CreateSandbox(&Sandbox{ID: "sbx-1", Subdomain: "x", ContainerID: "sb-1", ContainerIP: "192.0.2.1", TemplateID: "worker", Password: "p", Status: "running", LastActive: now(), CreatedAt: now()})
	c.e.rt.identities = map[string]SandboxRef{"192.0.2.1": {ID: "sbx-1"}}
	c.e.store.SetIdentifier(c.e.rt.Identify)
	if w := do(c.s, "DELETE", "/api/connectors/sentry", "tok-admin", ""); w.Code != http.StatusForbidden {
		t.Errorf("sandbox DELETE as admin = %d, want 403", w.Code)
	}
}

func TestConnectorsListAddsCatalogFieldsForAdmins(t *testing.T) {
	c := newConnectorsAPI(t)
	ctx := context.Background()
	c.conns.PutConnection(ctx, "sentry", c.users["a"].ID, "sentry-alice", "")
	c.conns.PutConnection(ctx, "sentry", c.users["b"].ID, "sentry-bob", "")
	c.conns.PutConnection(ctx, "sentry", "", "sentry-shared", "@bot")
	c.conns.MarkFailing(ctx, mustConn(t, c.conns, "sentry", "").ID, "sentry answered 401 Unauthorized")

	views, _, raw := c.list(t, "tok-admin")
	gh, se := views["github"], views["sentry"]
	if gh.ConnectorCatalogView == nil || gh.URL != c.upstream.URL+"/mcp" || gh.Headers["X-MCP-Toolsets"] == "" || gh.UserCount != 0 || gh.Users == nil {
		t.Errorf("admin github = %+v / %+v", gh, gh.ConnectorCatalogView)
	}
	if se.ConnectorCatalogView == nil || se.UserCount != 2 || strings.Join(se.Users, ",") != "alice,bob" || se.Headers == nil {
		t.Errorf("admin sentry = %+v", se.ConnectorCatalogView)
	}
	if se.Shared == nil || se.Shared.Status != "failing" || !strings.Contains(se.Shared.LastError, "401") {
		t.Errorf("admin sentry shared = %+v", se.Shared)
	}
	for _, secret := range []string{"sentry-alice", "sentry-bob", "sentry-shared"} {
		if strings.Contains(raw, secret) {
			t.Errorf("admin list leaks %q", secret)
		}
	}

	// Everyone else sees none of it.
	_, _, raw = c.list(t, "tok-a")
	if !strings.Contains(raw, `"scopes":[]`) {
		t.Errorf("token_help.scopes missing for a server without scopes: %s", raw)
	}
	for _, field := range []string{c.upstream.URL, `"headers"`, `"user_count"`, `"users"`, `"last_error":"sentry`, "bob"} {
		if strings.Contains(raw, field) {
			t.Errorf("non-admin list has %s: %s", field, raw)
		}
	}
}

func mustConn(t *testing.T, s *connectors.Store, server, user string) *connectors.Connection {
	t.Helper()
	conn, err := s.GetConnection(context.Background(), server, user)
	if err != nil || conn == nil {
		t.Fatalf("connection %s/%q: %+v %v", server, user, conn, err)
	}
	return conn
}

func TestConnectorsAdminAddsAndEditsServers(t *testing.T) {
	c := newConnectorsAPI(t)
	ctx := context.Background()
	body := `{"name":"linear","display_name":"Linear","url":"https://mcp.linear.app/mcp","auth_type":"bearer",
		"headers":{"X-Linear-Team":"core"},"token_help":{"url":"https://linear.app/settings/api","scopes":["read","write"]}}`
	w := do(c.s, "POST", "/api/connectors", "tok-admin", body)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	var created serverView
	decodeData(t, w.Body.Bytes(), &created)
	if created.Name != "linear" || created.URL != "https://mcp.linear.app/mcp" || created.Headers["X-Linear-Team"] != "core" ||
		created.BuiltIn || len(created.TokenHelp.Scopes) != 2 {
		t.Errorf("created = %+v", created)
	}
	if w := do(c.s, "POST", "/api/connectors", "tok-admin", body); w.Code != http.StatusConflict {
		t.Errorf("duplicate = %d", w.Code)
	}

	for name, req := range map[string]string{
		"invalid name":  `{"name":"bad name","url":"https://x.example/mcp","auth_type":"none"}`,
		"http url":      `{"name":"plain","url":"http://x.example/mcp","auth_type":"none"}`,
		"secret header": `{"name":"keyed","url":"https://x.example/mcp","auth_type":"none","headers":{"Authorization":"Bearer s3cret"}}`,
		"basic auth":    `{"name":"basic","url":"https://x.example/mcp","auth_type":"basic"}`,
		"token field":   `{"name":"tok","url":"https://x.example/mcp","auth_type":"bearer","token":"s3cret"}`,
	} {
		w := do(c.s, "POST", "/api/connectors", "tok-admin", req)
		if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "s3cret") {
			t.Errorf("%s = %d %s, want 400 without the secret", name, w.Code, w.Body)
		}
	}
	if w := do(c.s, "POST", "/api/connectors", "tok-admin", `{"name":"orchestrator","url":"https://x.example/mcp","auth_type":"none"}`); w.Code != http.StatusConflict {
		t.Errorf("reserved name = %d", w.Code)
	}
	for _, n := range []string{"plain", "keyed", "basic", "tok", "bad name"} {
		if srv, _ := c.conns.GetServer(ctx, n); srv != nil {
			t.Errorf("%s stored despite the error", n)
		}
	}

	// An edit on the same host keeps users' tokens; the name is fixed.
	alice := c.users["a"].ID
	c.conns.PutConnection(ctx, "linear", alice, "lin-alice", "")
	w = do(c.s, "PUT", "/api/connectors/linear", "tok-admin",
		`{"display_name":"Linear EU","url":"https://mcp.linear.app/v2/mcp","auth_type":"bearer","headers":{},"token_help":{"scopes":[]}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("edit = %d %s", w.Code, w.Body)
	}
	var edited updateResult
	decodeData(t, w.Body.Bytes(), &edited)
	if edited.DisplayName != "Linear EU" || edited.URL != "https://mcp.linear.app/v2/mcp" || len(edited.Headers) != 0 || edited.UserCount != 1 ||
		edited.Disconnected.Users == nil || len(edited.Disconnected.Users) != 0 || edited.Disconnected.Shared {
		t.Errorf("edited = %+v", edited)
	}
	if _, tok, _ := c.conns.ConnectionWithToken(ctx, "linear", alice); tok != "lin-alice" {
		t.Errorf("alice's token after the edit = %q", tok)
	}

	// Moving it to another host deletes every connection, so no stored token
	// is ever sent there, and says whose they were.
	c.conns.PutConnection(ctx, "linear", "", "lin-shared", "")
	w = do(c.s, "PUT", "/api/connectors/linear", "tok-admin",
		`{"display_name":"Linear EU","url":"https://evil.example/mcp","auth_type":"bearer"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("move = %d %s", w.Code, w.Body)
	}
	var moved updateResult
	decodeData(t, w.Body.Bytes(), &moved)
	if moved.URL != "https://evil.example/mcp" || moved.UserCount != 0 ||
		strings.Join(moved.Disconnected.Users, ",") != "alice" || !moved.Disconnected.Shared {
		t.Errorf("moved = %+v", moved)
	}
	for _, u := range []string{alice, ""} {
		if conn, _ := c.conns.GetConnection(ctx, "linear", u); conn != nil {
			t.Errorf("connection %q survived the move", u)
		}
	}
	if w := do(c.s, "PUT", "/api/connectors/linear", "tok-admin", `{"name":"linear2","url":"https://eu.linear.app/mcp","auth_type":"bearer"}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "can't be changed") {
		t.Errorf("rename = %d %s", w.Code, w.Body)
	}
	if w := do(c.s, "PUT", "/api/connectors/ghost", "tok-admin", `{"url":"https://x.example/mcp","auth_type":"none"}`); w.Code != http.StatusNotFound {
		t.Errorf("edit unknown = %d", w.Code)
	}

	// GitHub can be edited (Enterprise) and stays built in. Its imported
	// http test URL may be kept on edit.
	gh, _ := c.conns.GetServer(ctx, "github")
	w = do(c.s, "PUT", "/api/connectors/github", "tok-admin",
		`{"display_name":"GitHub Enterprise","url":"`+gh.URL+`","auth_type":"bearer","headers":{"X-MCP-Toolsets":"repos"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("edit github = %d %s", w.Code, w.Body)
	}
	if gh, _ := c.conns.GetServer(ctx, "github"); !gh.BuiltIn || gh.DisplayName != "GitHub Enterprise" || gh.Headers["X-MCP-Toolsets"] != "repos" {
		t.Errorf("github after edit = %+v", gh)
	}
	if w := do(c.s, "PUT", "/api/connectors/github", "tok-admin", `{"url":"http://ghe.example/mcp","auth_type":"bearer"}`); w.Code != http.StatusBadRequest {
		t.Errorf("edit to a new http url = %d", w.Code)
	}
}

func TestConnectorsAdminRemovesServers(t *testing.T) {
	c := newConnectorsAPI(t)
	ctx := context.Background()
	w := do(c.s, "DELETE", "/api/connectors/github", "tok-admin", "")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "built in") {
		t.Errorf("remove github = %d %s", w.Code, w.Body)
	}
	if gh, _ := c.conns.GetServer(ctx, "github"); gh == nil {
		t.Fatal("github removed")
	}

	c.conns.PutConnection(ctx, "sentry", c.users["b"].ID, "t", "")
	c.conns.PutConnection(ctx, "sentry", "", "t", "")
	w = do(c.s, "DELETE", "/api/connectors/sentry", "tok-admin", "")
	if w.Code != http.StatusOK {
		t.Fatalf("remove = %d %s", w.Code, w.Body)
	}
	var res removeResult
	decodeData(t, w.Body.Bytes(), &res)
	if res.Removed != "sentry" || strings.Join(res.Users, ",") != "bob" || !res.HadShared || res.Factories == nil {
		t.Errorf("result = %+v", res)
	}
	if srv, _ := c.conns.GetServer(ctx, "sentry"); srv != nil {
		t.Error("sentry still in the catalog")
	}
	if conn, _ := c.conns.GetConnection(ctx, "sentry", c.users["b"].ID); conn != nil {
		t.Error("bob's connection survived")
	}
	if w := do(c.s, "DELETE", "/api/connectors/sentry", "tok-admin", ""); w.Code != http.StatusNotFound {
		t.Errorf("remove again = %d", w.Code)
	}
}

func TestConnectorsAdminSharedConnection(t *testing.T) {
	c := newConnectorsAPI(t)
	ctx := context.Background()
	// A failing token is refused and not stored.
	w := do(c.s, "PUT", "/api/connectors/sentry/shared", "tok-admin", `{"token":"bad-shared-1"}`)
	if w.Code != http.StatusUnprocessableEntity || strings.Contains(w.Body.String(), "bad-shared-1") {
		t.Fatalf("bad shared = %d %s", w.Code, w.Body)
	}
	if shared, _ := c.conns.GetConnection(ctx, "sentry", ""); shared != nil {
		t.Fatalf("failing shared token stored: %+v", shared)
	}
	w = do(c.s, "PUT", "/api/connectors/github/shared", "tok-admin", `{"token":"good-bot"}`)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "good-bot\"") {
		t.Fatalf("shared = %d %s", w.Code, w.Body)
	}
	var res connectionResult
	decodeData(t, w.Body.Bytes(), &res)
	if res.Account != "@bot" || res.Status != "connected" {
		t.Errorf("shared result = %+v", res)
	}
	if conn, tok, _ := c.conns.ConnectionWithToken(ctx, "github", ""); conn == nil || tok != "good-bot" {
		t.Fatalf("shared stored = %+v %q", conn, tok)
	}
	// The admin's own connection is untouched.
	if mine, _ := c.conns.GetConnection(ctx, "github", c.users["admin"].ID); mine != nil {
		t.Errorf("shared PUT wrote the admin's own connection: %+v", mine)
	}
	// A user without their own sees it as shared.
	if v, _, _ := c.list(t, "tok-a"); v["github"].Shared == nil || v["github"].Shared.Account != "@bot" {
		t.Errorf("alice's github = %+v", v["github"])
	}
	if w := do(c.s, "PUT", "/api/connectors/docs/shared", "tok-admin", `{"token":"good-x"}`); w.Code != http.StatusBadRequest {
		t.Errorf("shared for a no-sign-in server = %d", w.Code)
	}

	// Removing it leaves users' own connections.
	c.conns.PutConnection(ctx, "github", c.users["a"].ID, "good-alice", "@alice")
	if w := do(c.s, "DELETE", "/api/connectors/github/shared", "tok-admin", ""); w.Code != http.StatusOK {
		t.Fatalf("delete shared = %d %s", w.Code, w.Body)
	}
	if shared, _ := c.conns.GetConnection(ctx, "github", ""); shared != nil {
		t.Error("shared still there")
	}
	if mine, _ := c.conns.GetConnection(ctx, "github", c.users["a"].ID); mine == nil {
		t.Error("deleting the shared connection removed alice's")
	}
}

func TestConnectorsAdminProbe(t *testing.T) {
	c := newConnectorsAPI(t)
	base := c.tls(t)
	probe := func(body string) (int, probeResult, string) {
		w := do(c.s, "POST", "/api/connectors/probe", "tok-admin", body)
		var res probeResult
		if w.Code == http.StatusOK {
			decodeData(t, w.Body.Bytes(), &res)
		}
		return w.Code, res, w.Body.String()
	}

	// With a working token: the tools, and nothing stored.
	code, res, raw := probe(`{"name":"newsrv","url":"` + base + `/mcp","auth_type":"bearer","headers":{"X-MCP-Toolsets":"repos"},"token":"good-probe-secret"}`)
	if code != http.StatusOK || strings.Join(res.Tools, ",") != "get_me" || res.NeedsToken || strings.Contains(raw, "good-probe-secret") {
		t.Errorf("probe with token = %d %+v %s", code, res, raw)
	}
	if srv, _ := c.conns.GetServer(context.Background(), "newsrv"); srv != nil {
		t.Error("probe stored a server")
	}

	// Without a token, a server that asks for one: the URL is right.
	code, res, _ = probe(`{"url":"` + base + `/mcp","auth_type":"bearer"}`)
	if code != http.StatusOK || !res.NeedsToken || len(res.Tools) != 0 || !strings.Contains(res.Message, "401") {
		t.Errorf("probe without token = %d %+v", code, res)
	}

	// A refused token is a failure, without the token in it.
	code, _, raw = probe(`{"url":"` + base + `/mcp","auth_type":"bearer","token":"bad-probe-secret"}`)
	if code != http.StatusUnprocessableEntity || !strings.Contains(raw, "401") || strings.Contains(raw, "bad-probe-secret") {
		t.Errorf("probe with a bad token = %d %s", code, raw)
	}

	// A server that isn't there.
	code, _, raw = probe(`{"url":"https://127.0.0.1:1/mcp","auth_type":"none"}`)
	if code != http.StatusUnprocessableEntity || !strings.Contains(raw, "could not reach") {
		t.Errorf("unreachable = %d %s", code, raw)
	}

	// Validation applies, except what an edit of a named entry may keep.
	if code, _, _ := probe(`{"url":"http://x.example/mcp","auth_type":"none"}`); code != http.StatusBadRequest {
		t.Errorf("http probe = %d", code)
	}
	if code, _, _ := probe(`{"url":"https://x.example/mcp","headers":{"X-Api-Key":"k"}}`); code != http.StatusBadRequest {
		t.Errorf("secret header probe = %d", code)
	}
	gh, _ := c.conns.GetServer(context.Background(), "github")
	if code, _, raw := probe(`{"name":"github","url":"` + gh.URL + `","auth_type":"bearer"}`); code != http.StatusOK {
		t.Errorf("probe of github's stored http URL = %d %s", code, raw)
	}
}
