package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"
)

func (s *Server) handleExploreSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		TemplateID string          `json:"template_id"`
		Params     json.RawMessage `json:"params"`
	}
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

	sandboxURL, password, sessionID, err := s.orchestrator.CreateSandboxSession(req.TemplateID, "explore-"+req.TemplateID, req.Params)
	if err != nil {
		log.Printf("explore session: %v", err)
		writeJSONError(w, "Failed to create session", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"sandbox_url": sandboxURL,
		"password":    password,
		"session_id":  sessionID,
		"expires_in":  "30m",
	})
}

func (s *Server) handleAssistSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		TemplateID  string          `json:"template_id"`
		CaseContext json.RawMessage `json:"case_context"`
	}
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

	var sandboxURL, password, sessionID string
	var poolTiming map[string]interface{}

	poolFallback := true
	if s.pool != nil {
		start := time.Now()
		ps, aErr := s.pool.Acquire(req.TemplateID)
		elapsed := time.Since(start)
		if aErr == nil {
			poolFallback = false
			sandboxURL = s.cfg.SandboxURL(ps.Subdomain)
			password = ps.Password

			oc := NewOpenCodeClient(ps.Password)
			containerAddr := fmt.Sprintf("%s:4096", ps.ContainerID)

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			sessionID, sErr := oc.CreateSession(ctx, containerAddr, "assist-"+req.TemplateID)
			if sErr != nil {
				s.pool.Release(ps)
				poolFallback = true
			} else {
				poolTiming = map[string]interface{}{
					"acquired":        true,
					"acquire_time_ms": elapsed.Milliseconds(),
				}

				if len(req.CaseContext) > 0 {
					msgCtx, msgCancel := context.WithTimeout(context.Background(), 2*time.Minute)
					defer msgCancel()
					oc.SendMessage(msgCtx, containerAddr, sessionID, fmt.Sprintf("Case context:\n%s", string(req.CaseContext)))
				}
			}
		}
	}

	if poolFallback {
		var err error
		sandboxURL, password, sessionID, err = s.orchestrator.CreateSandboxSession(req.TemplateID, "assist-"+req.TemplateID, req.CaseContext)
		if err != nil {
			log.Printf("assist session (fallback): %v", err)
			writeJSONError(w, "Failed to create session", http.StatusInternalServerError)
			return
		}
		poolTiming = map[string]interface{}{
			"acquired":      false,
			"pool_fallback": true,
		}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"sandbox_url": sandboxURL,
		"password":    password,
		"session_id":  sessionID,
		"pool":        poolTiming,
	})
}

func (s *Server) handleTakeover(w http.ResponseWriter, r *http.Request, execID string) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ex, err := s.store.GetExecution(execID)
	if err != nil {
		log.Printf("takeover %s: %v", execID, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	if ex == nil {
		writeJSONError(w, "Execution not found", http.StatusNotFound)
		return
	}

	if ex.State != StateExecuting && ex.State != StateAwaitingApproval {
		writeJSONError(w, fmt.Sprintf("Execution is in state %s, not executing or awaiting_approval", ex.State), http.StatusBadRequest)
		return
	}

	sb, err := s.store.GetSandbox(ex.SandboxID)
	if err != nil || sb == nil {
		writeJSONError(w, "Sandbox not found", http.StatusNotFound)
		return
	}

	sandboxURL := s.cfg.SandboxURL(sb.Subdomain)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"sandbox_url": sandboxURL,
		"session_id":  ex.SessionID,
		"password":    sb.Password,
		"state":       ex.State,
	})
}
