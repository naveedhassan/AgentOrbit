package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"
)

func (s *Server) handleApprove(w http.ResponseWriter, r *http.Request, execID string) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ex, ok := s.loadExecution(w, r, execID)
	if !ok {
		return
	}
	if ex.State != StateAwaitingApproval {
		writeJSONError(w, fmt.Sprintf("Execution is in state %s, not awaiting_approval", ex.State), http.StatusBadRequest)
		return
	}

	if ex.PendingAction == nil {
		writeJSONError(w, "No pending gate", http.StatusBadRequest)
		return
	}

	if ex.PendingAction.Kind == PendingKindQuestion {
		writeJSONError(w, "This is a question; answer it with /answer", http.StatusBadRequest)
		return
	}

	if ex.PendingAction.PermissionID == "" {
		s.deliverAndComplete(w, r, ex)
		return
	}

	sb, err := s.store.GetSandbox(ex.SandboxID)
	if err != nil || sb == nil {
		writeJSONError(w, "Sandbox not found", http.StatusNotFound)
		return
	}

	oc := NewOpenCodeClient(sb.Password)
	containerName := containerNameFrom(ex, sb)
	containerAddr := fmt.Sprintf("%s:4096", containerName)

	if err := oc.RespondPermission(r.Context(), containerAddr, ex.SessionID, ex.PendingAction.PermissionID, "once"); err != nil {
		log.Printf("approve %s: respond permission: %v", execID, err)
		writeJSONError(w, "Failed to respond to permission", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"execution_id": execID,
		"state":        StateExecuting,
	})

	go s.orchestrator.ContinueAfterGate(context.Background(), ex)
}

// handleAnswer answers a question (or a tool gate) the execution is waiting
// on. Body: {"answer": "...", "approved": true}; approved matters for tool
// gates only (default true).
func (s *Server) handleAnswer(w http.ResponseWriter, r *http.Request, execID string) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Answer   string `json:"answer"`
		Approved *bool  `json:"approved"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	ex, ok := s.loadExecution(w, r, execID)
	if !ok {
		return
	}
	if ex.State != StateAwaitingApproval || ex.PendingAction == nil {
		writeJSONError(w, fmt.Sprintf("Execution is in state %s, not awaiting an answer", ex.State), http.StatusConflict)
		return
	}
	if ex.PendingAction.Kind == PendingKindQuestion && strings.TrimSpace(req.Answer) == "" {
		writeJSONError(w, "answer is required", http.StatusBadRequest)
		return
	}
	approved := req.Approved == nil || *req.Approved
	switch err := s.orchestrator.AnswerExecution(context.Background(), ex, req.Answer, approved); {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]interface{}{"execution_id": execID, "state": StateExecuting})
	case errors.Is(err, ErrStateConflict), errors.Is(err, ErrNotAnswerable):
		writeJSONError(w, "Already answered or no longer waiting", http.StatusConflict)
	case errors.Is(err, ErrAnswerExpired):
		writeJSONError(w, "The question expired", http.StatusGone)
	default:
		log.Printf("answer %s: %v", execID, err)
		writeJSONError(w, "Could not resume the execution: "+err.Error(), http.StatusInternalServerError)
	}
}

func (s *Server) deliverAndComplete(w http.ResponseWriter, r *http.Request, ex *Execution) {
	output := ex.Output
	if output == nil {
		output = json.RawMessage("{}")
	}

	if err := s.orchestrator.transition(ex, StateDelivering, "operator approved", &Execution{
		Output: output,
	}); err != nil {
		log.Printf("approve %s: transition to delivering: %v", ex.ID, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}

	if err := s.orchestrator.deliverOutput(r.Context(), ex, output); err != nil {
		log.Printf("approve %s: deliver: %v", ex.ID, err)
	}

	s.orchestrator.transition(ex, StateCompleted, "operator approved", nil)

	containerName := s.orchestrator.containerNameFor(ex)
	if ex.PoolPS == nil {
		if err := s.orchestrator.manager.PreserveSession(context.Background(), ex, containerName, s.orchestrator.cfg.DataRoot); err != nil {
			log.Printf("approve %s: preserve session: %v", ex.ID, err)
		}
	}
	s.orchestrator.cleanupContainer(ex)

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"execution_id": ex.ID,
		"state":        StateCompleted,
	})
}

func (s *Server) handleApproveWithEdit(w http.ResponseWriter, r *http.Request, execID string) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Output json.RawMessage `json:"output"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	ex, ok := s.loadExecution(w, r, execID)
	if !ok {
		return
	}
	if ex.State != StateAwaitingApproval {
		writeJSONError(w, fmt.Sprintf("Execution is in state %s, not awaiting_approval", ex.State), http.StatusBadRequest)
		return
	}

	if ex.PendingAction == nil || ex.PendingAction.PermissionID == "" {
		writeJSONError(w, "No pending permission gate", http.StatusBadRequest)
		return
	}

	sb, err := s.store.GetSandbox(ex.SandboxID)
	if err != nil || sb == nil {
		writeJSONError(w, "Sandbox not found", http.StatusNotFound)
		return
	}

	oc := NewOpenCodeClient(sb.Password)
	containerName := containerNameFrom(ex, sb)
	containerAddr := fmt.Sprintf("%s:4096", containerName)

	if err := oc.RespondPermission(r.Context(), containerAddr, ex.SessionID, ex.PendingAction.PermissionID, "once"); err != nil {
		log.Printf("approve-with-edit %s: respond permission: %v", execID, err)
	}

	output := req.Output
	if output == nil {
		output = ex.Output
	}

	if err := s.orchestrator.transition(ex, StateDelivering, "approved with edit", &Execution{
		Output: output,
	}); err != nil {
		log.Printf("approve-with-edit %s: transition: %v", execID, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}

	if err := s.orchestrator.deliverOutput(r.Context(), ex, output); err != nil {
		log.Printf("approve-with-edit %s: deliver: %v", execID, err)
	}

	s.orchestrator.transition(ex, StateCompleted, "approved with edit", nil)
	s.orchestrator.cleanupContainer(ex)

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"execution_id": execID,
		"state":        StateCompleted,
	})
}

func (s *Server) handleReject(w http.ResponseWriter, r *http.Request, execID string) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ex, ok := s.loadExecution(w, r, execID)
	if !ok {
		return
	}
	if ex.State != StateAwaitingApproval {
		writeJSONError(w, fmt.Sprintf("Execution is in state %s, not awaiting_approval", ex.State), http.StatusBadRequest)
		return
	}

	if ex.PendingAction != nil && ex.PendingAction.PermissionID != "" {
		sb, err := s.store.GetSandbox(ex.SandboxID)
		if err == nil && sb != nil {
			oc := NewOpenCodeClient(sb.Password)
			containerName := containerNameFrom(ex, sb)
			containerAddr := fmt.Sprintf("%s:4096", containerName)
			oc.RespondPermission(r.Context(), containerAddr, ex.SessionID, ex.PendingAction.PermissionID, "reject")
		}
	}

	s.orchestrator.transition(ex, StateRejected, "operator rejected", nil)
	s.orchestrator.cleanupContainer(ex)

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"execution_id": execID,
		"state":        StateRejected,
	})
}

func (s *Server) handleReinvestigate(w http.ResponseWriter, r *http.Request, execID string) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ex, ok := s.loadExecution(w, r, execID)
	if !ok {
		return
	}
	if ex.State != StateAwaitingApproval {
		writeJSONError(w, fmt.Sprintf("Execution is in state %s, not awaiting_approval", ex.State), http.StatusBadRequest)
		return
	}

	s.orchestrator.transition(ex, StateQueued, "re-investigate", &Execution{
		Attempt:    ex.Attempt + 1,
		SandboxID:  "",
		SessionID:  "",
	})

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"execution_id": execID,
		"state":        StateQueued,
	})
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request, execID string) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ex, ok := s.loadExecution(w, r, execID)
	if !ok {
		return
	}
	if ex.State != StateExecuting {
		writeJSONError(w, fmt.Sprintf("Execution is in state %s, cannot stop", ex.State), http.StatusBadRequest)
		return
	}

	if s.chatRelay != nil {
		s.chatRelay.StopRelay(ex.ID)
	}

	if ex.SessionID != "" && ex.SandboxID != "" {
		sb, err := s.store.GetSandbox(ex.SandboxID)
		if err == nil && sb != nil {
			oc := NewOpenCodeClient(sb.Password)
			containerName := containerNameFrom(ex, sb)
			containerAddr := fmt.Sprintf("%s:4096", containerName)
			if err := oc.DeleteSession(r.Context(), containerAddr, ex.SessionID); err != nil {
				log.Printf("stop %s: delete session: %v", execID, err)
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"execution_id": execID,
		"state":        "stopped",
	})
}

func (s *Server) handleSteer(w http.ResponseWriter, r *http.Request, execID string) {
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
	if ex.State != StateExecuting {
		writeJSONError(w, fmt.Sprintf("Execution is in state %s, not executing", ex.State), http.StatusBadRequest)
		return
	}

	var req struct {
		Message string `json:"message"`
		Reason  string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if req.Message == "" {
		writeJSONError(w, "message is required", http.StatusBadRequest)
		return
	}

	if err := s.orchestrator.SteerExecution(execID, req.Message, req.Reason); err != nil {
		log.Printf("steer %s: %v", execID, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"execution_id": execID,
		"state":        StateExecuting,
	})
}

func (s *Server) handlePendingExecutions(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	execs, err := s.store.GetByStateFor(userFrom(r), StateAwaitingApproval, "")
	if err != nil {
		log.Printf("list pending: %v", err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}

	type pendingInfo struct {
		ID            string         `json:"execution_id"`
		TemplateID    string         `json:"template_id"`
		State         ExecutionState `json:"state"`
		PendingAction *PendingAction `json:"pending_action,omitempty"`
		CreatedAt     string         `json:"created_at"`
		UpdatedAt     string         `json:"updated_at"`
	}

	var result []pendingInfo
	for _, ex := range execs {
		result = append(result, pendingInfo{
			ID:            ex.ID,
			TemplateID:    ex.TemplateID,
			State:         ex.State,
			PendingAction: ex.PendingAction,
			CreatedAt:     ex.CreatedAt.Format(time.RFC3339),
			UpdatedAt:     ex.UpdatedAt.Format(time.RFC3339),
		})
	}

	if result == nil {
		result = []pendingInfo{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"executions": result,
	})
}

func (s *Server) handleDeadLetters(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	execs, err := s.store.GetByStateFor(userFrom(r), StateDeadLetter, "")
	if err != nil {
		log.Printf("list dead letters: %v", err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}

	sort.Slice(execs, func(i, j int) bool {
		return execs[i].CreatedAt.After(execs[j].CreatedAt)
	})

	type dlInfo struct {
		ID          string         `json:"execution_id"`
		TemplateID  string         `json:"template_id"`
		State       ExecutionState `json:"state"`
		Attempt     int            `json:"attempt"`
		MaxAttempts int            `json:"max_attempts"`
		Error       string         `json:"error,omitempty"`
		Output      string         `json:"output,omitempty"`
		CreatedAt   string         `json:"created_at"`
		UpdatedAt   string         `json:"updated_at"`
		CompletedAt string         `json:"completed_at,omitempty"`
	}

	var result []dlInfo
	for _, ex := range execs {
		output := ""
		if len(ex.Output) > 0 {
			output = string(ex.Output)
			if len(output) > 200 {
				output = output[:200] + "..."
			}
		}
		result = append(result, dlInfo{
			ID:          ex.ID,
			TemplateID:  ex.TemplateID,
			State:       ex.State,
			Attempt:     ex.Attempt,
			MaxAttempts: ex.MaxAttempts,
			Error:       ex.Error,
			Output:      output,
			CreatedAt:   ex.CreatedAt.Format(time.RFC3339),
			UpdatedAt:   ex.UpdatedAt.Format(time.RFC3339),
			CompletedAt: formatTimePtr(ex.CompletedAt),
		})
	}

	if result == nil {
		result = []dlInfo{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"executions": result,
	})
}

func (s *Server) handleRetryDeadLetter(w http.ResponseWriter, r *http.Request, execID string) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ex, ok := s.loadExecution(w, r, execID)
	if !ok {
		return
	}
	if ex.State != StateDeadLetter {
		writeJSONError(w, fmt.Sprintf("Execution is in state %s, not dead_letter", ex.State), http.StatusBadRequest)
		return
	}

	s.orchestrator.transition(ex, StateQueued, "retried from dead letter", &Execution{
		Attempt: 1,
		Error:   "",
	})

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"execution_id": execID,
		"state":        StateQueued,
	})
}

func (s *Server) handleReassignDeadLetter(w http.ResponseWriter, r *http.Request, execID string) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		TemplateID string `json:"template_id"`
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

	ex, ok := s.loadExecution(w, r, execID)
	if !ok {
		return
	}
	if ex.State != StateDeadLetter {
		writeJSONError(w, fmt.Sprintf("Execution is in state %s, not dead_letter", ex.State), http.StatusBadRequest)
		return
	}

	if err := s.store.UpdateExecutionTemplateID(execID, req.TemplateID); err != nil {
		log.Printf("reassign dead letter %s: update template: %v", execID, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}

	ex.TemplateID = req.TemplateID

	s.orchestrator.transition(ex, StateQueued, "reassigned to "+req.TemplateID, &Execution{
		Attempt: 1,
		Error:   "",
	})

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"execution_id": execID,
		"state":        StateQueued,
	})
}
