package internal

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// memCredStore is an in-memory CredentialStore for proxy tests.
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

type upstreamCall struct {
	Method, Path, Auth, SessionID, Body string
}

type proxyEnv struct {
	*testEnv
	creds    *memCredStore
	proxy    *MCPProxy
	srv      *httptest.Server // the MCPProxy, reached from "sandbox" 127.0.0.1
	upstream *httptest.Server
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
	p := &proxyEnv{testEnv: e, creds: &memCredStore{creds: map[string]*Credential{}}}
	p.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`)
	}
	p.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		p.calls = append(p.calls, upstreamCall{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("MCP-Session-Id"), string(body)})
		h := p.handler
		p.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(p.upstream.Close)

	p.proxy = NewMCPProxy(p.creds, e.store, nil, e.cfg)
	p.srv = httptest.NewServer(p.proxy)
	t.Cleanup(p.srv.Close)

	// The test client connects from 127.0.0.1, so register a sandbox there.
	ex := e.newExec(t, "auto", StateExecuting)
	sb := e.newSandbox(t, ex, "127.0.0.1")
	e.setState(t, ex, StateExecuting, map[string]any{"sandbox_id": sb.ID})
	return p
}

func (p *proxyEnv) addCred(service string, allowed []string, baseURL string) {
	scopes := json.RawMessage(nil)
	if baseURL != "" {
		scopes = json.RawMessage(fmt.Sprintf(`{"base_url":%q}`, baseURL))
	}
	p.creds.creds[service] = &Credential{
		ServiceName: service, AuthType: "Bearer", Token: []byte("s3cret"),
		AllowedTemplates: allowed, Scopes: scopes,
	}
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
	p.addCred("svc", []string{"*"}, p.upstream.URL)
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

func TestMCPProxyCredentialErrors(t *testing.T) {
	p := newProxyEnv(t)

	if code, body, _ := p.do(t, "GET", "/mcp-proxy/missing/tools", ""); code != http.StatusNotFound || !strings.Contains(body, "no credential for service: missing") {
		t.Errorf("missing cred: %d %s", code, body)
	}

	p.creds.err = fmt.Errorf("db down")
	if code, _, _ := p.do(t, "GET", "/mcp-proxy/svc/tools", ""); code != http.StatusBadGateway {
		t.Errorf("store error: %d", code)
	}
	p.creds.err = nil

	p.addCred("noupstream", []string{"*"}, "")
	if code, body, _ := p.do(t, "GET", "/mcp-proxy/noupstream/tools", ""); code != http.StatusBadGateway || !strings.Contains(body, "no upstream URL") {
		t.Errorf("no base_url: %d %s", code, body)
	}
}

func TestMCPProxyTemplateAccess(t *testing.T) {
	p := newProxyEnv(t) // the sandbox runs template "auto"
	p.addCred("denied", []string{"other"}, p.upstream.URL)
	p.addCred("exact", []string{"other", "auto"}, p.upstream.URL)
	p.addCred("wild", []string{"*"}, p.upstream.URL)
	p.addCred("nobody", nil, p.upstream.URL)

	for svc, want := range map[string]int{"denied": 403, "exact": 200, "wild": 200, "nobody": 403} {
		code, body, _ := p.do(t, "GET", "/mcp-proxy/"+svc+"/tools", "")
		if code != want {
			t.Errorf("%s: %d (%s), want %d", svc, code, body, want)
		}
	}
	_, body, _ := p.do(t, "GET", "/mcp-proxy/denied/tools", "")
	if !strings.Contains(body, "template auto not allowed for service denied") {
		t.Errorf("body = %s", body)
	}
}

func TestMCPProxyForwardsWithCredentialAndAudits(t *testing.T) {
	p := newProxyEnv(t)
	p.addCred("svc", []string{"*"}, p.upstream.URL+"/api")

	code, body, _ := p.do(t, "GET", "/mcp-proxy/svc/tools", "")

	if code != 200 || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("%d %s", code, body)
	}
	calls := p.upstreamCalls()
	if len(calls) != 1 || calls[0].Path != "/api/tools" || calls[0].Auth != "Bearer s3cret" {
		t.Errorf("upstream calls = %+v", calls)
	}
	var svc, tool, execID string
	if err := p.store.db.QueryRow(`SELECT service, tool, execution_id FROM proxy_audit_log`).Scan(&svc, &tool, &execID); err != nil {
		t.Fatalf("audit row: %v", err)
	}
	if svc != "svc" || tool != "tools" || execID == "" {
		t.Errorf("audit = %s/%s/%s", svc, tool, execID)
	}
}

func TestMCPProxyInjectCredentialsByAuthType(t *testing.T) {
	p := newProxyEnv(t)
	for authType, want := range map[string][2]string{
		"Bearer": {"Authorization", "Bearer tok"},
		"Basic":  {"Authorization", "Basic tok"},
		"APIKey": {"X-API-Key", "tok"},
		"Weird":  {"Authorization", "Bearer tok"},
		"None":   {"", ""},
	} {
		req, _ := http.NewRequest("GET", "http://x", nil)
		p.proxy.injectCredentials(req, &Credential{AuthType: authType, Token: []byte("tok")})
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
	p.addCred("svc", []string{"*"}, p.upstream.URL)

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
	p.addCred("svc", []string{"*"}, p.upstream.URL)
	p.handler = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusAccepted) }

	if code, _, _ := p.do(t, "POST", "/mcp-proxy/svc/message", `{}`); code != http.StatusNoContent {
		t.Errorf("code = %d, want 204", code)
	}
}

func TestMCPProxySSEUpstreamEventStreamTakesFirstEventAndKeepsSessionID(t *testing.T) {
	p := newProxyEnv(t)
	p.addCred("svc", []string{"*"}, p.upstream.URL)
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
	p.addCred("svc", []string{"*"}, p.upstream.URL)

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

func TestMCPProxyCheckTemplateAccess(t *testing.T) {
	p := newProxyEnv(t)
	c := &Credential{ServiceName: "s", AllowedTemplates: []string{"a", "b"}}
	if err := p.proxy.checkTemplateAccess("b", c); err != nil {
		t.Errorf("allowed template: %v", err)
	}
	if err := p.proxy.checkTemplateAccess("z", c); err == nil {
		t.Error("expected denial")
	}
}

// A tools/list reply is one SSE data line with every tool's schema; GitHub's
// is past bufio's 64 KiB default. The proxy must pass it on whole, and when it
// cannot read a reply it answers with an error rather than nothing (opencode
// otherwise waits, then marks the server "Failed to get tools").
func TestMCPProxyPassesLargeSSEReplyAndNeverDropsOne(t *testing.T) {
	p := newProxyEnv(t)
	p.addCred("gh", []string{"*"}, p.upstream.URL)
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
	if code != 200 || !strings.Contains(body, `"id":3`) || !strings.Contains(body, "could not read the MCP server's reply") {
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
