package internal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"agentorbit/internal/connectors"
)

type sseSession struct {
	ch   chan string
	done chan struct{}
}

type MCPProxy struct {
	credStore     CredentialStore   // non-MCP secrets, served by /api/credentials
	conns         *connectors.Store // the connectors catalog (nil without a master key)
	resolver      connectors.Resolver
	usage         connectionUsage
	tmpls         *TemplateRegistry
	store         *Store
	redact        *RedactionEngine
	cfg           *Config
	sseSessionsMu sync.RWMutex
	sseSessions   map[string]*sseSession // keyed by streamKey(sandbox ID, service)
	mcpSessionsMu sync.RWMutex
	mcpSessions   map[string]string // sandbox ID + "/" + service → MCP-Session-Id from upstream
	builtins      map[string]BuiltinMCP
}

// connectionUsage records how a connection's calls went (connectors.Store).
type connectionUsage interface {
	MarkUsed(ctx context.Context, id string) error
	MarkFailing(ctx context.Context, id, reason string) error
}

// NewMCPProxy serves /mcp-proxy/<service>/... to sandboxes. Upstream servers
// and tokens come from the connectors catalog (conns may be nil: then only
// built-in services work); tmpls supplies each sandbox's allowed servers.
func NewMCPProxy(credStore CredentialStore, conns *connectors.Store, tmpls *TemplateRegistry, store *Store, redact *RedactionEngine, cfg *Config) *MCPProxy {
	p := &MCPProxy{
		credStore:   credStore,
		conns:       conns,
		tmpls:       tmpls,
		store:       store,
		redact:      redact,
		cfg:         cfg,
		sseSessions: make(map[string]*sseSession),
		mcpSessions: make(map[string]string),
		builtins:    make(map[string]BuiltinMCP),
	}
	if conns != nil {
		p.resolver, p.usage = conns, conns
	}
	return p
}

// RegisterBuiltin serves service in-process: /mcp-proxy/<service>/... is
// answered by b instead of an HTTP upstream.
func (p *MCPProxy) RegisterBuiltin(service string, b BuiltinMCP) {
	p.builtins[service] = b
}

func (p *MCPProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 3 || parts[0] != "mcp-proxy" {
		http.NotFound(w, r)
		return
	}
	service := parts[1]
	tool := parts[2]

	sb, status, msg := p.store.proxySandbox(r)
	if sb == nil {
		writeJSONError(w, msg, status)
		return
	}

	if b := p.builtins[service]; b != nil {
		p.auditLogProxyCall(sb.ID, p.resolveExecutionID(sb.ID), service, tool, "")
		p.serveBuiltin(w, r, b, sb, service, tool)
		return
	}

	if IsHostCredential(service) {
		// Host credentials (SSH keys, TLS material) are never served to a sandbox.
		writeJSONError(w, "no credential for service: "+service, http.StatusNotFound)
		return
	}
	if p.resolver == nil {
		writeJSONError(w, service+" is not available: the connectors catalog is not configured on the orchestrator", http.StatusNotFound)
		return
	}

	execID := p.resolveExecutionID(sb.ID)
	res, err := p.resolver.Resolve(r.Context(), callerForSandbox(p.tmpls, p.store, sb, execID), service)
	switch {
	case errors.Is(err, connectors.ErrNotAllowed):
		writeJSONError(w, err.Error(), http.StatusForbidden)
		return
	case errors.Is(err, connectors.ErrNotConnected), errors.Is(err, connectors.ErrUnknownServer):
		writeJSONError(w, err.Error(), http.StatusNotFound)
		return
	case err != nil:
		log.Printf("mcp proxy: resolve %s: %v", service, err)
		writeJSONError(w, "connector lookup failed", http.StatusBadGateway)
		return
	}
	upstreamBaseURL := res.Server.URL
	if upstreamBaseURL == "" {
		writeJSONError(w, "no upstream URL configured for service: "+service, http.StatusBadGateway)
		return
	}

	p.auditLogProxyCall(sb.ID, execID, service, tool, res.ConnectionID)

	// SSE bridge: opencode uses the legacy SSE transport (GET to open stream,
	// POST to send messages). Context7 and other modern MCP servers use
	// Streamable HTTP (POST only). This bridge translates between them.
	if tool == "sse" && r.Method == "GET" {
		p.handleSSEOpen(w, r, service, sb.ID, upstreamBaseURL)
		return
	}
	if (tool == "sse" || tool == "message") && r.Method == "POST" {
		p.handleSSEMessage(w, r, sb, service, res)
		return
	}

	// Fallthrough: direct reverse proxy for non-SSE paths
	targetURL, err := url.Parse(upstreamBaseURL)
	if err != nil {
		writeJSONError(w, "invalid upstream URL", http.StatusBadGateway)
		return
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			pr.Out.URL.Path = targetURL.Path + "/" + tool
			pr.Out.Host = targetURL.Host
			applyServer(pr.Out, res)
		},
		ModifyResponse: func(resp *http.Response) error {
			p.recordUpstream(resp.Request.Context(), res, resp.StatusCode)
			if refusedToken(res, resp.StatusCode) {
				// Say which connection was refused and how to fix it, instead
				// of passing on the upstream's own body.
				msg, _ := json.Marshal(map[string]any{"ok": false, "error": p.refusedMessage(resp.Request.Context(), sb.UserID, res, resp.StatusCode)})
				resp.Body.Close()
				resp.Body = io.NopCloser(bytes.NewReader(msg))
				resp.ContentLength = int64(len(msg))
				resp.Header.Set("Content-Length", fmt.Sprint(len(msg)))
				resp.Header.Set("Content-Type", "application/json")
				resp.Header.Del("Content-Encoding")
				return nil
			}
			if p.redact != nil {
				if config := p.redact.Layer1Config(service); config != nil {
					return p.redact.ModifyResponse(resp, config)
				}
			}
			return nil
		},
	}
	proxy.ServeHTTP(w, r)
}

// handleSSEOpen handles GET /mcp-proxy/{service}/sse — opens the legacy SSE
// stream and immediately sends an endpoint event so the client knows where to
// POST messages.
func (p *MCPProxy) handleSSEOpen(w http.ResponseWriter, r *http.Request, service, sandboxID, upstreamBaseURL string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	sess := &sseSession{
		ch:   make(chan string, 32),
		done: make(chan struct{}),
	}
	key := streamKey(sandboxID, service)
	p.sseSessionsMu.Lock()
	p.sseSessions[key] = sess
	p.sseSessionsMu.Unlock()
	defer func() {
		p.sseSessionsMu.Lock()
		if p.sseSessions[key] == sess {
			delete(p.sseSessions, key)
		}
		p.sseSessionsMu.Unlock()
		close(sess.done)
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	// Send the endpoint event: tells opencode where to POST messages.
	// We reuse the same /sse path — the proxy handles both GET and POST on it.
	fmt.Fprintf(w, "event: endpoint\ndata: /mcp-proxy/%s/sse\n\n", service)
	flusher.Flush()

	for {
		select {
		case <-r.Context().Done():
			return
		case msg, ok := <-sess.ch:
			if !ok {
				return
			}
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", msg)
			flusher.Flush()
		}
	}
}

// handleSSEMessage handles POST /mcp-proxy/{service}/sse — receives a JSON-RPC
// message from opencode, forwards it to the upstream MCP server, and pipes the
// response back to the waiting SSE GET stream.
func (p *MCPProxy) handleSSEMessage(w http.ResponseWriter, r *http.Request, sb *Sandbox, service string, res *connectors.Resolved) {
	sandboxID := sb.ID
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSONError(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}

	// Use a cancellable context so we can stop reading from the upstream stream
	// as soon as we have the first complete MCP response event.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "POST", res.Server.URL, bytes.NewReader(body))
	if err != nil {
		writeJSONError(w, "build request: "+err.Error(), http.StatusInternalServerError)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	applyServer(req, res)
	// Forward the MCP session ID if one was established by a prior initialize
	// call. Sessions are per sandbox and server: each upstream has its own.
	sessionKey := streamKey(sandboxID, service)
	p.mcpSessionsMu.RLock()
	if sid := p.mcpSessions[sessionKey]; sid != "" {
		req.Header.Set("MCP-Session-Id", sid)
	}
	p.mcpSessionsMu.RUnlock()

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Printf("mcp proxy: %s for sandbox %s: %v", service, sandboxID, err)
		writeJSONError(w, "upstream: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	p.recordUpstream(context.WithoutCancel(r.Context()), res, resp.StatusCode)

	// Capture the MCP session ID from initialize responses and store it for
	// subsequent requests from this sandbox to this server.
	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		p.mcpSessionsMu.Lock()
		p.mcpSessions[sessionKey] = sid
		p.mcpSessionsMu.Unlock()
	}

	// The upstream refused the token: answer with a JSON-RPC error that names
	// the connection and the fix, so the agent sees it like any tool error.
	// (A 401 status could make an MCP client start its own OAuth flow.)
	if refusedToken(res, resp.StatusCode) {
		var msg []string
		if id := rpcRequestID(body); id != nil {
			reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "error": rpcError{
				Code: -32001, Message: p.refusedMessage(r.Context(), sb.UserID, res, resp.StatusCode)}})
			msg = []string{string(reply)}
		}
		p.replyMessages(w, sandboxID, service, msg)
		return
	}

	// Parse the upstream response — it may be plain JSON or SSE-formatted JSON.
	// For SSE: read exactly ONE complete event (data line + blank line), then
	// cancel the upstream connection. Context7 keeps streams open indefinitely
	// so we must not read until EOF.
	var messages []string
	ct := resp.Header.Get("Content-Type")
	if strings.Contains(ct, "text/event-stream") {
		msg, err := readFirstSSEData(resp.Body)
		cancel() // stop reading — one response per request
		if err != nil {
			// Never drop a reply silently: the client would wait for it
			// forever (opencode marks the server failed: "Failed to get tools").
			log.Printf("mcp proxy: %s for sandbox %s: read upstream reply: %v", service, sandboxID, err)
			if id := rpcRequestID(body); id != nil {
				reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "error": rpcError{
					Code: -32603, Message: "MCP proxy could not read " + service + "'s reply: " + err.Error()}})
				msg = string(reply)
			}
		}
		if msg != "" {
			messages = append(messages, msg)
		}
	} else {
		raw, _ := io.ReadAll(resp.Body)
		if len(raw) > 0 {
			messages = append(messages, string(raw))
		}
	}

	p.replyMessages(w, sandboxID, service, messages)
}

// maxSSEEventSize bounds one upstream SSE event. A tools/list reply is one
// data line holding every tool's schema: GitHub's runs past bufio's 64 KiB
// default.
const maxSSEEventSize = 16 << 20

// readFirstSSEData returns the data of the first upstream SSE event that has
// any ("" if the stream ends first). Multi-line data is joined with newlines,
// as the SSE spec says, and "data:" may or may not be followed by a space.
func readFirstSSEData(r io.Reader) (string, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), maxSSEEventSize)
	var data []string
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		switch {
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		case line == "" && len(data) > 0:
			return strings.Join(data, "\n"), nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return strings.Join(data, "\n"), nil
}

// streamKey names one sandbox's state for one MCP server: its open legacy SSE
// stream and its upstream session ID. A sandbox talks to several servers (its
// connectors plus the built-in orchestrator), and each has its own of both.
func streamKey(sandboxID, service string) string { return sandboxID + "/" + service }

// replyMessages hands JSON-RPC replies back to the caller: through the
// sandbox's open legacy SSE stream for this service when there is one, else
// inline in the HTTP response.
func (p *MCPProxy) replyMessages(w http.ResponseWriter, sandboxID, service string, messages []string) {
	// Check if an SSE GET stream is already registered for legacy SSE transport.
	// Wait up to 200ms for it — opencode (legacy SSE) sends GET and POST nearly
	// simultaneously, but opencode (Streamable HTTP / type:"remote") sends POST only.
	var sess *sseSession
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		p.sseSessionsMu.RLock()
		sess = p.sseSessions[streamKey(sandboxID, service)]
		p.sseSessionsMu.RUnlock()
		if sess != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if sess != nil {
		// Legacy SSE transport: route response through the open SSE channel.
		for _, msg := range messages {
			select {
			case sess.ch <- msg:
			case <-sess.done:
			default:
			}
		}
		w.WriteHeader(http.StatusAccepted)
	} else {
		// Streamable HTTP transport (type:"remote"): respond inline so the caller
		// gets the MCP response in the HTTP reply body.
		if len(messages) > 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, messages[0])
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
	}
}

func (p *MCPProxy) CredStore() CredentialStore { return p.credStore }

// Connectors returns the connectors catalog (nil when not configured).
func (p *MCPProxy) Connectors() *connectors.Store { return p.conns }

// applyServer adds the catalog server's fixed headers, then the token header
// for its auth type (connectors.ApplyAuth).
func applyServer(req *http.Request, res *connectors.Resolved) {
	connectors.ApplyAuth(req.Header, res.Server, res.Token)
}

// recordUpstream marks the connection failing when the upstream refused its
// token, and used otherwise.
func (p *MCPProxy) recordUpstream(ctx context.Context, res *connectors.Resolved, status int) {
	if p.usage == nil || res.ConnectionID == "" {
		return
	}
	var err error
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		err = p.usage.MarkFailing(ctx, res.ConnectionID, fmt.Sprintf("%s answered %d %s", res.Server.Name, status, http.StatusText(status)))
	} else {
		err = p.usage.MarkUsed(ctx, res.ConnectionID)
	}
	if err != nil {
		log.Printf("mcp proxy: record %s connection use: %v", res.Server.Name, err)
	}
}

// refusedToken reports whether the upstream refused the connection's token.
func refusedToken(res *connectors.Resolved, status int) bool {
	return res.ConnectionID != "" && (status == http.StatusUnauthorized || status == http.StatusForbidden)
}

// refusedMessage tells the agent (and through it the user) which connection
// the upstream refused and where to fix it.
func (p *MCPProxy) refusedMessage(ctx context.Context, userID string, res *connectors.Resolved, status int) string {
	name := res.Server.DisplayName
	if name == "" {
		name = res.Server.Name
	}
	answer := fmt.Sprintf("%d %s", status, http.StatusText(status))
	if res.Source == connectors.SourceShared {
		return fmt.Sprintf("%s refused the shared connection's token (%s): an admin can replace it on the Connectors page, or connect your own there", name, answer)
	}
	whose := "the workstream owner's"
	if p.conns != nil {
		if u := p.conns.Username(ctx, userID); u != "" {
			whose = "@" + u + "'s"
		}
	}
	return fmt.Sprintf("%s refused %s token (%s): replace it on the Connectors page", name, whose, answer)
}

// rpcRequestID returns the id of a JSON-RPC request, or nil for a
// notification or a body that isn't one.
func rpcRequestID(body []byte) json.RawMessage {
	var m struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(body, &m) != nil || len(m.ID) == 0 || string(m.ID) == "null" {
		return nil
	}
	return m.ID
}

func (p *MCPProxy) auditLogProxyCall(sandboxID, execID, service, tool, connectionID string) {
	_, err := p.store.db.Exec(
		`INSERT INTO proxy_audit_log (execution_id, sandbox_id, service, tool, timestamp, connection_id)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		execID, sandboxID, service, tool, now().Format(timeFormat), connectionID,
	)
	if err != nil {
		log.Printf("audit log: %v", err)
	}
}

// resolveExecutionID attributes a sandbox's call to its execution, resumed
// turns included (Store.ExecutionForSandbox).
func (p *MCPProxy) resolveExecutionID(sandboxID string) string {
	return p.store.ExecutionForSandbox(sandboxID)
}

// ToolSpec describes one tool of a built-in MCP service. Roles lists the
// workstream roles that may call it.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Roles       []string        `json:"-"`
}

// BuiltinMCP is an MCP service implemented inside the orchestrator. The proxy
// resolves the calling sandbox from the connection (source IP) before calling
// it, so a tool can trust sb.
type BuiltinMCP interface {
	Tools() []ToolSpec
	Call(ctx context.Context, sb *Sandbox, tool string, args json.RawMessage) (any, error)
}

// sandboxToolLister is optionally implemented to list only the tools the
// sandbox's role may call.
type sandboxToolLister interface {
	ToolsFor(sb *Sandbox) []ToolSpec
}

type rpcRequest struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// serveBuiltin speaks MCP (legacy SSE transport or plain POST) for a built-in
// service: initialize, ping, tools/list and tools/call.
func (p *MCPProxy) serveBuiltin(w http.ResponseWriter, r *http.Request, b BuiltinMCP, sb *Sandbox, service, tool string) {
	if tool == "sse" && r.Method == http.MethodGet {
		p.handleSSEOpen(w, r, service, sb.ID, "")
		return
	}
	if (tool != "sse" && tool != "message") || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSONError(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil || req.Method == "" {
		writeJSONError(w, "invalid JSON-RPC request", http.StatusBadRequest)
		return
	}
	if len(req.ID) == 0 { // notification: no reply
		w.WriteHeader(http.StatusAccepted)
		return
	}
	reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	result, rpcErr := p.builtinRPC(r.Context(), b, sb, req)
	if rpcErr != nil {
		reply["error"] = rpcErr
	} else {
		reply["result"] = result
	}
	out, _ := json.Marshal(reply)
	p.replyMessages(w, sb.ID, service, []string{string(out)})
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (p *MCPProxy) builtinRPC(ctx context.Context, b BuiltinMCP, sb *Sandbox, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &params)
		if params.ProtocolVersion == "" {
			params.ProtocolVersion = "2024-11-05"
		}
		return map[string]any{
			"protocolVersion": params.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "orchestrator", "version": "1.0.0"},
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		tools := b.Tools()
		if l, ok := b.(sandboxToolLister); ok {
			tools = l.ToolsFor(sb)
		}
		if tools == nil {
			tools = []ToolSpec{}
		}
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Name == "" {
			return nil, &rpcError{-32602, "invalid params"}
		}
		res, err := b.Call(ctx, sb, params.Name, params.Arguments)
		if err != nil {
			return map[string]any{
				"isError": true,
				"content": []map[string]any{{"type": "text", "text": err.Error()}},
			}, nil
		}
		text, _ := json.Marshal(res)
		return map[string]any{"content": []map[string]any{{"type": "text", "text": string(text)}}}, nil
	}
	return nil, &rpcError{-32601, "method not found: " + req.Method}
}
