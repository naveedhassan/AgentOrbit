package connectors

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// ApplyAuth adds srv's fixed headers to h, then the token header for its
// auth type. The token header comes last, so a fixed header can't replace
// it. The MCP proxy and the connection test both use it.
func ApplyAuth(h http.Header, srv Server, token string) {
	names := make([]string, 0, len(srv.Headers))
	for k := range srv.Headers {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		h.Set(k, srv.Headers[k])
	}
	if token == "" {
		// No token (a probe before one is known): send no auth header at all.
		// An empty "Bearer " is a malformed header, and servers such as GitHub's
		// answer it with 400 instead of the 401 that says "needs a token".
		return
	}
	switch srv.AuthType {
	case AuthNone:
	case AuthBasic:
		h.Set("Authorization", "Basic "+token)
	case AuthAPIKey:
		h.Set("X-API-Key", token)
	default: // bearer
		h.Set("Authorization", "Bearer "+token)
	}
}

// TestResult is what a successful connection test learned.
type TestResult struct {
	Account string   // "@login" for GitHub; "" when the server can't say
	Tools   []string // tool names from tools/list
}

// Tester checks a token against a catalog server: an MCP initialize and
// tools/list with the server's headers and the token, then, for GitHub, a
// who-am-I call to learn the account.
type Tester struct {
	client    *http.Client
	gitHubAPI string // GitHub REST base (GITHUB_API_URL), for GET /user
}

// testTimeout bounds one whole connection test.
const testTimeout = 20 * time.Second

// maxTestBody bounds how much of an upstream reply the test reads.
const maxTestBody = 4 << 20

// maxToolPages bounds tools/list pagination.
const maxToolPages = 10

// mcpProtocolVersion is the MCP revision the test offers in initialize.
const mcpProtocolVersion = "2025-03-26"

// NewTester returns a Tester that calls GitHub's REST API at gitHubAPI
// (https://api.github.com when empty). client may be nil.
func NewTester(gitHubAPI string, client *http.Client) *Tester {
	if gitHubAPI == "" {
		gitHubAPI = "https://api.github.com"
	}
	if client == nil {
		client = &http.Client{Timeout: testTimeout}
	}
	return &Tester{client: client, gitHubAPI: strings.TrimRight(gitHubAPI, "/")}
}

// Test calls srv with token. The error is meant for the user: it names the
// server and what it answered, and never contains the token.
func (t *Tester) Test(ctx context.Context, srv Server, token string) (TestResult, error) {
	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()
	res, err := t.test(ctx, srv, token)
	if err != nil && token != "" {
		// An upstream may echo what it was sent; never pass the token on.
		msg := strings.ReplaceAll(err.Error(), token, "[token]")
		var se *StatusError
		if errors.As(err, &se) {
			err = &StatusError{Status: se.Status, Msg: msg}
		} else {
			err = errors.New(msg)
		}
	}
	return res, err
}

// StatusError is a test failure where the server answered with a non-2xx
// HTTP status. Msg is meant for the user.
type StatusError struct {
	Status int
	Msg    string
}

func (e *StatusError) Error() string { return e.Msg }

// Refused reports whether err is the server refusing the request's
// credentials (401 or 403): it answered, and wants a (different) token.
func Refused(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && (se.Status == http.StatusUnauthorized || se.Status == http.StatusForbidden)
}

func (t *Tester) test(ctx context.Context, srv Server, token string) (TestResult, error) {
	var res TestResult
	m := &mcpSession{t: t, srv: srv, token: token}
	if _, err := m.call(ctx, "initialize", map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "agentorbit-connection-test", "version": "1"},
	}); err != nil {
		return res, err
	}
	if err := m.notify(ctx, "notifications/initialized"); err != nil {
		return res, err
	}
	cursor := ""
	for page := 0; page < maxToolPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := m.call(ctx, "tools/list", params)
		if err != nil {
			return res, err
		}
		var out struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return res, fmt.Errorf("%s: unreadable tools/list reply: %v", srv.Name, err)
		}
		for _, tool := range out.Tools {
			res.Tools = append(res.Tools, tool.Name)
		}
		if out.NextCursor == "" {
			break
		}
		cursor = out.NextCursor
	}
	if srv.Name == GitHub && token != "" {
		login, err := t.gitHubLogin(ctx, token)
		if err != nil {
			return res, err
		}
		res.Account = "@" + login
	}
	return res, nil
}

// gitHubLogin returns the login the token belongs to.
func (t *Tester) gitHubLogin(ctx context.Context, token string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.gitHubAPI+"/user", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := t.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("github: could not reach %s: %v", t.gitHubAPI, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxTestBody))
	if resp.StatusCode != http.StatusOK {
		return "", &StatusError{Status: resp.StatusCode, Msg: "github: GET /user answered " + statusDetail(resp.StatusCode, body)}
	}
	var u struct {
		Login string `json:"login"`
	}
	if err := json.Unmarshal(body, &u); err != nil || u.Login == "" {
		return "", errors.New("github: GET /user did not name an account")
	}
	return u.Login, nil
}

// mcpSession is one Streamable HTTP conversation with an upstream server.
type mcpSession struct {
	t         *Tester
	srv       Server
	token     string
	sessionID string
	nextID    int
}

type rpcReply struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// call sends a JSON-RPC request and returns its result.
func (m *mcpSession) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	m.nextID++
	resp, body, err := m.post(ctx, map[string]any{"jsonrpc": "2.0", "id": m.nextID, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		m.sessionID = sid
	}
	msg := body
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		msg = firstSSEData(body)
	}
	var reply rpcReply
	if err := json.Unmarshal(msg, &reply); err != nil {
		return nil, fmt.Errorf("%s: %s did not return an MCP reply", m.srv.Name, method)
	}
	if reply.Error != nil {
		return nil, fmt.Errorf("%s: %s failed: %s", m.srv.Name, method, reply.Error.Message)
	}
	return reply.Result, nil
}

// notify sends a JSON-RPC notification (no reply expected).
func (m *mcpSession) notify(ctx context.Context, method string) error {
	_, _, err := m.post(ctx, map[string]any{"jsonrpc": "2.0", "method": method})
	return err
}

// post sends one message and reads the reply. A non-2xx status is an error
// that says what the server answered.
func (m *mcpSession) post(ctx context.Context, msg any) (*http.Response, []byte, error) {
	data, _ := json.Marshal(msg)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.srv.URL, bytes.NewReader(data))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: bad server URL: %v", m.srv.Name, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if m.sessionID != "" {
		req.Header.Set("Mcp-Session-Id", m.sessionID)
	}
	ApplyAuth(req.Header, m.srv, m.token)
	resp, err := m.t.client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: could not reach the server: %v", m.srv.Name, err)
	}
	defer resp.Body.Close()
	var body []byte
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		// Servers may keep the stream open: read only the first event.
		body = readFirstSSEEvent(io.LimitReader(resp.Body, maxTestBody))
	} else {
		body, _ = io.ReadAll(io.LimitReader(resp.Body, maxTestBody))
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, nil, &StatusError{Status: resp.StatusCode, Msg: m.srv.Name + " answered " + statusDetail(resp.StatusCode, body)}
	}
	return resp, body, nil
}

// readFirstSSEEvent reads an event stream up to the end of its first event
// that carries data, and returns that much of the stream.
func readFirstSSEEvent(r io.Reader) []byte {
	var buf bytes.Buffer
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxTestBody)
	sawData := false
	for sc.Scan() {
		line := sc.Text()
		buf.WriteString(line)
		buf.WriteByte('\n')
		if strings.HasPrefix(line, "data:") {
			sawData = true
		}
		if line == "" && sawData {
			break
		}
	}
	return buf.Bytes()
}

// firstSSEData returns the data of the first event in an event stream.
func firstSSEData(stream []byte) []byte {
	var data []string
	for _, line := range strings.Split(string(stream), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			continue
		}
		if line == "" && len(data) > 0 {
			break
		}
	}
	return []byte(strings.Join(data, "\n"))
}

// statusDetail renders "401 Unauthorized: <first part of the body>".
func statusDetail(code int, body []byte) string {
	s := fmt.Sprintf("%d %s", code, http.StatusText(code))
	msg := strings.TrimSpace(string(body))
	var j struct {
		Message string `json:"message"`
		Error   any    `json:"error"`
	}
	if json.Unmarshal(body, &j) == nil {
		switch {
		case j.Message != "":
			msg = j.Message
		case j.Error != nil:
			if e, ok := j.Error.(string); ok {
				msg = e
			} else if b, err := json.Marshal(j.Error); err == nil {
				msg = string(b)
			}
		}
	}
	msg = strings.Join(strings.Fields(msg), " ")
	if r := []rune(msg); len(r) > 200 {
		msg = string(r[:200]) + "…"
	}
	if msg == "" {
		return s
	}
	return s + ": " + msg
}
