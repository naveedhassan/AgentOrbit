package internal

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"agentorbit/internal/connectors"

	"github.com/google/uuid"
)

//go:embed login.html
var loginHTML string

//go:embed dashboard.html
var dashboardHTML string

//go:embed deadletter.html
var deadletterHTML string

//go:embed template-detail.html
var templateDetailHTML string

//go:embed sandbox-mgmt.html
var sandboxMgmtHTML string

//go:embed review-queue.html
var reviewQueueHTML string

//go:embed chat.html
var chatHTML string

//go:embed chat.js
var chatJS string

//go:embed chat.css
var chatCSS string

//go:embed static/marked.min.js
var markedJS string

//go:embed static/highlight.min.js
var highlightJS string

//go:embed static/dompurify.min.js
var dompurifyJS string

//go:embed static/highlight-github-dark.min.css
var highlightCSS string

var tpls *template.Template

func init() {
	tpls = template.Must(template.New("login").Parse(loginHTML))
	tpls = template.Must(tpls.New("dashboard").Parse(dashboardHTML))
	tpls = template.Must(tpls.New("deadletter").Parse(deadletterHTML))
	tpls = template.Must(tpls.New("template-detail").Parse(templateDetailHTML))
	tpls = template.Must(tpls.New("sandbox-mgmt").Parse(sandboxMgmtHTML))
	tpls = template.Must(tpls.New("review-queue").Parse(reviewQueueHTML))
	tpls = template.Must(tpls.New("chat").Parse(chatHTML))
}

type Server struct {
	heartbeat      time.Duration // SSE comment interval for workstream streams; 0 = default
	cfg            *Config
	store          *Store
	orchestrator   *Orchestrator
	templates      *TemplateRegistry
	manager        ContainerRuntime
	broker         *SSEBroker
	mcpProxy       *MCPProxy
	gitProxy       *GitProxy
	llmProxy       *LLMProxy
	redactEngine   *RedactionEngine
	pool           *PoolManager
	webhookHandler *WebhookHandler
	chatRelay      *ChatRelay
	workstreams    *WorkstreamManager
	prPage         func(ws *Workstream) PRPageSource
	prTracker      *PRTracker
	hosts          *HostService
	conns          *connectors.Store // MCP connectors catalog; nil without a master key
	connTester     connectionTester
	preflight      *connectors.Preflighter // nil without a catalog: every workstream may start
	mux            *http.ServeMux
}

func NewServer(cfg *Config, store *Store, orch *Orchestrator, tmpls *TemplateRegistry, mgr ContainerRuntime, broker *SSEBroker, mcpProxy *MCPProxy, llmProxy *LLMProxy, redactEngine *RedactionEngine, pool *PoolManager, webhookHandler *WebhookHandler, chatRelay *ChatRelay) *Server {
	if mgr == nil && orch != nil {
		mgr = orch.manager
	}
	s := &Server{
		cfg:            cfg,
		store:          store,
		orchestrator:   orch,
		templates:      tmpls,
		manager:        mgr,
		broker:         broker,
		mcpProxy:       mcpProxy,
		llmProxy:       llmProxy,
		redactEngine:   redactEngine,
		pool:           pool,
		webhookHandler: webhookHandler,
		chatRelay:      chatRelay,
		workstreams:    NewWorkstreamManager(store, cfg),
		mux:            http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

// SetGitProxy enables /git-proxy/; call before the first request.
func (s *Server) SetGitProxy(p *GitProxy) {
	s.gitProxy = p
	s.mux.Handle("/git-proxy/", p)
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("/login", s.handleLogin)
	s.mux.HandleFunc("/logout", s.handleLogout)
	s.mux.HandleFunc("/api/users", s.requireAuth(s.handleUsers))
	s.mux.HandleFunc("/dashboard", s.requireAuth(s.handleDashboard))
	s.mux.HandleFunc("/api/invoke", s.requireAuth(s.handleInvoke))
	s.mux.HandleFunc("/api/executions/", s.requireAuth(s.handleExecutions))
	s.mux.HandleFunc("/api/templates", s.requireAuth(s.handleListTemplates))
	if s.mcpProxy != nil {
		s.mux.Handle("/mcp-proxy/", s.mcpProxy)
		s.mux.HandleFunc("/api/credentials", s.requireAdmin(s.handleCredentials))
		s.mux.HandleFunc("/api/credentials/", s.requireAdmin(s.handleCredentials))
	}

	if s.llmProxy != nil {
		s.mux.Handle("/llm-proxy/", s.llmProxy)
	}

	s.mux.Handle("/hooks/", s.webhookHandler)

	s.mux.HandleFunc("/api/triggers", s.requireAdmin(s.handleTriggers))
	s.mux.HandleFunc("/api/triggers/", s.requireAdmin(s.handleTriggers))

	s.mux.HandleFunc("/api/sessions/explore", s.requireAuth(s.handleExploreSession))
	s.mux.HandleFunc("/api/sessions/assist", s.requireAuth(s.handleAssistSession))

	s.mux.HandleFunc("/api/sandboxes", s.requireAuth(s.handleSandboxes))
	s.mux.HandleFunc("/api/sandboxes/", s.requireAuth(s.handleSandboxes))
	s.mux.HandleFunc("/api/sandbox/", s.requireAuth(s.handleSandboxArtifacts))

	s.mux.HandleFunc("/api/metrics", s.requireAdmin(s.handleMetrics))
	s.mux.HandleFunc("/api/templates/", s.requireAuth(s.handleTemplates))

	s.mux.HandleFunc("/api/executions/dead-letters", s.requireAuth(s.handleDeadLetters))

	s.mux.HandleFunc("/dashboard/dead-letters", s.requireAuth(s.handleDeadLetterPage))
	s.mux.HandleFunc("/dashboard/templates/", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/dashboard/templates/")
		if id == "" || id == "/" {
			http.NotFound(w, r)
			return
		}
		s.handleTemplateDetailPage(w, r, id)
	}))
	s.mux.HandleFunc("/dashboard/sandboxes", s.requireAuth(s.handleSandboxPage))
	s.mux.HandleFunc("/dashboard/reviews", s.requireAuth(s.handleReviewQueuePage))

	s.mux.HandleFunc("/chat", s.requireAuth(s.handleChatPage))
	s.mux.HandleFunc("/chat/", s.requireAuth(s.handleChatPageByID))
	s.mux.HandleFunc("/static/", s.handleStaticFiles)

	s.registerWorkstreamRoutes()
	s.registerConnectorRoutes()
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := strings.Split(r.Host, ":")[0]

	// Internal service paths must be reachable from sandbox containers regardless
	// of the Host header (sandboxes call http://orchestrator:8080/...).
	if strings.HasPrefix(r.URL.Path, "/mcp-proxy/") ||
		strings.HasPrefix(r.URL.Path, "/llm-proxy/") ||
		strings.HasPrefix(r.URL.Path, "/git-proxy/") ||
		strings.HasPrefix(r.URL.Path, "/hooks/") {
		s.mux.ServeHTTP(w, r)
		return
	}

	if host == s.cfg.BaseDomain || host == "localhost" || host == "127.0.0.1" {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		s.mux.ServeHTTP(w, r)
		return
	}

	if strings.HasSuffix(host, "."+s.cfg.BaseDomain) {
		subdomain := strings.TrimSuffix(host, "."+s.cfg.BaseDomain)
		if subdomain != "" {
			s.handleSandboxProxy(w, r, subdomain)
			return
		}
	}

	http.NotFound(w, r)
}

type invokeRequest struct {
	TemplateID    string          `json:"template_id"`
	Params        json.RawMessage `json:"params"`
	TriggerSource string          `json:"trigger_source"`
}

func (s *Server) handleInvoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req invokeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.TemplateID == "" {
		writeJSONError(w, "template_id is required", http.StatusBadRequest)
		return
	}

	if !s.templates.Exists(req.TemplateID) {
		writeJSONError(w, "Unknown template: "+req.TemplateID, http.StatusNotFound)
		return
	}

	if req.TriggerSource == "" {
		req.TriggerSource = "api"
	}

	eventID := r.Header.Get("Idempotency-Key")
	if eventID == "" {
		eventID = uuid.New().String()
	}

	ex := &Execution{
		ID:            uuid.New().String(),
		UserID:        userFrom(r).ID,
		EventID:       eventID,
		TriggerType:   "api",
		TriggerSource: req.TriggerSource,
		TemplateID:    req.TemplateID,
		State:         StateReceived,
		Attempt:       1,
		MaxAttempts:   s.cfg.MaxAttempts,
		Params:        req.Params,
		CreatedAt:     now(),
		UpdatedAt:     now(),
	}

	if err := s.orchestrator.SubmitExecution(ex); err != nil {
		if err == ErrDuplicateEventID {
			existing, _ := s.store.GetByState(StateReceived, "event_id = ? AND user_id = ?", eventID, userFrom(r).ID)
			if len(existing) > 0 {
				writeJSON(w, http.StatusOK, map[string]interface{}{
					"execution_id": existing[0].ID,
					"state":        existing[0].State,
					"duplicate":    true,
				})
				return
			}
			writeJSONError(w, "Duplicate event", http.StatusConflict)
			return
		}
		log.Printf("create execution: %v", err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}

	scheme := s.cfg.Scheme
	if scheme == "" {
		scheme = "http"
	}
	pollURL := fmt.Sprintf("%s://%s/api/executions/%s", scheme, r.Host, ex.ID)
	writeJSON(w, http.StatusAccepted, map[string]interface{}{
		"execution_id": ex.ID,
		"state":        ex.State,
		"poll":         pollURL,
	})
}

func (s *Server) handleExecutions(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 3 || parts[0] != "api" || parts[1] != "executions" {
		http.NotFound(w, r)
		return
	}

	if len(parts) == 3 && parts[2] == "pending" {
		s.handlePendingExecutions(w, r)
		return
	}

	if len(parts) == 4 && len(parts[2]) > 0 && parts[3] == "retry" {
		s.handleRetryDeadLetter(w, r, parts[2])
		return
	}

	if len(parts) == 4 && len(parts[2]) > 0 && parts[3] == "reassign" {
		s.handleReassignDeadLetter(w, r, parts[2])
		return
	}

	if len(parts) == 5 && parts[3] == "files" && len(parts[4]) > 0 {
		s.handleExecutionFile(w, r, parts[2], parts[4])
		return
	}

	if len(parts) >= 5 && parts[3] == "chat" && parts[4] == "stream" {
		if r.Method != "GET" {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleChatStream(w, r, parts[2])
		return
	}

	if len(parts) == 4 && parts[3] == "stream" {
		if r.Method != "GET" {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleStream(w, r, parts[2])
		return
	}

	if len(parts) == 4 {
		id := parts[2]
		switch parts[3] {
		case "approve":
			s.handleApprove(w, r, id)
			return
		case "answer":
			s.handleAnswer(w, r, id)
			return
		case "approve-with-edit":
			s.handleApproveWithEdit(w, r, id)
			return
		case "reject":
			s.handleReject(w, r, id)
			return
		case "re-investigate":
			s.handleReinvestigate(w, r, id)
			return
		case "steer":
			s.handleSteer(w, r, id)
			return
		case "takeover":
			s.handleTakeover(w, r, id)
			return
		case "chat":
			s.handleChatHistory(w, r, id)
			return
		case "continue":
			s.handleContinue(w, r, id)
			return
		case "restore":
			s.handleRestore(w, r, id)
			return
		case "stop":
			s.handleStop(w, r, id)
			return
		}
	}

	if r.Method != "GET" {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if len(parts) != 3 {
		http.NotFound(w, r)
		return
	}
	id := parts[2]

	ex, ok := s.loadExecution(w, r, id)
	if !ok {
		return
	}

	var chatLog interface{}
	if len(ex.ChatLog) > 0 {
		json.Unmarshal(ex.ChatLog, &chatLog)
	}

	sandboxURL := ""
	sandboxPassword := ""
	sessionID := ""
	sessionDirectory := ""
	var sb *Sandbox
	if ex.SandboxID != "" {
		sb, _ = s.store.GetSandbox(ex.SandboxID)
		if sb != nil {
			sandboxURL = s.cfg.SandboxURL(sb.Subdomain)
			sandboxPassword = sb.Password
		}
	}
	if ex.SessionID != "" {
		sessionID = ex.SessionID
		if sb != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			oc := NewOpenCodeClient(sb.Password)
			si, err := oc.GetSession(ctx, agentAddr(s.manager, sb.ContainerID), ex.SessionID)
			if err == nil {
				sessionDirectory = si.Directory
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"execution_id":      ex.ID,
		"state":             ex.State,
		"template_id":       ex.TemplateID,
		"attempt":           ex.Attempt,
		"max_attempts":      ex.MaxAttempts,
		"error":             ex.Error,
		"output":            string(ex.Output),
		"chat_log":          chatLog,
		"artifacts":         ex.Artifacts,
		"sandbox_url":       sandboxURL,
		"sandbox_password":  sandboxPassword,
		"session_id":        sessionID,
		"session_directory": sessionDirectory,
		"created_at":        ex.CreatedAt.Format(time.RFC3339),
		"updated_at":        ex.UpdatedAt.Format(time.RFC3339),
		"started_at":        formatTimePtr(ex.StartedAt),
		"completed_at":      formatTimePtr(ex.CompletedAt),
	})
}

func (s *Server) handleListTemplates(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"templates": s.templates.List(),
	})
}

func (s *Server) handleTemplates(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/templates/")
	if path == "" || path == "/" {
		s.handleListTemplates(w, r)
		return
	}
	s.handleTemplateDetail(w, r, path)
}

func (s *Server) handleTemplateDetail(w http.ResponseWriter, r *http.Request, templateID string) {
	if r.Method != "GET" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	tmpl := s.templates.Get(templateID)
	if tmpl == nil {
		writeJSONError(w, "Template not found", http.StatusNotFound)
		return
	}

	pendingCount := 0
	if pending, err := s.store.GetByStateFor(userFrom(r), StateAwaitingApproval, "template_id = ?", templateID); err == nil {
		pendingCount = len(pending)
	}

	deadLetterCount := 0
	if dl, err := s.store.GetByStateFor(userFrom(r), StateDeadLetter, "template_id = ?", templateID); err == nil {
		deadLetterCount = len(dl)
	}

	var credentialInfo []map[string]interface{}
	credRows, err := s.store.DB().Query(
		`SELECT service_name, auth_type FROM credentials WHERE allowed_templates LIKE ?`,
		`%`+templateID+`%`,
	)
	if err == nil {
		defer credRows.Close()
		for credRows.Next() {
			var sn, at string
			if credRows.Scan(&sn, &at) == nil {
				credentialInfo = append(credentialInfo, map[string]interface{}{
					"service_name": sn,
					"auth_type":    at,
				})
			}
		}
	}
	if credentialInfo == nil {
		credentialInfo = []map[string]interface{}{}
	}

	triggers, _ := s.store.ListTriggersByTemplate(templateID)
	var triggerList []map[string]interface{}
	for _, t := range triggers {
		triggerList = append(triggerList, map[string]interface{}{
			"id":           t.ID,
			"source":       t.Source,
			"event_filter": t.EventFilter,
			"cron_expr":    t.CronExpr,
			"enabled":      t.Enabled,
		})
	}
	if triggerList == nil {
		triggerList = []map[string]interface{}{}
	}

	poolInfo := map[string]interface{}{
		"pool_size": tmpl.PoolSize,
	}
	if s.pool != nil {
		poolInfo["active"] = 0
		poolInfo["available"] = 0
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"template": tmpl,
		"execution_counts": map[string]int{
			"pending":     pendingCount,
			"dead_letter": deadLetterCount,
		},
		"credentials": credentialInfo,
		"triggers":    triggerList,
		"pool":        poolInfo,
	})
}

func (s *Server) handleSandboxes(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/sandboxes")
	path = strings.TrimPrefix(path, "/")

	if path == "" {
		s.handleListSandboxes(w, r)
		return
	}

	parts := strings.Split(path, "/")

	// /api/sandboxes/container/{name}/destroy — destroy an untracked Docker container by name
	if len(parts) >= 3 && parts[0] == "container" && parts[2] == "destroy" {
		s.handleDestroyContainerByName(w, r, parts[1])
		return
	}

	if len(parts) >= 2 {
		id := parts[0]
		switch parts[1] {
		case "destroy":
			s.handleDestroySandbox(w, r, id)
			return
		case "pause":
			s.handlePauseSandbox(w, r, id)
			return
		case "resume":
			s.handleResumeSandbox(w, r, id)
			return
		}
	}

	http.NotFound(w, r)
}

func (s *Server) handleDeadLetterPage(w http.ResponseWriter, r *http.Request) {
	execs, err := s.store.GetByStateFor(userFrom(r), StateDeadLetter, "")
	if err != nil {
		log.Printf("dead letter page: %v", err)
		execs = nil
	}

	type dlInfo struct {
		ID          string
		TemplateID  string
		Attempt     int
		MaxAttempts int
		Error       string
		UpdatedAt   string
	}
	var dlList []dlInfo
	for _, ex := range execs {
		dlList = append(dlList, dlInfo{
			ID:          ex.ID,
			TemplateID:  ex.TemplateID,
			Attempt:     ex.Attempt,
			MaxAttempts: ex.MaxAttempts,
			Error:       ex.Error,
			UpdatedAt:   ex.UpdatedAt.Format(time.RFC3339),
		})
	}

	type tmplOpt struct {
		ID   string
		Name string
	}
	var tmplOpts []tmplOpt
	for _, t := range s.templates.List() {
		tmplOpts = append(tmplOpts, tmplOpt{ID: t.ID, Name: t.Name})
	}

	s.renderTemplate(w, "deadletter", map[string]interface{}{
		"Executions": dlList,
		"Templates":  tmplOpts,
	})
}

func (s *Server) handleTemplateDetailPage(w http.ResponseWriter, r *http.Request, templateID string) {
	tmpl := s.templates.Get(templateID)
	if tmpl == nil {
		http.NotFound(w, r)
		return
	}

	pendingCount := 0
	if pending, err := s.store.GetByStateFor(userFrom(r), StateAwaitingApproval, "template_id = ?", templateID); err == nil {
		pendingCount = len(pending)
	}
	deadLetterCount := 0
	if dl, err := s.store.GetByStateFor(userFrom(r), StateDeadLetter, "template_id = ?", templateID); err == nil {
		deadLetterCount = len(dl)
	}

	triggers, _ := s.store.ListTriggersByTemplate(templateID)

	configJSON, _ := json.MarshalIndent(tmpl, "", "  ")

	s.renderTemplate(w, "template-detail", map[string]interface{}{
		"Template": tmpl,
		"ExecutionCounts": map[string]int{
			"pending":     pendingCount,
			"dead_letter": deadLetterCount,
		},
		"Triggers":   triggers,
		"ConfigJSON": string(configJSON),
	})
}

func (s *Server) handleSandboxPage(w http.ResponseWriter, r *http.Request) {
	sandboxes, err := s.store.ListSandboxes(userFrom(r))
	if err != nil {
		log.Printf("sandbox page: %v", err)
		sandboxes = nil
	}

	// Build a map of DB sandboxes, keyed by container name (sb-<id>).
	type sbInfo struct {
		ID         string
		Name       string // Docker container name
		Subdomain  string
		TemplateID string
		Status     string
		LastActive string
		Tracked    bool // false = Docker-only, not in DB
	}
	tracked := make(map[string]*sbInfo)
	var sbList []*sbInfo
	for _, sb := range sandboxes {
		containerName := "sb-" + sb.ID
		info := &sbInfo{
			ID:         sb.ID,
			Name:       containerName,
			Subdomain:  sb.Subdomain,
			TemplateID: sb.TemplateID,
			Status:     sb.Status,
			LastActive: sb.LastActive.Format(time.RFC3339),
			Tracked:    true,
		}
		tracked[containerName] = info
		sbList = append(sbList, info)
	}

	// Reconcile DB status against live Docker state and add untracked containers.
	dockerContainers, err := s.manager.ListContainers("sb-", "sc-")
	if err != nil {
		log.Printf("sandbox page: docker list: %v", err)
	}
	isAdmin := userFrom(r) != nil && userFrom(r).IsAdmin
	for _, dc := range dockerContainers {
		if info, ok := tracked[dc.Name]; ok {
			// Update DB-tracked entry with real Docker status.
			info.Status = dc.Status
		} else if isAdmin {
			// Container exists in Docker but not in DB (e.g. sc- restore containers).
			// Untracked containers have no owner, so only admins see them.
			sbList = append(sbList, &sbInfo{
				ID:      dc.Name,
				Name:    dc.Name,
				Status:  dc.Status,
				Tracked: false,
			})
		}
	}

	// Convert to value slice for template.
	type sbVal struct {
		ID, Name, Subdomain, TemplateID, Status, LastActive string
		Tracked                                             bool
	}
	var vals []sbVal
	for _, v := range sbList {
		vals = append(vals, sbVal{
			ID:         v.ID,
			Name:       v.Name,
			Subdomain:  v.Subdomain,
			TemplateID: v.TemplateID,
			Status:     v.Status,
			LastActive: v.LastActive,
			Tracked:    v.Tracked,
		})
	}

	s.renderTemplate(w, "sandbox-mgmt", map[string]interface{}{
		"Sandboxes": vals,
	})
}

func (s *Server) handleReviewQueuePage(w http.ResponseWriter, r *http.Request) {
	execs, err := s.store.GetByStateFor(userFrom(r), StateAwaitingApproval, "")
	if err != nil {
		log.Printf("review queue page: %v", err)
		execs = nil
	}

	type reviewInfo struct {
		ID            string
		TemplateID    string
		PendingAction *PendingAction
		CreatedAt     string
	}
	var reviewList []reviewInfo
	for _, ex := range execs {
		reviewList = append(reviewList, reviewInfo{
			ID:            ex.ID,
			TemplateID:    ex.TemplateID,
			PendingAction: ex.PendingAction,
			CreatedAt:     ex.CreatedAt.Format(time.RFC3339),
		})
	}

	s.renderTemplate(w, "review-queue", map[string]interface{}{
		"Executions": reviewList,
	})
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	execs, err := s.store.ListExecutions(userFrom(r), 50)
	if err != nil {
		log.Printf("list executions: %v", err)
		execs = nil
	}

	type tmplInfo struct {
		ID          string
		Name        string
		Description string
	}
	var tmpls []tmplInfo
	for _, t := range s.templates.List() {
		tmpls = append(tmpls, tmplInfo{ID: t.ID, Name: t.Name, Description: t.Description})
	}

	type execInfo struct {
		ID         string
		TemplateID string
		State      ExecutionState
		Output     string
		Error      string
		CreatedAt  string
		UpdatedAt  string
	}
	var execList []execInfo
	for _, ex := range execs {
		output := ""
		if len(ex.Output) > 0 {
			output = string(ex.Output)
			if len(output) > 120 {
				output = output[:120] + "..."
			}
		}
		execList = append(execList, execInfo{
			ID:         ex.ID,
			TemplateID: ex.TemplateID,
			State:      ex.State,
			Output:     output,
			Error:      ex.Error,
			CreatedAt:  ex.CreatedAt.Format(time.RFC3339),
			UpdatedAt:  ex.UpdatedAt.Format(time.RFC3339),
		})
	}

	pendingCount := 0
	if pending, err := s.store.GetByStateFor(userFrom(r), StateAwaitingApproval, ""); err == nil {
		pendingCount = len(pending)
	}

	s.renderTemplate(w, "dashboard", map[string]interface{}{
		"Executions":   execList,
		"Templates":    tmpls,
		"PendingCount": pendingCount,
	})
}

func (s *Server) handleSandboxProxy(w http.ResponseWriter, r *http.Request, subdomain string) {
	sb, err := s.store.GetSandboxBySubdomain(subdomain)
	if err != nil || sb == nil {
		http.NotFound(w, r)
		return
	}

	if !s.manager.IsRunning(sb.ContainerID) {
		http.Error(w, "Sandbox is not running", http.StatusServiceUnavailable)
		return
	}

	s.store.UpdateSandboxLastActive(sb.ID)

	targetURL, _ := url.Parse("http://" + agentAddr(s.manager, sb.ContainerID))
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			pr.Out.Host = pr.In.Host
		},
		ModifyResponse: func(r *http.Response) error {
			ct := r.Header.Get("Content-Type")
			if !strings.Contains(ct, "text/html") {
				if s.redactEngine != nil && s.redactEngine.Layer2Config() != nil {
					return s.redactEngine.ModifyResponse(r, s.redactEngine.Layer2Config())
				}
				return nil
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return err
			}
			r.Body.Close()

			nonce := uuid.New().String()
			csp := r.Header.Get("Content-Security-Policy")
			csp = strings.Replace(csp, "script-src ", "script-src 'nonce-"+nonce+"' ", 1)
			r.Header.Set("Content-Security-Policy", csp)

			modelScript := `try{var m=JSON.parse(localStorage.getItem('opencode.global.dat:model')||'{"user":[],"recent":[],"variant":{}}');if(m.user.length===0){m.user=[{"modelID":"~anthropic/claude-sonnet-latest","providerID":"openrouter","visibility":"show"}];m.recent=[{"modelID":"~anthropic/claude-sonnet-latest","providerID":"openrouter"}];localStorage.setItem('opencode.global.dat:model',JSON.stringify(m))}}catch(e){}`
			errScript := `new MutationObserver(function(){var e=document.getElementById("root");if(e&&e.firstElementChild&&e.firstElementChild.querySelector("h1")&&e.firstElementChild.querySelector("h1").textContent==="Something went wrong"){e.firstElementChild.style.display="none"}}).observe(document.documentElement,{childList:true,subtree:true})`
			fix := `<script nonce="` + nonce + `">` + modelScript + errScript + `</script>`
			modified := strings.Replace(string(body), "</body>", fix+"</body>", 1)

			if s.redactEngine != nil && s.redactEngine.Layer2Config() != nil {
				redacted, err := s.redactEngine.RedactResponse([]byte(modified), s.redactEngine.Layer2Config())
				if err == nil {
					modified = string(redacted)
				}
			}

			r.Body = io.NopCloser(strings.NewReader(modified))
			r.ContentLength = int64(len(modified))
			r.Header.Set("Content-Length", strconv.Itoa(len(modified)))
			return nil
		},
	}
	proxy.ServeHTTP(w, r)
}

func (s *Server) renderTemplate(w http.ResponseWriter, name string, data interface{}) {
	var buf bytes.Buffer
	if err := tpls.ExecuteTemplate(&buf, name, data); err != nil {
		log.Printf("render template %s: %v", name, err)
		http.Error(w, "Render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	buf.WriteTo(w)
}

func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	resp := map[string]interface{}{"ok": true, "data": data}
	json.NewEncoder(w).Encode(resp)
}

func writeJSONError(w http.ResponseWriter, msg string, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	resp := map[string]interface{}{"ok": false, "error": msg}
	json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request, executionID string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming not supported", http.StatusInternalServerError)
		return
	}

	ex, ok := s.loadExecution(w, r, executionID)
	if !ok {
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch := s.broker.Subscribe(executionID)
	defer s.broker.Unsubscribe(executionID, ch)

	initial, _ := json.Marshal(map[string]interface{}{
		"state":     ex.State,
		"timestamp": ex.UpdatedAt.Format(time.RFC3339),
	})
	fmt.Fprintf(w, "event: state\ndata: %s\n\n", initial)
	flusher.Flush()

	for {
		select {
		case <-r.Context().Done():
			return
		case state, ok := <-ch:
			if !ok {
				return
			}
			data, _ := json.Marshal(map[string]interface{}{
				"state":     state,
				"timestamp": now().Format(time.RFC3339),
			})
			fmt.Fprintf(w, "event: state\ndata: %s\n\n", data)
			flusher.Flush()
		}
	}
}

func (s *Server) handleTriggers(w http.ResponseWriter, r *http.Request) {
	path := strings.Trim(r.URL.Path, "/")
	parts := strings.Split(path, "/")

	if len(parts) == 2 && parts[0] == "api" && parts[1] == "triggers" {
		switch r.Method {
		case "POST":
			s.handleCreateTrigger(w, r)
		case "GET":
			s.handleListTriggers(w, r)
		default:
			writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}

	if len(parts) == 3 && parts[0] == "api" && parts[1] == "triggers" {
		if r.Method == "PUT" {
			s.handleUpdateTrigger(w, r)
		} else {
			writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}

	http.NotFound(w, r)
}

func (s *Server) handleSandboxArtifacts(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 3 || parts[0] != "api" || parts[1] != "sandbox" {
		http.NotFound(w, r)
		return
	}

	if len(parts) == 4 && parts[3] == "artifacts" {
		s.handleArtifactList(w, r, parts[2])
		return
	}

	if len(parts) == 5 && parts[3] == "artifacts" {
		s.handleArtifactDownload(w, r, parts[2], parts[4])
		return
	}

	http.NotFound(w, r)
}

func (s *Server) handleStaticFiles(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/static/")
	switch path {
	case "chat.js":
		w.Header().Set("Content-Type", "application/javascript")
		w.Write([]byte(chatJS))
	case "chat.css":
		w.Header().Set("Content-Type", "text/css")
		w.Write([]byte(chatCSS))
	case "marked.min.js":
		w.Header().Set("Content-Type", "application/javascript")
		w.Write([]byte(markedJS))
	case "highlight.min.js":
		w.Header().Set("Content-Type", "application/javascript")
		w.Write([]byte(highlightJS))
	case "dompurify.min.js":
		w.Header().Set("Content-Type", "application/javascript")
		w.Write([]byte(dompurifyJS))
	case "highlight-github-dark.min.css":
		w.Header().Set("Content-Type", "text/css")
		w.Write([]byte(highlightCSS))
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleChatPage(w http.ResponseWriter, r *http.Request) {
	tmplList := s.templates.List()
	templates := make([]map[string]interface{}, 0, len(tmplList))
	for _, t := range tmplList {
		templates = append(templates, map[string]interface{}{
			"ID":          t.ID,
			"Name":        t.Name,
			"Version":     t.Version,
			"Description": t.Description,
			"Strategy":    t.Strategy,
			"Params":      t.Params,
			"Examples":    t.Examples,
			"Model":       t.Model,
			"Tools":       t.CredentialRequirements,
			"DataSources": t.DataSources,
		})
	}

	recentExecs := s.chatRecentExecutions(r)

	templatesJSON, _ := json.Marshal(templates)
	recentExecsJSON, _ := json.Marshal(recentExecs)

	s.renderTemplate(w, "chat", map[string]interface{}{
		"ExecutionID":      "",
		"Templates":        template.JS(templatesJSON),
		"RecentExecutions": template.JS(recentExecsJSON),
		"InitialMode":      "new",
	})
}

func (s *Server) handleChatPageByID(w http.ResponseWriter, r *http.Request) {
	execID := strings.TrimPrefix(r.URL.Path, "/chat/")
	execID = strings.TrimSuffix(execID, "/")
	if execID == "" {
		s.handleChatPage(w, r)
		return
	}

	ex, err := s.store.GetExecution(execID)
	if err != nil || ex == nil || !userFrom(r).CanAccess(ex.UserID) {
		http.NotFound(w, r)
		return
	}

	tmplList := s.templates.List()
	templates := make([]map[string]interface{}, 0, len(tmplList))
	for _, t := range tmplList {
		templates = append(templates, map[string]interface{}{
			"ID":          t.ID,
			"Name":        t.Name,
			"Version":     t.Version,
			"Description": t.Description,
			"Strategy":    t.Strategy,
			"Params":      t.Params,
			"Examples":    t.Examples,
			"Model":       t.Model,
			"Tools":       t.CredentialRequirements,
			"DataSources": t.DataSources,
		})
	}

	recentExecs := s.chatRecentExecutions(r)

	sandboxAlive, _, _ := s.getContainerStatus(ex)
	mode := s.chatMode(ex, sandboxAlive)

	templatesJSON, _ := json.Marshal(templates)
	recentExecsJSON, _ := json.Marshal(recentExecs)

	var workstream interface{}
	if info, ok := s.store.ExecutionWorkstreamInfo(execID); ok {
		workstream = map[string]string{"ID": info.WorkstreamID, "Title": info.Title}
	}

	s.renderTemplate(w, "chat", map[string]interface{}{
		"ExecutionID":      execID,
		"Workstream":       workstream,
		"Templates":        template.JS(templatesJSON),
		"RecentExecutions": template.JS(recentExecsJSON),
		"InitialMode":      mode,
	})
}

// chatRecentExecutions builds the chat sidebar list. Executions that belong
// to a workstream are named after it, so a bare "worker" says which one.
func (s *Server) chatRecentExecutions(r *http.Request) []map[string]interface{} {
	out := []map[string]interface{}{}
	execs, err := s.store.ListExecutions(userFrom(r), 20)
	if err != nil {
		return out
	}
	for _, ex := range execs {
		item := map[string]interface{}{
			"ID":         ex.ID,
			"TemplateID": ex.TemplateID,
			"State":      ex.State,
			"CreatedAt":  ex.CreatedAt.Format(time.RFC3339),
			"UpdatedAt":  ex.UpdatedAt.Format(time.RFC3339),
		}
		if info, ok := s.store.ExecutionWorkstreamInfo(ex.ID); ok {
			item["Name"] = info.Label()
		}
		out = append(out, item)
	}
	return out
}

func formatTimePtr(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format(time.RFC3339)
}
