package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"agentorbit/internal/connectors"
	"agentorbit/internal/factory"
)

func (s *Server) registerWorkstreamRoutes() {
	s.registerSPARoutes()
	s.mux.HandleFunc("/api/workstreams", s.requireAuth(s.handleWorkstreams))
	s.mux.HandleFunc("/api/workstreams/", s.requireAuth(s.handleWorkstreams))
	s.mux.HandleFunc("/api/factories", s.requireAuth(s.handleFactoriesList))
	s.mux.HandleFunc("/api/factories/", s.requireAuth(s.handleFactoryEditor))
	s.mux.HandleFunc("/api/pr-inbox", s.requireAuth(s.handlePRInbox))
	s.registerHostRoutes()
}

// SetWorkstreams replaces the workstream manager (main wires the one it also
// gives to the sandbox manager).
func (s *Server) SetWorkstreams(w *WorkstreamManager) {
	s.workstreams = w
	s.wireConnectorResolver()
}

type createWorkstreamRequest struct {
	Title   string `json:"title"`
	RepoURL string `json:"repo_url"`
	Goal    string `json:"goal"`
	// Wizard fields: a factory (id or name; its published version is pinned
	// and its x-agentorbit settings apply) and the involvement choice, which
	// maps to autonomy and overrides the factory's. Starter is the
	// pre-factory name of Factory (built-in factories keep the starter ids).
	Factory  string `json:"factory,omitempty"`
	Starter  string `json:"starter,omitempty"`
	Autonomy string `json:"autonomy,omitempty"`
}

func (s *Server) handleWorkstreams(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/") // api workstreams [id [sub]]
	switch {
	case len(parts) == 3 && parts[2] == "preflight" && r.Method == http.MethodPost:
		s.handleWorkstreamPreflight(w, r)
	case len(parts) == 2:
		switch r.Method {
		case http.MethodPost:
			s.handleCreateWorkstream(w, r)
		case http.MethodGet:
			list, err := s.workstreams.List(userFrom(r))
			if err != nil {
				log.Printf("list workstreams: %v", err)
				writeJSONError(w, "Internal error", http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, list)
		default:
			writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	case len(parts) == 3 && r.Method == http.MethodGet:
		if ws, ok := s.loadWorkstream(w, r, parts[2]); ok {
			s.writeWorkstreamView(w, ws)
		}
	case len(parts) == 3 && r.Method == http.MethodPatch:
		var req struct {
			Title    *string        `json:"title"`
			Pinned   *bool          `json:"pinned"`
			Settings map[string]any `json:"settings"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		ws, err := s.workstreams.UpdateWorkstream(userFrom(r), parts[2], req.Title, req.Pinned, req.Settings)
		s.writeWorkstreamResult(w, parts[2], ws, err)
	case len(parts) == 4 && r.Method == http.MethodPost && parts[3] == "state":
		var req struct {
			State string `json:"state"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		ws, err := s.workstreams.SetStateFor(userFrom(r), parts[2], req.State)
		s.writeWorkstreamResult(w, parts[2], ws, err)
	case len(parts) == 4 && r.Method == http.MethodPost && parts[3] == "retry":
		ws, ok := s.loadWorkstream(w, r, parts[2])
		if !ok {
			return
		}
		var req struct {
			FactoryVersionID string `json:"factory_version_id"`
		}
		if r.ContentLength != 0 {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSONError(w, "Invalid request body", http.StatusBadRequest)
				return
			}
		}
		updated, err := s.workstreams.RetryLead(ws.ID, req.FactoryVersionID)
		switch {
		case errors.Is(err, ErrNotFailed):
			writeJSONError(w, err.Error(), http.StatusConflict)
		case errors.Is(err, ErrInvalidWorkstream):
			writeJSONError(w, err.Error(), http.StatusBadRequest)
		case err != nil:
			log.Printf("retry lead %s: %v", ws.ID, err)
			writeJSONError(w, "Could not start the lead: "+err.Error(), http.StatusInternalServerError)
		default:
			s.writeWorkstreamView(w, updated)
		}
	case len(parts) == 4 && r.Method == http.MethodPost && parts[3] == "messages":
		ws, ok := s.loadWorkstream(w, r, parts[2])
		if !ok {
			return
		}
		var req struct {
			Text  string `json:"text"`
			Queue bool   `json:"queue"` // always queued until Phase 4 adds mid-turn interrupt
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		answered, err := s.workstreams.SendMessage(ws.ID, userFrom(r).ID, req.Text)
		switch {
		case errors.Is(err, ErrInvalidWorkstream):
			writeJSONError(w, "text is required", http.StatusBadRequest)
		case err != nil:
			log.Printf("workstream message %s: %v", ws.ID, err)
			writeJSONError(w, "Internal error", http.StatusInternalServerError)
		default:
			writeJSON(w, http.StatusAccepted, map[string]any{"queued": !answered, "answered": answered})
		}
	case len(parts) == 4 && r.Method == http.MethodGet && parts[3] == "agents":
		ws, ok := s.loadWorkstream(w, r, parts[2])
		if !ok {
			return
		}
		agents, err := s.workstreams.ListAgents(ws.ID)
		if err != nil {
			log.Printf("list agents %s: %v", ws.ID, err)
			writeJSONError(w, "Internal error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, agents)
	case len(parts) == 6 && r.Method == http.MethodPost && parts[3] == "agents" && parts[5] == "interrupt":
		ws, ok := s.loadWorkstream(w, r, parts[2])
		if !ok {
			return
		}
		err := s.workstreams.InterruptAgent(r.Context(), ws.ID, parts[4], "the user")
		switch {
		case errors.Is(err, ErrInvalidWorkstream):
			writeJSONError(w, "Agent not found in this workstream", http.StatusNotFound)
		case errors.Is(err, ErrAgentNotRunning):
			writeJSONError(w, "Agent is not running a turn", http.StatusConflict)
		case err != nil:
			log.Printf("interrupt %s/%s: %v", ws.ID, parts[4], err)
			writeJSONError(w, "Internal error", http.StatusInternalServerError)
		default:
			writeJSON(w, http.StatusOK, map[string]any{"interrupted": parts[4]})
		}
	case len(parts) == 3 && r.Method == http.MethodDelete:
		err := s.workstreams.Delete(userFrom(r), parts[2])
		switch {
		case errors.Is(err, ErrWorkstreamNotFound):
			writeJSONError(w, "Workstream not found", http.StatusNotFound)
		case errors.Is(err, ErrWorkstreamBusy):
			writeJSONError(w, "workstream has running agents: stop them or wait for them to finish before deleting", http.StatusConflict)
		case err != nil:
			log.Printf("delete workstream %s: %v", parts[2], err)
			writeJSONError(w, "Internal error", http.StatusInternalServerError)
		default:
			writeJSON(w, http.StatusOK, map[string]any{"deleted": parts[2]})
		}
	case len(parts) >= 4 && len(parts) <= 6 && parts[3] == "automations":
		s.handleWorkstreamAutomations(w, r, parts)
	case len(parts) >= 4 && len(parts) <= 6 && parts[3] == "prs":
		s.handleWorkstreamPRs(w, r, parts)
	case len(parts) >= 5 && r.Method == http.MethodPut && parts[3] == "files":
		s.handleWorkstreamFilePut(w, r, parts[2], strings.Join(parts[4:], "/"))
	case len(parts) >= 6 && r.Method == http.MethodPost && parts[3] == "files" && parts[len(parts)-1] == "comments":
		s.handleWorkstreamFileComment(w, r, parts[2], strings.Join(parts[4:len(parts)-1], "/"))
	case len(parts) >= 4 && r.Method == http.MethodGet && parts[3] == "files":
		s.handleWorkstreamFiles(w, r, parts[2], strings.Join(parts[4:], "/"))
	case len(parts) == 4 && r.Method == http.MethodGet && parts[3] == "tasks":
		ws, ok := s.loadWorkstream(w, r, parts[2])
		if !ok {
			return
		}
		tasks, err := s.workstreams.ListTasks(ws.ID)
		if err != nil {
			log.Printf("list tasks %s: %v", ws.ID, err)
			writeJSONError(w, "Internal error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, tasks)
	case len(parts) == 4 && r.Method == http.MethodGet && parts[3] == "waiting":
		ws, ok := s.loadWorkstream(w, r, parts[2])
		if !ok {
			return
		}
		waiting, err := s.workstreams.Waiting(ws.ID)
		if err != nil {
			log.Printf("waiting %s: %v", ws.ID, err)
			writeJSONError(w, "Internal error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, waiting)
	case len(parts) == 4 && r.Method == http.MethodGet && parts[3] == "events":
		if ws, ok := s.loadWorkstream(w, r, parts[2]); ok {
			s.handleWorkstreamEvents(w, r, ws)
		}
	case len(parts) == 4 && r.Method == http.MethodGet && parts[3] == "activity":
		ws, ok := s.loadWorkstream(w, r, parts[2])
		if !ok {
			return
		}
		before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
		limit := 50
		if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 {
			limit = min(n, 200)
		}
		rows, err := s.workstreams.store.ListActivity(ws.ID, before, limit)
		if err != nil {
			log.Printf("list activity %s: %v", ws.ID, err)
			writeJSONError(w, "Internal error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, rows)
	case len(parts) == 4 && r.Method == http.MethodGet && parts[3] == "notifications":
		ws, ok := s.loadWorkstream(w, r, parts[2])
		if !ok {
			return
		}
		list, err := s.workstreams.ListNotifications(ws.ID, r.URL.Query().Get("unacked") == "1")
		if err != nil {
			log.Printf("list notifications %s: %v", ws.ID, err)
			writeJSONError(w, "Internal error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, list)
	case len(parts) >= 5 && r.Method == http.MethodPost && parts[3] == "notifications" && parts[4] == "ack" && len(parts) <= 6:
		// POST .../notifications/ack acknowledges all; .../ack/{id} one.
		ws, ok := s.loadWorkstream(w, r, parts[2])
		if !ok {
			return
		}
		var id int64
		if len(parts) == 6 {
			var err error
			if id, err = strconv.ParseInt(parts[5], 10, 64); err != nil || id <= 0 {
				writeJSONError(w, "Invalid notification id", http.StatusBadRequest)
				return
			}
		}
		n, err := s.workstreams.AckNotifications(ws.ID, id)
		if err != nil {
			log.Printf("ack notifications %s: %v", ws.ID, err)
			writeJSONError(w, "Internal error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"acked": n})
	case len(parts) == 4 && r.Method == http.MethodGet && parts[3] == "usage":
		s.handleWorkstreamUsage(w, r, parts[2])
	case len(parts) >= 2:
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) writeWorkstreamResult(w http.ResponseWriter, id string, ws *Workstream, err error) {
	switch {
	case errors.Is(err, ErrWorkstreamNotFound):
		writeJSONError(w, "Workstream not found", http.StatusNotFound)
	case errors.Is(err, ErrInvalidWorkstream):
		writeJSONError(w, err.Error(), http.StatusBadRequest)
	case err != nil:
		log.Printf("update workstream %s: %v", id, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
	default:
		s.writeWorkstreamView(w, ws)
	}
}

// workstreamView is a workstream with its typed settings, so the SPA can
// read them in the same call.
type workstreamView struct {
	*Workstream
	Settings WorkstreamSettings `json:"settings"`
	// FactoryVersion is the pinned version; NewerFactoryVersion the
	// factory's published version when newer (offered by Retry).
	FactoryVersion      *FactoryVersionRef `json:"factory_version,omitempty"`
	NewerFactoryVersion *FactoryVersionRef `json:"newer_factory_version,omitempty"`
}

func (s *Server) writeWorkstreamView(w http.ResponseWriter, ws *Workstream) {
	st, err := s.workstreams.store.GetSettings(ws.ID)
	if err != nil {
		log.Printf("get settings %s: %v", ws.ID, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	st.Notifications = st.Notifications.masked()
	pinned, newer := s.workstreams.PinnedAndNewer(ws)
	writeJSON(w, http.StatusOK, workstreamView{ws, st, pinned, newer})
}

// createFactory returns the published factory version a create (or
// preflight) request names: its factory, else its starter, else the default
// factory. nil when factories are not enabled and none is named. msg is a
// 400 answer.
func (s *Server) createFactory(factoryName, starter string) (c *factory.Compiled, msg string) {
	name := factoryName
	if name == "" {
		name = starter
	}
	reg := s.workstreams.Factories()
	if reg == nil {
		if name != "" {
			return nil, "factories are not enabled"
		}
		return nil, ""
	}
	if name == "" {
		name = DefaultFactory
	}
	c, err := reg.Published(name)
	if err != nil {
		return nil, "unknown factory"
	}
	return c, ""
}

// workstreamPreflight checks the factory's connectors and the repository for
// the user (connectors.Preflighter). Without a catalog (no
// CREDENTIAL_MASTER_KEY) there is nothing to check: it can start.
func (s *Server) workstreamPreflight(ctx context.Context, userID string, c *factory.Compiled, repoURL string) (connectors.PreflightResult, error) {
	if s.preflight == nil {
		return connectors.PreflightResult{Connectors: []connectors.PreflightConnector{}, CanStart: true}, nil
	}
	var needs []connectors.Need
	if c != nil {
		for _, n := range c.Factory.ConnectorNeeds() {
			needs = append(needs, connectors.Need{Name: n.Name, Required: n.Required})
		}
	}
	res, err := s.preflight.Preflight(ctx, userID, needs, repoURL)
	if err != nil {
		return res, err
	}
	s.applySharedRepoPolicy(userID, &res)
	return res, nil
}

// applySharedRepoPolicy fails the repository check when the repository is
// reachable only with the shared GitHub connection and the user may not use
// it there (SharedRepoPolicy: not an admin, not in GITHUB_REPO_ALLOWLIST).
// Creating the workstream would be refused, so the wizard must not show the
// repository as ready.
func (s *Server) applySharedRepoPolicy(userID string, res *connectors.PreflightResult) {
	rc := res.Repo
	if rc == nil || !rc.OK || rc.CheckedWith != connectors.SourceShared {
		return
	}
	owner, name, ok := strings.Cut(rc.Repo, "/")
	if !ok {
		return
	}
	repo := GitRepo{Owner: owner, Name: name}
	if repoAllowed(s.cfg.GitHubRepoAllowlist, repo) || s.store.UserIsAdmin(userID) {
		return
	}
	rc.OK = false
	rc.Error = sharedRepoRefused(repo).Error()
	res.CanStart = false
}

// handleWorkstreamPreflight serves POST /api/workstreams/preflight
// {factory, repo_url}: what the wizard shows under the chosen factory, and
// whether Start is allowed. People only: an agent has no use for it.
func (s *Server) handleWorkstreamPreflight(w http.ResponseWriter, r *http.Request) {
	if !s.humanOnly(w, r) {
		return
	}
	var req struct {
		Factory string `json:"factory"`
		Starter string `json:"starter"`
		RepoURL string `json:"repo_url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSONError(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	c, msg := s.createFactory(req.Factory, req.Starter)
	if msg != "" {
		writeJSONError(w, msg, http.StatusBadRequest)
		return
	}
	res, err := s.workstreamPreflight(r.Context(), userFrom(r).ID, c, req.RepoURL)
	if err != nil {
		log.Printf("workstream preflight: %v", err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// writePreflightConflict answers a create that can't start: 409 with the
// reason and the same body as the preflight route, so the wizard can show
// the checklist.
func writePreflightConflict(w http.ResponseWriter, res connectors.PreflightResult) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	json.NewEncoder(w).Encode(map[string]any{
		"ok": false, "error": "This workstream can't start yet: " + res.Problem() + ".", "data": res,
	})
}

func (s *Server) handleCreateWorkstream(w http.ResponseWriter, r *http.Request) {
	var req createWorkstreamRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Title) == "" {
		writeJSONError(w, "title is required", http.StatusBadRequest)
		return
	}
	c, msg := s.createFactory(req.Factory, req.Starter)
	if msg != "" {
		writeJSONError(w, msg, http.StatusBadRequest)
		return
	}
	settings := map[string]any{}
	versionID := ""
	if c != nil {
		versionID = c.Version.ID
		settings = factorySettings(c.Factory.XAgentOrbit)
	}
	if req.Autonomy != "" {
		settings["autonomy"] = req.Autonomy
	}
	if err := s.checkWorkstreamRepo(r.Context(), userFrom(r), req.RepoURL); err != nil {
		code := http.StatusForbidden
		if errors.Is(err, ErrInvalidWorkstream) {
			code = http.StatusBadRequest
		}
		writeJSONError(w, strings.TrimPrefix(err.Error(), ErrInvalidWorkstream.Error()+": "), code)
		return
	}
	// The same check the wizard ran: a required connector or the repository
	// may have changed since, or the caller skipped the wizard.
	pre, err := s.workstreamPreflight(r.Context(), userFrom(r).ID, c, req.RepoURL)
	if err != nil {
		log.Printf("create workstream: preflight: %v", err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	if !pre.CanStart {
		writePreflightConflict(w, pre)
		return
	}
	ws, err := s.workstreams.CreateWorkstreamFrom(userFrom(r).ID, req.Title, req.RepoURL, req.Goal, versionID, settings)
	if errors.Is(err, ErrInvalidWorkstream) {
		msg := strings.TrimPrefix(err.Error(), ErrInvalidWorkstream.Error()+": ")
		writeJSONError(w, msg, http.StatusBadRequest)
		return
	}
	if err != nil {
		log.Printf("create workstream: %v", err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusCreated, ws)
}

// loadWorkstream fetches a workstream the caller may access (404 otherwise).
func (s *Server) loadWorkstream(w http.ResponseWriter, r *http.Request, id string) (*Workstream, bool) {
	ws, err := s.workstreams.Get(userFrom(r), id)
	if errors.Is(err, ErrWorkstreamNotFound) {
		writeJSONError(w, "Workstream not found", http.StatusNotFound)
		return nil, false
	}
	if err != nil {
		log.Printf("get workstream %s: %v", id, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return nil, false
	}
	return ws, true
}

// handleWorkstreamEvents streams {kind, id} change notifications; clients
// refetch the matching resource.
func (s *Server) handleWorkstreamEvents(w http.ResponseWriter, r *http.Request, ws *Workstream) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming not supported", http.StatusInternalServerError)
		return
	}
	ch := s.workstreams.Subscribe(ws.ID)
	defer s.workstreams.Unsubscribe(ws.ID, ch)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	fmt.Fprint(w, "event: ready\ndata: {}\n\n")

	// Replay what the client missed while disconnected. When the buffer no
	// longer covers the gap, a plain "ready" is enough: the client refetches
	// everything after a reconnect.
	var sent int64
	if last, err := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64); err == nil && last > 0 {
		if missed, ok := s.workstreams.ChangesSince(ws.ID, last); ok {
			sent = last
			for _, c := range missed {
				writeChange(w, c)
				sent = c.Seq
			}
		}
	}
	flusher.Flush()

	heartbeat := time.NewTicker(s.sseHeartbeat())
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case c := <-ch:
			if c.Seq != 0 && c.Seq <= sent {
				continue // already replayed
			}
			writeChange(w, c)
			flusher.Flush()
		}
	}
}

func writeChange(w http.ResponseWriter, c WorkstreamChange) {
	data, _ := json.Marshal(c)
	if c.Seq == 0 { // a draft: no id, so Last-Event-ID keeps pointing at the last real change
		fmt.Fprintf(w, "event: change\ndata: %s\n\n", data)
		return
	}
	fmt.Fprintf(w, "id: %d\nevent: change\ndata: %s\n\n", c.Seq, data)
}

// sseHeartbeat is how often an idle stream writes a comment line, so proxies
// do not close it. Tests shorten it with the heartbeat field.
func (s *Server) sseHeartbeat() time.Duration {
	if s.heartbeat > 0 {
		return s.heartbeat
	}
	return 25 * time.Second
}

// handleWorkstreamFiles lists the shared folder (rel == "") or returns one file.
func (s *Server) handleWorkstreamFiles(w http.ResponseWriter, r *http.Request, id, rel string) {
	ws, ok := s.loadWorkstream(w, r, id)
	if !ok {
		return
	}
	if rel == "" {
		list, err := s.workstreams.ListFiles(ws.ID)
		if err != nil {
			log.Printf("list files %s: %v", ws.ID, err)
			writeJSONError(w, "Internal error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, list)
		return
	}
	if r.URL.Query().Get("raw") == "1" {
		b, ct, err := s.workstreams.ReadRawImage(ws.ID, rel)
		if err != nil {
			writeJSONError(w, "File not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
		w.Write(b)
		return
	}
	fc, err := s.workstreams.ReadFile(ws.ID, rel)
	if errors.Is(err, ErrFileNotFound) {
		writeJSONError(w, "File not found", http.StatusNotFound)
		return
	}
	if err != nil {
		log.Printf("read file %s/%s: %v", ws.ID, rel, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, fc)
}

// handleFactoriesList serves GET /api/factories: the published factories for
// the wizard. GET ?all=1 (the editor's list) and POST go to the editor API.
func (s *Server) handleFactoriesList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Query().Get("all") != "" {
		s.handleFactoryEditor(w, r)
		return
	}
	reg := s.workstreams.Factories()
	if reg == nil {
		writeJSON(w, http.StatusOK, []FactorySummary{})
		return
	}
	list, err := publishedFactories(reg, s.knownConnectors(r.Context()))
	if err != nil {
		log.Printf("list factories: %v", err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// handleFactoryEditor serves the factory editor API (internal/factory.Handler).
func (s *Server) handleFactoryEditor(w http.ResponseWriter, r *http.Request) {
	reg := s.workstreams.Factories()
	if reg == nil {
		writeJSONError(w, "factories are not enabled", http.StatusServiceUnavailable)
		return
	}
	h := &factory.Handler{Store: reg.Store(), User: func(r *http.Request) string {
		if u := userFrom(r); u != nil {
			return u.ID
		}
		return ""
	}, UnknownConnectors: s.unknownConnectors}
	h.ServeHTTP(w, r)
}

// handleWorkstreamFilePut writes a shared file. It needs If-Match: <etag> to
// replace a file or If-None-Match: * to create one (412 on conflict).
func (s *Server) handleWorkstreamFilePut(w http.ResponseWriter, r *http.Request, id, rel string) {
	ws, ok := s.loadWorkstream(w, r, id)
	if !ok {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxFileWrite+1))
	if err != nil {
		writeJSONError(w, "File too large (limit 256 KiB)", http.StatusRequestEntityTooLarge)
		return
	}
	ifNone := strings.TrimSpace(r.Header.Get("If-None-Match")) == "*"
	etag, err := s.workstreams.WriteFile(ws.ID, rel, r.Header.Get("If-Match"), ifNone, body)
	switch {
	case errors.Is(err, ErrFileNotFound):
		writeJSONError(w, "File not found", http.StatusNotFound)
	case errors.Is(err, ErrFileForbidden):
		writeJSONError(w, "This path cannot be written", http.StatusForbidden)
	case errors.Is(err, ErrFileTooLarge):
		writeJSONError(w, "File too large (limit 256 KiB)", http.StatusRequestEntityTooLarge)
	case errors.Is(err, ErrFilePrecondition):
		writeJSONError(w, err.Error(), http.StatusPreconditionRequired)
	case errors.Is(err, ErrFileConflict):
		writeJSONError(w, "The file changed since you opened it", http.StatusPreconditionFailed)
	case err != nil:
		log.Printf("write file %s/%s: %v", ws.ID, rel, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
	default:
		w.Header().Set("ETag", etag)
		writeJSON(w, http.StatusOK, map[string]any{"path": strings.Trim(rel, "/"), "etag": etag})
	}
}

// handleWorkstreamFileComment sends the lead a comment about a shared file.
func (s *Server) handleWorkstreamFileComment(w http.ResponseWriter, r *http.Request, id, rel string) {
	ws, ok := s.loadWorkstream(w, r, id)
	if !ok {
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSONError(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	err := s.workstreams.CommentOnFile(ws.ID, userFrom(r).ID, rel, req.Text)
	switch {
	case errors.Is(err, ErrFileNotFound):
		writeJSONError(w, "File not found", http.StatusNotFound)
	case errors.Is(err, ErrInvalidWorkstream):
		writeJSONError(w, err.Error(), http.StatusBadRequest)
	case err != nil:
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
	default:
		writeJSON(w, http.StatusAccepted, map[string]any{"queued": true})
	}
}

// checkWorkstreamRepo decides whether u may start a workstream on repoURL.
// The workstream's agents clone and push it, and open PRs on it, with the
// owner's GitHub connection or else the shared one, an admin's token. A user
// who is not an admin and has no GitHub connection of their own may use only
// the repositories an admin allowed (GITHUB_REPO_ALLOWLIST); the git proxy and
// the GitHub client apply the same rule on every call (SharedRepoPolicy). A
// repoURL that is not owner/repo is invalid for everyone (ErrInvalidWorkstream).
func (s *Server) checkWorkstreamRepo(ctx context.Context, u *User, repoURL string) error {
	if strings.TrimSpace(repoURL) == "" {
		return nil
	}
	repo, err := ParseGitRepo(repoURL)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidWorkstream, err)
	}
	if u != nil && u.IsAdmin {
		return nil
	}
	if repoAllowed(s.cfg.GitHubRepoAllowlist, repo) {
		return nil
	}
	// The user's own GitHub connection acts as them; the preflight checks it
	// can reach the repository. Only the shared connection is limited.
	if u != nil && s.conns != nil {
		if res, err := s.conns.Resolve(ctx, connectors.Caller{UserID: u.ID}, GitHubCredential); err == nil && res.Source == connectors.SourceYours {
			return nil
		}
	}
	return sharedRepoRefused(repo)
}

// repoAllowed reports whether repo matches an allowlist entry: "owner/repo"
// or "owner/*", case-insensitively, as GitHub treats names.
func repoAllowed(list []string, repo GitRepo) bool {
	for _, e := range list {
		owner, name, ok := strings.Cut(strings.TrimSpace(e), "/")
		if !ok || owner == "" || name == "" {
			continue
		}
		if strings.EqualFold(owner, repo.Owner) && (name == "*" || strings.EqualFold(name, repo.Name)) {
			return true
		}
	}
	return false
}
