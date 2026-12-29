package internal

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func buildChatResponse(ex *Execution, mode string) map[string]interface{} {
	var messages interface{}
	if len(ex.Conversation) > 0 {
		var parsed interface{}
		if err := json.Unmarshal(ex.Conversation, &parsed); err == nil {
			messages = parsed
		}
	}
	if messages == nil && len(ex.ChatLog) > 0 {
		var parsed interface{}
		if err := json.Unmarshal(ex.ChatLog, &parsed); err == nil {
			messages = parsed
		}
	}

	resp := map[string]interface{}{
		"messages":    messages,
		"mode":        mode,
		"continuable": mode == "continue",
		"has_session": ex.SessionPath != "",
		"state":       string(ex.State),
		"template_id": ex.TemplateID,
	}

	if (ex.State == StateFailed || ex.State == StateDeadLetter) && ex.Error != "" {
		resp["error"] = ex.Error
	}

	if ex.PendingAction != nil && ex.State == StateAwaitingApproval {
		gate := map[string]interface{}{
			"permission_id": ex.PendingAction.PermissionID,
			"title":         ex.PendingAction.Title,
			"tool_type":     ex.PendingAction.Tool,
			"agent_draft":   ex.PendingAction.AgentDraft,
			"timestamp":     ex.PendingAction.GatedAt.Format(time.RFC3339),
		}
		if len(ex.PendingAction.Args) > 0 {
			gate["args"] = json.RawMessage(ex.PendingAction.Args)
		}
		resp["pending_gate"] = gate
	}

	return resp
}

func (s *Server) getContainerStatus(ex *Execution) (alive bool, addr string, password string) {
	containerName := "sb-" + ex.ID
	alive = s.manager.IsRunning(containerName)
	if alive {
		addr = agentAddr(s.manager, containerName)
		if ex.SandboxID != "" {
			sb, _ := s.store.GetSandbox(ex.SandboxID)
			if sb != nil {
				password = sb.Password
			}
		}
	}
	return
}

func determineMode(ex *Execution, sandboxAlive bool) string {
	switch {
	case ex.State == StateExecuting:
		return "steer"
	case ex.State == StateAwaitingApproval:
		return "gate"
	case ex.State.IsTerminal():
		if ex.SessionPath != "" || len(ex.ChatLog) > 0 {
			return "continue"
		}
		return "view"
	}
	return "view"
}

// refuseWorkstreamAgent answers 409 and returns true when ex belongs to a
// workstream. Those agents are driven by the workstream (the lead wakes and
// resumes them); a person messaging one directly would bypass the lead or run
// a second turn beside it. Answering questions and approving gates, which the
// workstream page offers, are separate routes and stay open.
func (s *Server) refuseWorkstreamAgent(w http.ResponseWriter, ex *Execution) bool {
	if s.store.ExecutionWorkstreamID(ex.ID) == "" {
		return false
	}
	writeJSONError(w, "this agent belongs to a workstream and is driven by it: answer its questions and approvals from the workstream page", http.StatusConflict)
	return true
}

// chatMode is determineMode with the workstream rule applied: a workstream
// agent's page is read-only, except that a pending gate can still be answered.
func (s *Server) chatMode(ex *Execution, sandboxAlive bool) string {
	mode := determineMode(ex, sandboxAlive)
	if (mode == "steer" || mode == "continue") && s.store.ExecutionWorkstreamID(ex.ID) != "" {
		return "view"
	}
	return mode
}

func (s *Server) handleChatHistory(w http.ResponseWriter, r *http.Request, execID string) {
	if r.Method != "GET" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ex, ok := s.loadExecution(w, r, execID)
	if !ok {
		return
	}

	sandboxAlive, _, _ := s.getContainerStatus(ex)
	mode := s.chatMode(ex, sandboxAlive)
	resp := buildChatResponse(ex, mode)

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleChatStream(w http.ResponseWriter, r *http.Request, execID string) {
	if r.Method != "GET" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming not supported", http.StatusInternalServerError)
		return
	}

	if _, ok := s.loadExecution(w, r, execID); !ok {
		return
	}

	skipReplay := r.URL.Query().Get("skip_replay") == "1"
	s.chatRelay.Subscribe(execID, w, flusher, r.Context(), skipReplay)
}

func (s *Server) handleContinue(w http.ResponseWriter, r *http.Request, execID string) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Message string `json:"message"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if req.Message == "" {
		writeJSONError(w, "message is required", http.StatusBadRequest)
		return
	}

	ex, ok := s.loadExecution(w, r, execID)
	if !ok {
		return
	}
	if s.refuseWorkstreamAgent(w, ex) {
		return
	}

	relayReady := make(chan struct{})
	containerAddr, sandboxPassword, sessionID, err := s.orchestrator.ContinueExecution(r.Context(), ex, req.Message, relayReady)
	if err != nil {
		close(relayReady) // unblock goroutine if it already started
		writeJSONError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if sessionID != "" {
		s.chatRelay.StartRelay(execID, containerAddr, sandboxPassword, sessionID)
	}
	close(relayReady) // relay is set up — unblock SendMessage goroutine

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":       true,
		"restored": true,
	})
}

func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request, execID string) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ex, ok := s.loadExecution(w, r, execID)
	if !ok {
		return
	}
	if s.refuseWorkstreamAgent(w, ex) {
		return
	}
	if ex.SessionPath == "" {
		writeJSONError(w, "No session to restore", http.StatusBadRequest)
		return
	}
	go s.orchestrator.PreRestoreExecution(ex)
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

func buildConversationJSONFromMessages(msgs []ChatMessage) json.RawMessage {
	if len(msgs) == 0 {
		return nil
	}
	result := make([]ConversationMessage, len(msgs))
	for i, m := range msgs {
		result[i] = ConversationMessage{
			Role:      m.Role,
			Content:   m.Content,
			Timestamp: time.Now().UTC().Format(time.RFC3339),
		}
	}
	b, _ := json.Marshal(result)
	return b
}

func buildConversationJSON(msgs []SessionMessagesResponse) json.RawMessage {
	if len(msgs) == 0 {
		return nil
	}
	result := make([]ConversationMessage, 0, len(msgs))
	for _, m := range msgs {
		role := m.Info.Role
		if role == "" {
			role = "assistant"
		}
		cm := ConversationMessage{
			Role:      role,
			MessageID: m.Info.ID,
			Timestamp: time.Now().UTC().Format(time.RFC3339),
		}
		var contentParts []string
		for _, p := range m.Parts {
			contentParts = append(contentParts, p.Text)
			if p.Tool != "" {
				tc := ToolCallRecord{
					ToolID:   p.CallID,
					ToolName: p.Tool,
					Success:  true,
				}
				if len(p.Input) > 0 {
					tc.Args = string(p.Input)
				}
				if p.Output != "" {
					tc.Result = p.Output
				}
				cm.ToolCalls = append(cm.ToolCalls, tc)
			}
		}
		cm.Content = strings.Join(contentParts, "\n")
		result = append(result, cm)
	}
	b, _ := json.Marshal(result)
	return b
}

// handleExecutionFile serves a file from the execution's sandbox artifact directory.
// Route: GET /api/executions/{id}/files/{filename}
func (s *Server) handleExecutionFile(w http.ResponseWriter, r *http.Request, execID, fileName string) {
	if r.Method != "GET" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if strings.ContainsAny(fileName, "/\\") || strings.Contains(fileName, "..") {
		http.NotFound(w, r)
		return
	}
	ex, err := s.store.GetExecution(execID)
	if err != nil || ex == nil || !userFrom(r).CanAccess(ex.UserID) {
		http.NotFound(w, r)
		return
	}
	base := filepath.Join(s.cfg.DataRoot, "artifacts", execID)
	if !pathTraversalSafe(base, fileName) {
		http.NotFound(w, r)
		return
	}
	// Use ServeContent instead of ServeFile: ServeFile unconditionally redirects
	// any URL ending in "/index.html" to "./" which breaks serving files named index.html.
	f, err := os.Open(filepath.Join(base, fileName))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	http.ServeContent(w, r, fileName, stat.ModTime(), f)
}
