package internal

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"agentorbit/internal/connectors"
	"agentorbit/internal/factory"
)

// memCredStore is an in-memory CredentialStore (registry and host secrets).
type memCredStore struct {
	creds map[string]*Credential
	err   error
}

func (m *memCredStore) GetCredential(service string) (*Credential, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.creds[service], nil
}
func (m *memCredStore) ListByTemplate(string) ([]*Credential, error) { return nil, nil }
func (m *memCredStore) CreateCredential(c *Credential) error {
	m.creds[c.ServiceName] = c
	return nil
}
func (m *memCredStore) DeleteCredential(s string) error { delete(m.creds, s); return nil }

var testConnKey = bytes.Repeat([]byte{9}, 32)

type upstreamCall struct {
	Method, Path, Auth, SessionID, Body string
	Header                              http.Header
}

type proxyEnv struct {
	*testEnv
	conns    *connectors.Store
	proxy    *MCPProxy
	srv      *httptest.Server // the MCPProxy, reached from "sandbox" 127.0.0.1
	upstream *httptest.Server
	ex       *Execution // the sandbox's execution, template "auto"
	sb       *Sandbox
	mu       sync.Mutex
	calls    []upstreamCall
	handler  http.HandlerFunc // upstream behaviour, replaceable per test
}

func (p *proxyEnv) upstreamCalls() []upstreamCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]upstreamCall(nil), p.calls...)
}

func newProxyEnv(t *testing.T) *proxyEnv {
	t.Helper()
	e := newTestEnv(t)
	p := &proxyEnv{testEnv: e, conns: connectors.NewStore(e.store.DB(), testConnKey)}
	p.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`)
	}
	p.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		p.calls = append(p.calls, upstreamCall{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("MCP-Session-Id"), string(body), r.Header.Clone()})
		h := p.handler
		p.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(p.upstream.Close)

	p.proxy = NewMCPProxy(nil, p.conns, e.tmpls, e.store, nil, e.cfg)
	p.srv = httptest.NewServer(p.proxy)
	t.Cleanup(p.srv.Close)

	// The test client connects from 127.0.0.1, so register a sandbox there.
	p.ex = e.newExec(t, "auto", StateExecuting)
	p.sb = e.newSandbox(t, p.ex, "127.0.0.1")
	e.setState(t, p.ex, StateExecuting, map[string]any{"sandbox_id": p.sb.ID})
	return p
}

// allow adds services to the sandbox template's connector list.
func (p *proxyEnv) allow(services ...string) {
	tmpl := p.tmpls.templates["auto"]
	tmpl.Connectors = append(tmpl.Connectors, services...)
}

// addServer puts a bearer catalog entry with a shared connection (token
// s3cret) and lets the sandbox's template use it.
func (p *proxyEnv) addServer(t *testing.T, service, baseURL string) {
	t.Helper()
	p.putServer(t, connectors.Server{Name: service, URL: baseURL, AuthType: connectors.AuthBearer})
	if _, err := p.conns.PutConnection(context.Background(), service, "", "s3cret", ""); err != nil {
		t.Fatal(err)
	}
	p.allow(service)
}

func (p *proxyEnv) putServer(t *testing.T, srv connectors.Server) {
	t.Helper()
	if err := p.conns.PutServer(context.Background(), srv); err != nil {
		t.Fatal(err)
	}
}

func (p *proxyEnv) sharedConn(t *testing.T, service string) *connectors.Connection {
	t.Helper()
	c, err := p.conns.GetConnection(context.Background(), service, "")
	if err != nil || c == nil {
		t.Fatalf("shared %s connection: %v %v", service, c, err)
	}
	return c
}

func (p *proxyEnv) do(t *testing.T, method, path, body string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(method, p.srv.URL+path, strings.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func TestMCPProxyRejectsMalformedPaths(t *testing.T) {
	p := newProxyEnv(t)
	for _, path := range []string{"/mcp-proxy/svc", "/mcp-proxy", "/other/svc/tool"} {
		if code, _, _ := p.do(t, "GET", path, ""); code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", path, code)
		}
	}
}

func TestMCPProxyUnknownSandboxIP(t *testing.T) {
	p := newProxyEnv(t)
	p.addServer(t, "svc", p.upstream.URL)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/mcp-proxy/svc/tools", nil)
	req.RemoteAddr = "203.0.113.9:4444" // no sandbox has this IP

	p.proxy.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "unknown sandbox") {
		t.Errorf("%d %s", rec.Code, rec.Body.String())
	}
}

func TestMCPProxyBadRemoteAddr(t *testing.T) {
	p := newProxyEnv(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/mcp-proxy/svc/tools", nil)
	req.RemoteAddr = "not-an-addr"
	p.proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("code = %d", rec.Code)
	}
}

// failingResolver stands in for a catalog whose database is down.
type failingResolver struct{}

func (failingResolver) Resolve(context.Context, connectors.Caller, string) (*connectors.Resolved, error) {
	return nil, fmt.Errorf("db down")
}

func TestMCPProxyResolutionErrors(t *testing.T) {
	p := newProxyEnv(t)
	p.allow("missing", "unconnected")
	p.putServer(t, connectors.Server{Name: "unconnected", URL: p.upstream.URL, AuthType: connectors.AuthBearer})

	if code, body, _ := p.do(t, "GET", "/mcp-proxy/missing/tools", ""); code != http.StatusNotFound || !strings.Contains(body, "missing is not in the connectors catalog") {
		t.Errorf("unknown server: %d %s", code, body)
	}
	if code, body, _ := p.do(t, "GET", "/mcp-proxy/unconnected/tools", ""); code != http.StatusNotFound ||
		!strings.Contains(body, "unconnected is not connected") || !strings.Contains(body, "Connectors page") {
		t.Errorf("not connected: %d %s", code, body)
	}

	p.addServer(t, "noupstream", "")
	if code, body, _ := p.do(t, "GET", "/mcp-proxy/noupstream/tools", ""); code != http.StatusBadGateway || !strings.Contains(body, "no upstream URL") {
		t.Errorf("no url: %d %s", code, body)
	}

	p.proxy.resolver = failingResolver{}
	if code, _, _ := p.do(t, "GET", "/mcp-proxy/svc/tools", ""); code != http.StatusBadGateway {
		t.Errorf("store error: %d", code)
	}

	if len(p.upstreamCalls()) != 0 {
		t.Errorf("upstream called: %+v", p.upstreamCalls())
	}
}

func TestMCPProxyHostCredentialNeverServed(t *testing.T) {
	p := newProxyEnv(t)
	if code, _, _ := p.do(t, "GET", "/mcp-proxy/host:b1/tools", ""); code != http.StatusNotFound {
		t.Errorf("host credential: %d", code)
	}
}

func TestMCPProxyWithoutCatalogServesOnlyBuiltins(t *testing.T) {
	p := newProxyEnv(t)
	p.proxy = NewMCPProxy(nil, nil, p.tmpls, p.store, nil, p.cfg)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/mcp-proxy/svc/tools", nil)
	req.RemoteAddr = "127.0.0.1:5555"
	p.proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("code = %d %s", rec.Code, rec.Body)
	}
}

// The sandbox may call only the servers its template lists, plus the
// execution's approved MCP overrides.
func TestMCPProxyAllowedServers(t *testing.T) {
	p := newProxyEnv(t) // the sandbox runs template "auto"
	p.addServer(t, "listed", p.upstream.URL)
	p.putServer(t, connectors.Server{Name: "unlisted", URL: p.upstream.URL, AuthType: connectors.AuthNone})
	p.putServer(t, connectors.Server{Name: "override", URL: p.upstream.URL, AuthType: connectors.AuthNone})

	for svc, want := range map[string]int{"listed": 200, "unlisted": 403, "override": 403} {
		code, body, _ := p.do(t, "GET", "/mcp-proxy/"+svc+"/tools", "")
		if code != want {
			t.Errorf("%s: %d (%s), want %d", svc, code, body, want)
		}
	}
	_, body, _ := p.do(t, "GET", "/mcp-proxy/unlisted/tools", "")
	if !strings.Contains(body, "unlisted is not one of this agent's MCP servers") {
		t.Errorf("403 body = %s", body)
	}

	if err := p.store.SetExecutionAgentConfig(p.ex.ID, AgentConfig{MCP: []string{"override"}}); err != nil {
		t.Fatal(err)
	}
	if code, body, _ := p.do(t, "GET", "/mcp-proxy/override/tools", ""); code != 200 {
		t.Errorf("override after approval: %d %s", code, body)
	}

	// A template with no servers may call none (not "no check").
	p.tmpls.templates["auto"].Connectors = nil
	if code, _, _ := p.do(t, "GET", "/mcp-proxy/listed/tools", ""); code != http.StatusForbidden {
		t.Errorf("template without servers: %d", code)
	}
}

func TestMCPProxyForwardsWithCredentialAndAudits(t *testing.T) {
	p := newProxyEnv(t)
	p.addServer(t, "svc", p.upstream.URL+"/api")

	code, body, _ := p.do(t, "GET", "/mcp-proxy/svc/tools", "")

	if code != 200 || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("%d %s", code, body)
	}
	calls := p.upstreamCalls()
	if len(calls) != 1 || calls[0].Path != "/api/tools" || calls[0].Auth != "Bearer s3cret" {
		t.Errorf("upstream calls = %+v", calls)
	}
	var svc, tool, execID, connID string
	if err := p.store.db.QueryRow(`SELECT service, tool, execution_id, connection_id FROM proxy_audit_log`).Scan(&svc, &tool, &execID, &connID); err != nil {
		t.Fatalf("audit row: %v", err)
	}
	if svc != "svc" || tool != "tools" || execID == "" || connID != p.sharedConn(t, "svc").ID {
		t.Errorf("audit = %s/%s/%s/%s", svc, tool, execID, connID)
	}
	if c := p.sharedConn(t, "svc"); c.LastUsedAt.IsZero() || c.Status != connectors.StatusConnected {
		t.Errorf("connection after a good call = %+v", c)
	}
}

// The workstream owner's own connection wins over the shared one.
func TestMCPProxyUsesOwnersConnection(t *testing.T) {
	p := newProxyEnv(t)
	p.addServer(t, "svc", p.upstream.URL)
	owner := newTestAccount(t, p.store, "alice", "tok-a", false)
	if _, err := p.store.db.Exec(`UPDATE sandboxes SET user_id = ? WHERE id = ?`, owner.ID, p.sb.ID); err != nil {
		t.Fatal(err)
	}
	mine, err := p.conns.PutConnection(context.Background(), "svc", owner.ID, "alice-tok", "@alice")
	if err != nil {
		t.Fatal(err)
	}

	if code, body, _ := p.do(t, "POST", "/mcp-proxy/svc/sse", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if calls := p.upstreamCalls(); len(calls) != 1 || calls[0].Auth != "Bearer alice-tok" {
		t.Errorf("upstream = %+v", calls)
	}
	var connID string
	p.store.db.QueryRow(`SELECT connection_id FROM proxy_audit_log`).Scan(&connID)
	if connID != mine.ID {
		t.Errorf("audit connection = %q, want the owner's %q", connID, mine.ID)
	}
}

// Catalog headers are sent on every call; the token header comes last, so a
// catalog header can't replace it.
func TestMCPProxySendsFixedHeadersThenToken(t *testing.T) {
	p := newProxyEnv(t)
	p.putServer(t, connectors.Server{Name: "gh", URL: p.upstream.URL, AuthType: connectors.AuthBearer,
		Headers: map[string]string{"X-MCP-Toolsets": "repos,issues", "Authorization": "Bearer catalog"}})
	if _, err := p.conns.PutConnection(context.Background(), "gh", "", "s3cret", ""); err != nil {
		t.Fatal(err)
	}
	p.allow("gh")

	p.do(t, "POST", "/mcp-proxy/gh/sse", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	p.do(t, "GET", "/mcp-proxy/gh/tools", "")
	calls := p.upstreamCalls()
	if len(calls) != 2 {
		t.Fatalf("upstream = %+v", calls)
	}
	for _, c := range calls {
		if c.Auth != "Bearer s3cret" || c.Header.Get("X-MCP-Toolsets") != "repos,issues" {
			t.Errorf("%s %s: auth %q, toolsets %q", c.Method, c.Path, c.Auth, c.Header.Get("X-MCP-Toolsets"))
		}
	}
}

func TestMCPProxyMarksConnectionFailingOn401(t *testing.T) {
	p := newProxyEnv(t)
	p.addServer(t, "svc", p.upstream.URL)
	p.handler = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }

	code, body, _ := p.do(t, "POST", "/mcp-proxy/svc/sse", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if c := p.sharedConn(t, "svc"); c.Status != connectors.StatusFailing || !strings.Contains(c.LastError, "401") {
		t.Errorf("after 401: %+v", c)
	}
	// The agent gets a JSON-RPC error naming the server and the fix, with a
	// 200 status (a 401 could start the MCP client's own OAuth flow).
	if code != 200 || !strings.Contains(body, `"id":1`) || !strings.Contains(body, `"error"`) ||
		!strings.Contains(body, "svc refused the shared connection's token (401 Unauthorized)") || !strings.Contains(body, "Connectors page") {
		t.Errorf("refused reply = %d %s", code, body)
	}

	p.mu.Lock()
	p.handler = func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{}`) }
	p.mu.Unlock()
	p.do(t, "POST", "/mcp-proxy/svc/sse", `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	if c := p.sharedConn(t, "svc"); c.Status != connectors.StatusConnected || c.LastError != "" {
		t.Errorf("after a good call: %+v", c)
	}
}

// A refused personal token names its owner; the reverse-proxy path says the
// same instead of passing on the upstream's body.
func TestMCPProxyRefusedPersonalTokenNamesOwner(t *testing.T) {
	p := newProxyEnv(t)
	u := newTestAccount(t, p.store, "naveed", "tok-n", false)
	if _, err := p.store.DB().Exec(`UPDATE sandboxes SET user_id = ? WHERE id = ?`, u.ID, p.sb.ID); err != nil {
		t.Fatal(err)
	}
	p.putServer(t, connectors.Server{Name: "sentry", DisplayName: "Sentry", URL: p.upstream.URL, AuthType: connectors.AuthBearer})
	p.allow("sentry")
	if _, err := p.conns.PutConnection(context.Background(), "sentry", u.ID, "mine", "@n"); err != nil {
		t.Fatal(err)
	}
	p.handler = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, "upstream says no")
	}
	_, body, _ := p.do(t, "POST", "/mcp-proxy/sentry/sse", `{"jsonrpc":"2.0","id":"a","method":"tools/call"}`)
	if !strings.Contains(body, "Sentry refused @naveed's token (403 Forbidden): replace it on the Connectors page") || !strings.Contains(body, `"id":"a"`) {
		t.Errorf("sse reply = %s", body)
	}
	code, body, _ := p.do(t, "GET", "/mcp-proxy/sentry/tools", "")
	if code != http.StatusForbidden || strings.Contains(body, "upstream says no") || !strings.Contains(body, "Connectors page") {
		t.Errorf("reverse proxy reply = %d %s", code, body)
	}
	// A refused notification gets no body.
	if code, body, _ := p.do(t, "POST", "/mcp-proxy/sentry/sse", `{"jsonrpc":"2.0","method":"notifications/initialized"}`); code != http.StatusNoContent || body != "" {
		t.Errorf("notification = %d %q", code, body)
	}
}

// Servers without sign-in are called without a token or connection.
func TestMCPProxyNoAuthServer(t *testing.T) {
	p := newProxyEnv(t)
	p.putServer(t, connectors.Server{Name: "public", URL: p.upstream.URL, AuthType: connectors.AuthNone})
	p.allow("public")
	if code, body, _ := p.do(t, "POST", "/mcp-proxy/public/sse", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if calls := p.upstreamCalls(); len(calls) != 1 || calls[0].Auth != "" {
		t.Errorf("upstream = %+v", calls)
	}
}

func TestMCPProxyApplyServerByAuthType(t *testing.T) {
	for authType, want := range map[string][2]string{
		connectors.AuthBearer: {"Authorization", "Bearer tok"},
		connectors.AuthBasic:  {"Authorization", "Basic tok"},
		connectors.AuthAPIKey: {"X-API-Key", "tok"},
		"weird":               {"Authorization", "Bearer tok"},
		connectors.AuthNone:   {"", ""},
	} {
		req, _ := http.NewRequest("GET", "http://x", nil)
		applyServer(req, &connectors.Resolved{Server: connectors.Server{AuthType: authType}, Token: "tok"})
		if want[0] == "" {
			if len(req.Header) != 0 {
				t.Errorf("%s: headers = %v", authType, req.Header)
			}
			continue
		}
		if got := req.Header.Get(want[0]); got != want[1] {
			t.Errorf("%s: %s = %q, want %q", authType, want[0], got, want[1])
		}
	}
}

// ---- SSE bridge ----

func TestMCPProxySSEPostWithoutStreamRepliesInline(t *testing.T) {
	p := newProxyEnv(t)
	p.addServer(t, "svc", p.upstream.URL)

	code, body, hdr := p.do(t, "POST", "/mcp-proxy/svc/sse", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)

	if code != 200 || hdr.Get("Content-Type") != "application/json" || !strings.Contains(body, `"ok":true`) {
		t.Errorf("%d %v %s", code, hdr, body)
	}
	if calls := p.upstreamCalls(); len(calls) != 1 || calls[0].Method != "POST" || !strings.Contains(calls[0].Body, "ping") {
		t.Errorf("upstream = %+v", calls)
	}
}

func TestMCPProxySSEPostEmptyUpstreamIs204(t *testing.T) {
	p := newProxyEnv(t)
	p.addServer(t, "svc", p.upstream.URL)
	p.handler = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusAccepted) }

	if code, _, _ := p.do(t, "POST", "/mcp-proxy/svc/message", `{}`); code != http.StatusNoContent {
		t.Errorf("code = %d, want 204", code)
	}
}

func TestMCPProxySSEUpstreamEventStreamTakesFirstEventAndKeepsSessionID(t *testing.T) {
	p := newProxyEnv(t)
	p.addServer(t, "svc", p.upstream.URL)
	p.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Mcp-Session-Id", "up-sess-1")
		io.WriteString(w, "data: {\"first\":1}\n\ndata: {\"second\":2}\n\n")
	}

	_, body, _ := p.do(t, "POST", "/mcp-proxy/svc/sse", `{"n":1}`)
	if body != `{"first":1}` {
		t.Errorf("body = %q, want only the first event", body)
	}

	p.do(t, "POST", "/mcp-proxy/svc/sse", `{"n":2}`)
	calls := p.upstreamCalls()
	if len(calls) != 2 || calls[0].SessionID != "" || calls[1].SessionID != "up-sess-1" {
		t.Errorf("session id forwarding = %+v", calls)
	}
}

func TestMCPProxySSELegacyBridgeRoutesReplyThroughOpenStream(t *testing.T) {
	p := newProxyEnv(t)
	p.addServer(t, "svc", p.upstream.URL)

	resp, err := http.Get(p.srv.URL + "/mcp-proxy/svc/sse")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type = %q", ct)
	}
	br := bufio.NewReader(resp.Body)
	readEvent := func() (event, data string) {
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read stream: %v", err)
			}
			line = strings.TrimRight(line, "\r\n")
			switch {
			case strings.HasPrefix(line, "event: "):
				event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				data = strings.TrimPrefix(line, "data: ")
			case line == "" && event != "":
				return
			}
		}
	}

	ev, data := readEvent()
	if ev != "endpoint" || data != "/mcp-proxy/svc/sse" {
		t.Fatalf("first event = %s %s", ev, data)
	}

	code, body, _ := p.do(t, "POST", "/mcp-proxy/svc/sse", `{"jsonrpc":"2.0","id":7,"method":"tools/list"}`)
	if code != http.StatusAccepted || body != "" {
		t.Errorf("POST = %d %q, want 202 with the reply on the stream", code, body)
	}

	done := make(chan struct{})
	go func() {
		ev, data = readEvent()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("no message event on the SSE stream")
	}
	if ev != "message" || !strings.Contains(data, `"ok":true`) {
		t.Errorf("stream event = %s %s", ev, data)
	}
}

// An open legacy SSE stream belongs to one server. A sandbox has several
// remote servers (a factory's connectors plus the built-in orchestrator), so a
// reply from server b must never be routed into server a's stream: b's client
// would wait forever for its answer (e.g. initialize) and the agent would see
// none of b's tools.
func TestMCPProxySSEStreamsArePerServer(t *testing.T) {
	p := newProxyEnv(t)
	p.addServer(t, "a", p.upstream.URL+"/a")
	p.addServer(t, "b", p.upstream.URL+"/b")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", p.srv.URL+"/mcp-proxy/a/sse", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	// Wait for a's endpoint event: its stream is registered.
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read a's stream: %v", err)
		}
		if strings.HasPrefix(line, "data: /mcp-proxy/a/sse") {
			break
		}
	}

	code, body, _ := p.do(t, "POST", "/mcp-proxy/b/sse", `{"jsonrpc":"2.0","id":1,"method":"initialize"}`)
	if code != http.StatusOK || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("POST to b = %d %q, want b's reply inline (it has no stream of its own)", code, body)
	}

	// Nothing for b may arrive on a's stream.
	got := make(chan string, 1)
	go func() {
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			if strings.HasPrefix(line, "data: ") {
				got <- line
				return
			}
		}
	}()
	select {
	case line := <-got:
		t.Errorf("b's reply went to a's stream: %q", line)
	case <-time.After(300 * time.Millisecond):
	}
}

// Each upstream server keeps its own MCP session ID within one sandbox.
func TestMCPProxySessionIDsPerServer(t *testing.T) {
	p := newProxyEnv(t)
	p.addServer(t, "a", p.upstream.URL+"/a")
	p.addServer(t, "b", p.upstream.URL+"/b")
	p.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Mcp-Session-Id", "sess"+r.URL.Path)
		io.WriteString(w, `{}`)
	}

	for _, svc := range []string{"a", "b", "a", "b"} {
		p.do(t, "POST", "/mcp-proxy/"+svc+"/sse", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	}
	calls := p.upstreamCalls()
	if len(calls) != 4 {
		t.Fatalf("upstream = %+v", calls)
	}
	if calls[0].SessionID != "" || calls[1].SessionID != "" {
		t.Errorf("first calls sent a session: %q %q", calls[0].SessionID, calls[1].SessionID)
	}
	if calls[2].Path != "/a" || calls[2].SessionID != "sess/a" || calls[3].Path != "/b" || calls[3].SessionID != "sess/b" {
		t.Errorf("sessions = %s:%q %s:%q", calls[2].Path, calls[2].SessionID, calls[3].Path, calls[3].SessionID)
	}
}

// A factory worker narrowed to [github] may call github but not sentry, which
// the factory lists for its other workers.
func TestMCPProxyFactoryWorkerNarrowedToGitHub(t *testing.T) {
	p := newProxyEnv(t)
	p.putServer(t, connectors.Server{Name: "github", URL: p.upstream.URL, AuthType: connectors.AuthNone})
	p.putServer(t, connectors.Server{Name: "sentry", URL: p.upstream.URL, AuthType: connectors.AuthNone})
	c, err := factory.Compile(&factory.Version{ID: "abcdef12", Status: factory.StatusPublished, Files: map[string][]byte{
		"factory.yaml": []byte("schemaVersion: \"0.2.0\"\nname: f\nrepositories: []\nworkerDefaults: {model: m1}\n" +
			"x-agentorbit:\n  connectors: {github: required, sentry: optional}\n"),
		"workers/lead/worker.md":   []byte("---\nworkerRole: foreman\n---\nLead.\n"),
		"workers/worker/worker.md": []byte("---\nx-agentorbit:\n  connectors: [github]\n---\nWorker.\n"),
	}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cw := c.Workers["worker"]
	cw.TemplateID = p.sb.TemplateID // the sandbox runs this worker
	if err := p.tmpls.InstallCompiled(cw); err != nil {
		t.Fatal(err)
	}
	if code, body, _ := p.do(t, "GET", "/mcp-proxy/github/tools", ""); code != http.StatusOK {
		t.Errorf("github = %d %s", code, body)
	}
	code, body, _ := p.do(t, "GET", "/mcp-proxy/sentry/tools", "")
	if code != http.StatusForbidden || !strings.Contains(body, "sentry is not one of this agent's MCP servers") {
		t.Errorf("sentry = %d %s, want 403 naming the server", code, body)
	}
	// The lead inherits both.
	lead := c.Workers["lead"]
	lead.TemplateID = p.sb.TemplateID
	p.tmpls.InstallCompiled(lead)
	if code, body, _ := p.do(t, "GET", "/mcp-proxy/sentry/tools", ""); code != http.StatusOK {
		t.Errorf("lead sentry = %d %s", code, body)
	}
}

// A tools/list reply is one SSE data line with every tool's schema; GitHub's
// is past bufio's 64 KiB default. The proxy must pass it on whole, and when it
// cannot read a reply it answers with an error rather than nothing (opencode
// otherwise waits, then marks the server "Failed to get tools").
func TestMCPProxyPassesLargeSSEReplyAndNeverDropsOne(t *testing.T) {
	p := newProxyEnv(t)
	p.addServer(t, "gh", p.upstream.URL)
	big := `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"t","description":"` + strings.Repeat("x", 300<<10) + `"}]}}`
	p.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message\ndata:"+big+"\n\n")
	}
	code, body, _ := p.do(t, "POST", "/mcp-proxy/gh/sse", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if code != 200 || body != big {
		t.Errorf("large reply = %d, %d bytes; want 200 with the %d-byte event", code, len(body), len(big))
	}

	huge := strings.Repeat("y", maxSSEEventSize+1)
	p.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: "+huge+"\n\n")
	}
	code, body, _ = p.do(t, "POST", "/mcp-proxy/gh/sse", `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	if code != 200 || !strings.Contains(body, `"id":3`) || !strings.Contains(body, "could not read gh's reply") {
		t.Errorf("unreadable reply = %d %.200s; want a JSON-RPC error for id 3", code, body)
	}
}

func TestReadFirstSSEData(t *testing.T) {
	for in, want := range map[string]string{
		"event: message\ndata: {\"a\":1}\n\ndata: later\n\n": `{"a":1}`,
		"data:{\"a\":1}\r\n\r\n":                             `{"a":1}`,
		"data: one\ndata: two\n\n":                           "one\ntwo",
		": keepalive\n\ndata: x\n\n":                         "x",
		"data: no blank line at the end":                     "no blank line at the end",
		"":                                                   "",
	} {
		if got, err := readFirstSSEData(strings.NewReader(in)); err != nil || got != want {
			t.Errorf("%q = %q, %v; want %q", in, got, err, want)
		}
	}
}
