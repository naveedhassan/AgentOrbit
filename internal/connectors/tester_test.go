package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeMCP is an httptest Streamable HTTP MCP server. It requires the
// session ID from initialize on later calls and records what it saw.
type fakeMCP struct {
	*httptest.Server
	mu      sync.Mutex
	methods []string
	headers []http.Header
	sse     bool   // reply as an event stream
	status  int    // non-zero: answer every request with it
	body    string // with status
	pages   int    // tools/list pages (1 when 0)
}

func newFakeMCP(t *testing.T) *fakeMCP {
	t.Helper()
	f := &fakeMCP{}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeMCP) serve(w http.ResponseWriter, r *http.Request) {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Cursor string `json:"cursor"`
		} `json:"params"`
	}
	body, _ := io.ReadAll(r.Body)
	json.Unmarshal(body, &msg)
	f.mu.Lock()
	f.methods = append(f.methods, msg.Method)
	f.headers = append(f.headers, r.Header.Clone())
	status, errBody, sse, pages := f.status, f.body, f.sse, f.pages
	f.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		io.WriteString(w, errBody)
		return
	}
	if msg.Method != "initialize" && r.Header.Get("Mcp-Session-Id") != "sess-1" {
		http.Error(w, "no session", http.StatusBadRequest)
		return
	}
	var result any
	switch msg.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "sess-1")
		result = map[string]any{"protocolVersion": mcpProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}}
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
		return
	case "tools/list":
		if pages > 1 && msg.Params.Cursor == "" {
			result = map[string]any{"tools": []map[string]string{{"name": "a"}}, "nextCursor": "p2"}
		} else if pages > 1 {
			result = map[string]any{"tools": []map[string]string{{"name": "b"}}}
		} else {
			result = map[string]any{"tools": []map[string]string{{"name": "get_me"}, {"name": "list_issues"}}}
		}
	default:
		result = map[string]any{}
	}
	out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result})
	if sse {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message\ndata: "+string(out)+"\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done() // keeps the stream open, as some servers do
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(out)
}

func TestTesterHandshakeAndTools(t *testing.T) {
	for _, sse := range []bool{false, true} {
		f := newFakeMCP(t)
		f.sse = sse
		srv := Server{Name: "docs", URL: f.URL, AuthType: AuthBearer, Headers: map[string]string{"X-MCP-Toolsets": "repos", "Authorization": "nope"}}
		res, err := NewTester("", nil).Test(context.Background(), srv, "tok-1")
		if err != nil {
			t.Fatalf("sse=%v: %v", sse, err)
		}
		if strings.Join(res.Tools, ",") != "get_me,list_issues" || res.Account != "" {
			t.Errorf("sse=%v: %+v", sse, res)
		}
		f.mu.Lock()
		if got := strings.Join(f.methods, ","); got != "initialize,notifications/initialized,tools/list" {
			t.Errorf("sse=%v: methods %s", sse, got)
		}
		for _, h := range f.headers {
			// Fixed headers are sent, but the token header wins.
			if h.Get("Authorization") != "Bearer tok-1" || h.Get("X-MCP-Toolsets") != "repos" {
				t.Errorf("sse=%v: headers %v", sse, h)
			}
		}
		f.mu.Unlock()
	}
}

func TestTesterFollowsToolPages(t *testing.T) {
	f := newFakeMCP(t)
	f.pages = 2
	res, err := NewTester("", nil).Test(context.Background(), Server{Name: "x", URL: f.URL, AuthType: AuthNone}, "")
	if err != nil || strings.Join(res.Tools, ",") != "a,b" {
		t.Fatalf("%+v %v", res, err)
	}
	if h := f.headers[0]; h.Get("Authorization") != "" {
		t.Errorf("no-auth server got Authorization %q", h.Get("Authorization"))
	}
}

func TestTesterGitHubAccount(t *testing.T) {
	f := newFakeMCP(t)
	var auth string
	refuse := false
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		if refuse {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"message":"Bad credentials"}`)
			return
		}
		if r.URL.Path != "/user" {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, `{"login":"octocat"}`)
	}))
	t.Cleanup(api.Close)
	srv := GitHubServer()
	srv.URL = f.URL
	res, err := NewTester(api.URL+"/", nil).Test(context.Background(), srv, "ghp_x")
	if err != nil || res.Account != "@octocat" || auth != "Bearer ghp_x" {
		t.Fatalf("res %+v err %v auth %q", res, err, auth)
	}

	// A token the REST API refuses fails the test, even if MCP took it.
	refuse = true
	_, err = NewTester(api.URL, nil).Test(context.Background(), srv, "ghp_x")
	if err == nil || !strings.Contains(err.Error(), "401 Unauthorized: Bad credentials") {
		t.Errorf("err = %v", err)
	}
}

func TestTesterReportsRefusalWithoutTheToken(t *testing.T) {
	f := newFakeMCP(t)
	f.status = http.StatusUnauthorized
	f.body = `{"error":"token secret-tok is expired"}`
	_, err := NewTester("", nil).Test(context.Background(), Server{Name: "sentry", URL: f.URL, AuthType: AuthBearer}, "secret-tok")
	if err == nil {
		t.Fatal("want an error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "sentry answered 401 Unauthorized") || strings.Contains(msg, "secret-tok") {
		t.Errorf("err = %q", msg)
	}
	// The redacted error still says it was a refusal (the probe relies on it).
	var se *StatusError
	if !errors.As(err, &se) || se.Status != http.StatusUnauthorized || !Refused(err) {
		t.Errorf("err = %#v, want a 401 StatusError", err)
	}
	f.status = http.StatusNotFound
	if _, err := NewTester("", nil).Test(context.Background(), Server{Name: "sentry", URL: f.URL, AuthType: AuthBearer}, ""); err == nil || Refused(err) {
		t.Errorf("404 = %v, want an error that is not a refusal", err)
	}

	// A JSON-RPC error names the method.
	f2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32600,"message":"bad protocol"}}`)
	}))
	t.Cleanup(f2.Close)
	_, err = NewTester("", nil).Test(context.Background(), Server{Name: "x", URL: f2.URL, AuthType: AuthNone}, "")
	if err == nil || !strings.Contains(err.Error(), "initialize failed: bad protocol") {
		t.Errorf("rpc error = %v", err)
	}

	// An unreachable server says so.
	_, err = NewTester("", nil).Test(context.Background(), Server{Name: "gone", URL: "http://127.0.0.1:1/mcp", AuthType: AuthNone}, "")
	if err == nil || !strings.Contains(err.Error(), "gone: could not reach the server") {
		t.Errorf("unreachable = %v", err)
	}
}

func TestStoreRecordTestAndListConnectionsFor(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	addServer(t, s, "gh", AuthBearer)
	addServer(t, s, "other", AuthBearer)
	addUser(t, db, "alice")
	addUser(t, db, "bob")
	mine, _ := s.PutConnection(ctx, "gh", "alice", "t", "@alice")
	s.PutConnection(ctx, "gh", "", "t", "@bot")
	s.PutConnection(ctx, "other", "bob", "t", "@bob")

	list, err := s.ListConnectionsFor(ctx, "alice")
	if err != nil || len(list) != 2 || !list[0].Shared() || list[1].UserID != "alice" {
		t.Fatalf("alice's view = %+v %v", list, err)
	}

	if err := s.RecordTest(ctx, mine.ID, "", "gh answered 401"); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.GetConnection(ctx, "gh", "alice"); c.Status != StatusFailing || c.LastError != "gh answered 401" || c.Account != "@alice" {
		t.Errorf("after failing test: %+v", c)
	}
	if err := s.RecordTest(ctx, mine.ID, "@alice2", ""); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.GetConnection(ctx, "gh", "alice"); c.Status != StatusConnected || c.LastError != "" || c.Account != "@alice2" {
		t.Errorf("after passing test: %+v", c)
	}
	s.RecordTest(ctx, mine.ID, "", "")
	if c, _ := s.GetConnection(ctx, "gh", "alice"); c.Account != "@alice2" {
		t.Errorf("empty account replaced the stored one: %+v", c)
	}
}

// Without a token (an admin probing a new server), no auth header is sent:
// an empty "Bearer " is malformed, and GitHub answers it with 400 rather than
// the 401 the probe reads as "the server wants a token".
func TestApplyAuthWithoutTokenSendsNoAuthHeader(t *testing.T) {
	for _, auth := range []string{AuthBearer, AuthBasic, AuthAPIKey} {
		h := http.Header{}
		ApplyAuth(h, Server{AuthType: auth, Headers: map[string]string{"X-Toolsets": "repos"}}, "")
		if h.Get("Authorization") != "" || h.Get("X-API-Key") != "" || h.Get("X-Toolsets") != "repos" {
			t.Errorf("%s: headers = %v", auth, h)
		}
	}
	h := http.Header{}
	ApplyAuth(h, Server{AuthType: AuthBearer}, "tok")
	if h.Get("Authorization") != "Bearer tok" {
		t.Errorf("with a token: %v", h)
	}
}
