package internal

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"agentorbit/internal/connectors"
)

// preflightBody decodes a preflight result from a 200 or a 409.
func preflightBody(t *testing.T, body []byte) (connectors.PreflightResult, string) {
	t.Helper()
	var env struct {
		Error string                     `json:"error"`
		Data  connectors.PreflightResult `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("bad body %s: %v", body, err)
	}
	return env.Data, env.Error
}

func preflight(t *testing.T, c *connectorsAPI, token, body string) connectors.PreflightResult {
	t.Helper()
	w := do(c.s, "POST", "/api/workstreams/preflight", token, body)
	if w.Code != http.StatusOK {
		t.Fatalf("preflight %s = %d %s", body, w.Code, w.Body)
	}
	res, _ := preflightBody(t, w.Body.Bytes())
	return res
}

func TestWorkstreamPreflightRoute(t *testing.T) {
	c := newConnectorsAPI(t)
	seedFactories(t, c.e, c.s.workstreams)

	// Feature work needs github; nobody has connected it.
	res := preflight(t, c, "tok-a", `{"factory":"feature-work"}`)
	want := []connectors.PreflightConnector{{Name: "github", Required: true, Source: connectors.SourceNone}}
	if res.CanStart || !reflect.DeepEqual(res.Connectors, want) || res.Repo != nil {
		t.Errorf("no github = %+v", res)
	}
	// Research needs nothing; without a repository it can start.
	if res := preflight(t, c, "tok-a", `{"factory":"research"}`); !res.CanStart || len(res.Connectors) != 0 || res.Connectors == nil {
		t.Errorf("research = %+v", res)
	}
	// ...but a GitHub repository needs a GitHub token to check it with.
	res = preflight(t, c, "tok-a", `{"factory":"research","repo_url":"https://github.com/o/r"}`)
	if res.CanStart || res.Repo == nil || res.Repo.OK || res.Repo.CheckedWith != connectors.SourceNone {
		t.Errorf("research with repo, no github = %+v / %+v", res, res.Repo)
	}

	// A shared connection satisfies it, and is the one the repository is checked with.
	if _, err := c.conns.PutConnection(context.Background(), "github", "", "good-bot", "@bot"); err != nil {
		t.Fatal(err)
	}
	res = preflight(t, c, "tok-a", `{"factory":"feature-work","repo_url":"https://github.com/o/r"}`)
	if !res.CanStart || res.Connectors[0].Source != connectors.SourceShared || res.Repo == nil || !res.Repo.OK ||
		res.Repo.CheckedWith != connectors.SourceShared || res.Repo.Account != "@bot" {
		t.Errorf("shared = %+v / %+v", res, res.Repo)
	}
	// A repository the shared token can't see blocks, naming whose token it was.
	res = preflight(t, c, "tok-a", `{"factory":"feature-work","repo_url":"https://github.com/o/private"}`)
	if res.CanStart || res.Repo.OK || !strings.Contains(res.Repo.Error, "shared GitHub connection (@bot)") {
		t.Errorf("private as shared = %+v", res.Repo)
	}
	// Alice's own connection is used first, and can see it.
	if _, err := c.conns.PutConnection(context.Background(), "github", c.users["a"].ID, "good-alice", "@alice"); err != nil {
		t.Fatal(err)
	}
	res = preflight(t, c, "tok-a", `{"factory":"feature-work","repo_url":"https://github.com/o/private"}`)
	if !res.CanStart || res.Connectors[0].Source != connectors.SourceYours || res.Repo.CheckedWith != connectors.SourceYours || res.Repo.Account != "@alice" {
		t.Errorf("alice's own = %+v / %+v", res, res.Repo)
	}

	if w := do(c.s, "POST", "/api/workstreams/preflight", "tok-a", `{"factory":"nope"}`); w.Code != http.StatusBadRequest {
		t.Errorf("unknown factory = %d", w.Code)
	}
	if w := do(c.s, "POST", "/api/workstreams/preflight", "", `{"factory":"research"}`); w.Code != http.StatusUnauthorized {
		t.Errorf("anonymous = %d", w.Code)
	}
}

func TestCreateWorkstreamRefusedUntilPreflightPasses(t *testing.T) {
	c := newConnectorsAPI(t)
	seedFactories(t, c.e, c.s.workstreams)
	before := len(mustList(t, c.s, "tok-a"))

	w := do(c.s, "POST", "/api/workstreams", "tok-a", `{"title":"x","factory":"feature-work"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("create without github = %d %s", w.Code, w.Body)
	}
	res, msg := preflightBody(t, w.Body.Bytes())
	if res.CanStart || len(res.Connectors) != 1 || res.Connectors[0].Source != connectors.SourceNone ||
		!strings.Contains(msg, "github is not connected") {
		t.Errorf("409 body = %+v %q", res, msg)
	}
	if got := len(mustList(t, c.s, "tok-a")); got != before {
		t.Errorf("a refused create left a workstream: %d -> %d", before, got)
	}

	// With a shared GitHub connection it starts; a repository it can't see still refuses.
	if _, err := c.conns.PutConnection(context.Background(), "github", "", "good-bot", "@bot"); err != nil {
		t.Fatal(err)
	}
	w = do(c.s, "POST", "/api/workstreams", "tok-a", `{"title":"x","factory":"feature-work","repo_url":"https://github.com/o/private"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("create with unreachable repo = %d %s", w.Code, w.Body)
	}
	if res, msg := preflightBody(t, w.Body.Bytes()); res.Repo == nil || res.Repo.OK || !strings.Contains(msg, "not reachable") {
		t.Errorf("repo 409 = %+v %q", res.Repo, msg)
	}
	w = do(c.s, "POST", "/api/workstreams", "tok-a", `{"title":"x","factory":"feature-work","repo_url":"https://github.com/o/r"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create with shared github = %d %s", w.Code, w.Body)
	}
	// A missing title is still a 400, before any check.
	if w := do(c.s, "POST", "/api/workstreams", "tok-b", `{"title":" ","factory":"feature-work"}`); w.Code != http.StatusBadRequest {
		t.Errorf("no title = %d", w.Code)
	}
}

func TestPreflightWithoutCatalogAllowsStart(t *testing.T) {
	s, _ := newFactoryServer(t) // no SetConnectors: installs without CREDENTIAL_MASTER_KEY
	w := do(s, "POST", "/api/workstreams/preflight", "tok-a", `{"factory":"feature-work","repo_url":"https://github.com/o/r"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("preflight = %d %s", w.Code, w.Body)
	}
	res, _ := preflightBody(t, w.Body.Bytes())
	if !res.CanStart || res.Connectors == nil || len(res.Connectors) != 0 || res.Repo != nil {
		t.Errorf("no catalog = %+v", res)
	}
}

func TestListAgentsShowsMCPSources(t *testing.T) {
	w := newWSEnv(t)
	ctx := context.Background()
	alice := newTestAccount(t, w.store, "alice", "tok-a", false)
	conns := connectors.NewStore(w.store.DB(), testConnKey)
	gh := connectors.GitHubServer()
	gh.URL = "https://gh.example/mcp"
	for _, srv := range []connectors.Server{gh, {Name: "docs", URL: "https://docs.example/mcp", AuthType: connectors.AuthNone}} {
		if err := conns.PutServer(ctx, srv); err != nil {
			t.Fatal(err)
		}
	}
	ws, err := w.ws.CreateWorkstream(alice.ID, "Ship it", "https://github.com/o/r", "build")
	if err != nil {
		t.Fatal(err)
	}
	// The lead's template (feature-work) lists github; an override adds docs and an unknown name.
	if err := w.store.SetExecutionAgentConfig(ws.LeadExecutionID, AgentConfig{MCP: []string{"docs", "github", "nope"}}); err != nil {
		t.Fatal(err)
	}
	lead := func() []AgentMCP {
		t.Helper()
		agents, err := w.ws.ListAgents(ws.ID)
		if err != nil || len(agents) != 1 {
			t.Fatalf("agents = %+v %v", agents, err)
		}
		return agents[0].MCP
	}

	// Without a catalog: names only.
	if got := lead(); !reflect.DeepEqual(got, []AgentMCP{{Name: "github"}, {Name: "docs"}, {Name: "nope"}}) {
		t.Errorf("no resolver = %+v", got)
	}

	w.ws.SetConnectorResolver(conns)
	if got := lead(); !reflect.DeepEqual(got, []AgentMCP{
		{Name: "github", Source: connectors.SourceNone}, {Name: "docs", Source: connectors.SourceNoAuth},
		{Name: "nope", Source: connectors.SourceNotInCatalog}}) {
		t.Errorf("nothing connected = %+v", got)
	}
	if _, err := conns.PutConnection(ctx, "github", "", "shared-tok", "@bot"); err != nil {
		t.Fatal(err)
	}
	if got := lead(); got[0] != (AgentMCP{Name: "github", Source: connectors.SourceShared}) {
		t.Errorf("shared = %+v", got)
	}
	if _, err := conns.PutConnection(ctx, "github", alice.ID, "alice-tok", "@alice"); err != nil {
		t.Fatal(err)
	}
	if got := lead(); got[0] != (AgentMCP{Name: "github", Source: connectors.SourceYours}) {
		t.Errorf("yours = %+v", got)
	}
	// The JSON the dock reads.
	agents, _ := w.ws.ListAgents(ws.ID)
	b, _ := json.Marshal(agents[0].MCP)
	if string(b) != `[{"name":"github","source":"yours"},{"name":"docs","source":"no_auth"},{"name":"nope","source":"not_in_catalog"}]` {
		t.Errorf("json = %s", b)
	}
}

// The wizard must not show a repository as ready when creating the
// workstream would be refused: reachable only with the shared GitHub
// connection, by a user who is not an admin, outside GITHUB_REPO_ALLOWLIST.
func TestPreflightAppliesTheSharedRepoAllowlist(t *testing.T) {
	c := newConnectorsAPI(t)
	seedFactories(t, c.e, c.s.workstreams)
	if _, err := c.conns.PutConnection(context.Background(), "github", "", "good-bot", "@bot"); err != nil {
		t.Fatal(err)
	}
	body := `{"factory":"feature-work","repo_url":"https://github.com/o/r"}`
	c.s.cfg.GitHubRepoAllowlist = nil

	res := preflight(t, c, "tok-a", body)
	if res.CanStart || res.Repo == nil || res.Repo.OK || !strings.Contains(res.Repo.Error, "GITHUB_REPO_ALLOWLIST") ||
		!strings.Contains(res.Repo.Error, "connect your own GitHub account") {
		t.Errorf("non-admin on the shared connection = %+v / %+v, want a blocked repo line naming the fix", res, res.Repo)
	}
	// The create route answers the same way the wizard now says.
	if w := do(c.s, "POST", "/api/workstreams", "tok-a", `{"title":"T","factory":"feature-work","repo_url":"https://github.com/o/r"}`); w.Code != http.StatusForbidden {
		t.Errorf("create = %d %s, want 403", w.Code, w.Body)
	}

	if res := preflight(t, c, "tok-admin", body); !res.CanStart || !res.Repo.OK {
		t.Errorf("admin = %+v / %+v, want ready", res, res.Repo)
	}
	c.s.cfg.GitHubRepoAllowlist = []string{"o/r"}
	if res := preflight(t, c, "tok-a", body); !res.CanStart || !res.Repo.OK {
		t.Errorf("allowlisted = %+v / %+v, want ready", res, res.Repo)
	}
	// The user's own connection is not limited.
	c.s.cfg.GitHubRepoAllowlist = nil
	if _, err := c.conns.PutConnection(context.Background(), "github", c.users["a"].ID, "good-alice", "@alice"); err != nil {
		t.Fatal(err)
	}
	if res := preflight(t, c, "tok-a", body); !res.CanStart || !res.Repo.OK || res.Repo.CheckedWith != connectors.SourceYours {
		t.Errorf("own connection = %+v / %+v, want ready", res, res.Repo)
	}
}
