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
	credStore      CredentialStore
	store          *Store
	redact         *RedactionEngine
	cfg            *Config
	sseSessionsMu  sync.RWMutex
	sseSessions    map[string]*sseSession // keyed by sandbox ID
	mcpSessionsMu  sync.RWMutex
	mcpSessions    map[string]string // sandbox ID → MCP-Session-Id from upstream
}

func NewMCPProxy(credStore CredentialStore, store *Store, redact *RedactionEngine, cfg *Config) *MCPProxy {
	return &MCPProxy{
		credStore:   credStore,
		store:       store,
		redact:      redact,
		cfg:         cfg,
		sseSessions: make(map[string]*sseSession),
		mcpSessions: make(map[string]string),
	}
}

func (p *MCPProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 3 || parts[0] != "mcp-proxy" {
		http.NotFound(w, r)
		return
	}
	service := parts[1]
	tool := parts[2]

	sb, err := p.store.ResolveSandboxFromRequest(r)
	if err != nil || sb == nil {
		log.Printf("mcp proxy: resolve sandbox: %v", err)
		writeJSONError(w, "sandbox resolution failed", http.StatusBadGateway)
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
		scanner := bufio.NewScanner(resp.Body)
		var pending string
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "data: ") {
				pending = strings.TrimPrefix(line, "data: ")
			} else if line == "" && pending != "" {
				messages = append(messages, pending)
				pending = ""
				cancel() // stop reading — one response per request
				break
			}
		}
	} else {
		raw, _ := io.ReadAll(resp.Body)
		if len(raw) > 0 {
			messages = append(messages, string(raw))
		}
	}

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

func (p *MCPProxy) resolveExecutionID(sandboxID string) string {
	var execID string
	err := p.store.db.QueryRow(
		`SELECT id FROM executions WHERE sandbox_id = ? AND state NOT IN ('completed', 'failed', 'rejected', 'dead_letter') LIMIT 1`,
		sandboxID,
	).Scan(&execID)
	if err != nil {
		return ""
	}
	return execID
}
