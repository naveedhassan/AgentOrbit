package internal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"
)

type sseSession struct {
	ch   chan string
	done chan struct{}
}

type MCPProxy struct {
	credStore     CredentialStore
	store         *Store
	redact        *RedactionEngine
	cfg           *Config
	sseSessionsMu sync.RWMutex
	sseSessions   map[string]*sseSession // keyed by sandbox ID
	mcpSessionsMu sync.RWMutex
	mcpSessions   map[string]string // sandbox ID → MCP-Session-Id from upstream
	builtins      map[string]BuiltinMCP
}

func NewMCPProxy(credStore CredentialStore, store *Store, redact *RedactionEngine, cfg *Config) *MCPProxy {
	return &MCPProxy{
		credStore:   credStore,
		store:       store,
		redact:      redact,
		cfg:         cfg,
		sseSessions: make(map[string]*sseSession),
		mcpSessions: make(map[string]string),
		builtins:    make(map[string]BuiltinMCP),
	}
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
		p.auditLogProxyCall(sb.ID, p.resolveExecutionID(sb.ID), service, tool)
		p.serveBuiltin(w, r, b, sb, service, tool)
		return
	}

	if IsHostCredential(service) {
		// Host credentials (SSH keys, TLS material) are never served to a sandbox.
		writeJSONError(w, "no credential for service: "+service, http.StatusNotFound)
		return
	}
	cred, err := p.credStore.GetCredential(service)
	if err != nil {
		log.Printf("mcp proxy: get credential %s: %v", service, err)
		writeJSONError(w, "credential lookup failed", http.StatusBadGateway)
		return
	}
	if cred == nil {
		writeJSONError(w, "no credential for service: "+service, http.StatusNotFound)
		return
	}

	if err := p.checkTemplateAccess(sb.TemplateID, cred); err != nil {
		writeJSONError(w, err.Error(), http.StatusForbidden)
		return
	}

	var upstreamBaseURL string
	if len(cred.Scopes) > 0 {
		var scopes struct {
			BaseURL string `json:"base_url"`
		}
		if json.Unmarshal(cred.Scopes, &scopes) == nil && scopes.BaseURL != "" {
			upstreamBaseURL = scopes.BaseURL
		}
	}
	if upstreamBaseURL == "" {
		writeJSONError(w, "no upstream URL configured for service: "+service, http.StatusBadGateway)
		return
	}

	execID := p.resolveExecutionID(sb.ID)
	p.auditLogProxyCall(sb.ID, execID, service, tool)

	// SSE bridge: opencode uses the legacy SSE transport (GET to open stream,
	// POST to send messages). Context7 and other modern MCP servers use
	// Streamable HTTP (POST only). This bridge translates between them.
	if tool == "sse" && r.Method == "GET" {
		p.handleSSEOpen(w, r, service, sb.ID, upstreamBaseURL)
		return
	}
	if (tool == "sse" || tool == "message") && r.Method == "POST" {
		p.handleSSEMessage(w, r, sb.ID, upstreamBaseURL, cred)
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
			p.injectCredentials(pr.Out, cred)
		},
		ModifyResponse: func(resp *http.Response) error {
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
	p.sseSessionsMu.Lock()
	p.sseSessions[sandboxID] = sess
	p.sseSessionsMu.Unlock()
	defer func() {
		p.sseSessionsMu.Lock()
		if p.sseSessions[sandboxID] == sess {
			delete(p.sseSessions, sandboxID)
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
func (p *MCPProxy) handleSSEMessage(w http.ResponseWriter, r *http.Request, sandboxID, upstreamBaseURL string, cred *Credential) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSONError(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}

	// Use a cancellable context so we can stop reading from the upstream stream
	// as soon as we have the first complete MCP response event.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "POST", upstreamBaseURL, bytes.NewReader(body))
	if err != nil {
		writeJSONError(w, "build request: "+err.Error(), http.StatusInternalServerError)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	p.injectCredentials(req, cred)
	// Forward the MCP session ID if one was established by a prior initialize call.
	p.mcpSessionsMu.RLock()
	if sid := p.mcpSessions[sandboxID]; sid != "" {
		req.Header.Set("MCP-Session-Id", sid)
	}
	p.mcpSessionsMu.RUnlock()

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		writeJSONError(w, "upstream: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	// Capture the MCP session ID from initialize responses and store it for
	// subsequent requests from this sandbox.
	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		p.mcpSessionsMu.Lock()
		p.mcpSessions[sandboxID] = sid
		p.mcpSessionsMu.Unlock()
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
			log.Printf("mcp proxy: sandbox %s: read reply from %s: %v", sandboxID, upstreamBaseURL, err)
			if id := rpcRequestID(body); id != nil {
				reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "error": rpcError{
					Code: -32603, Message: "MCP proxy could not read the MCP server's reply: " + err.Error()}})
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

	p.replyMessages(w, sandboxID, messages)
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

// replyMessages hands JSON-RPC replies back to the caller: through the open
// legacy SSE stream when there is one, else inline in the HTTP response.
func (p *MCPProxy) replyMessages(w http.ResponseWriter, sandboxID string, messages []string) {
	// Check if an SSE GET stream is already registered for legacy SSE transport.
	// Wait up to 200ms for it — opencode (legacy SSE) sends GET and POST nearly
	// simultaneously, but opencode (Streamable HTTP / type:"remote") sends POST only.
	var sess *sseSession
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		p.sseSessionsMu.RLock()
		sess = p.sseSessions[sandboxID]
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

func (p *MCPProxy) checkTemplateAccess(templateID string, cred *Credential) error {
	for _, t := range cred.AllowedTemplates {
		if t == templateID || t == "*" {
			return nil
		}
	}
	return fmt.Errorf("template %s not allowed for service %s", templateID, cred.ServiceName)
}

func (p *MCPProxy) injectCredentials(req *http.Request, cred *Credential) {
	switch cred.AuthType {
	case "None":
	case "Bearer":
		req.Header.Set("Authorization", "Bearer "+string(cred.Token))
	case "Basic":
		req.Header.Set("Authorization", "Basic "+string(cred.Token))
	case "APIKey":
		req.Header.Set("X-API-Key", string(cred.Token))
	default:
		req.Header.Set("Authorization", "Bearer "+string(cred.Token))
	}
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

func (p *MCPProxy) auditLogProxyCall(sandboxID, execID, service, tool string) {
	_, err := p.store.db.Exec(
		`INSERT INTO proxy_audit_log (execution_id, sandbox_id, service, tool, timestamp)
		 VALUES (?, ?, ?, ?, ?)`,
		execID, sandboxID, service, tool, now().Format(timeFormat),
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
	p.replyMessages(w, sb.ID, []string{string(out)})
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
