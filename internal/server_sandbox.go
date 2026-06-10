package internal

import (
	"fmt"
	"log"
	"net/http"
	"time"
)

func (s *Server) handleListSandboxes(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	sandboxes, err := s.store.ListSandboxes()
	if err != nil {
		log.Printf("list sandboxes: %v", err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}

	type sbInfo struct {
		ID          string `json:"id"`
		Subdomain   string `json:"subdomain"`
		ContainerID string `json:"container_id"`
		TemplateID  string `json:"template_id"`
		Status      string `json:"status"`
		LastActive  string `json:"last_active"`
		CreatedAt   string `json:"created_at"`
		ContainerIP string `json:"container_ip,omitempty"`
	}

	var result []sbInfo
	for _, sb := range sandboxes {
		result = append(result, sbInfo{
			ID:          sb.ID,
			Subdomain:   sb.Subdomain,
			ContainerID: sb.ContainerID,
			TemplateID:  sb.TemplateID,
			Status:      sb.Status,
			LastActive:  sb.LastActive.Format(time.RFC3339),
			CreatedAt:   sb.CreatedAt.Format(time.RFC3339),
			ContainerIP: sb.ContainerIP,
		})
	}

	if result == nil {
		result = []sbInfo{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"sandboxes": result,
	})
}

func (s *Server) handleDestroySandbox(w http.ResponseWriter, r *http.Request, sandboxID string) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	sb, err := s.store.GetSandbox(sandboxID)
	if err != nil {
		log.Printf("get sandbox %s: %v", sandboxID, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	if sb == nil {
		writeJSONError(w, "Sandbox not found", http.StatusNotFound)
		return
	}

	if sb.ContainerID != "" {
		if s.manager.ContainerExists(sb.ContainerID) {
			if err := s.manager.StopContainer(sb.ContainerID); err != nil {
				log.Printf("destroy sandbox %s: stop container: %v", sandboxID, err)
			}
		}
	}

	if err := s.store.DeleteSandbox(sandboxID); err != nil {
		log.Printf("destroy sandbox %s: delete: %v", sandboxID, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"sandbox_id": sandboxID,
		"status":     "destroyed",
	})
}

// handleDestroyContainerByName force-removes a Docker container by its name.
// Used for untracked containers (sc-*, orphaned sb-*) not present in the DB.
func (s *Server) handleDestroyContainerByName(w http.ResponseWriter, r *http.Request, containerName string) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := s.manager.ForceRemoveContainer(containerName); err != nil {
		log.Printf("destroy container %s: %v", containerName, err)
		writeJSONError(w, fmt.Sprintf("Failed to destroy container: %v", err), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "name": containerName})
}

func (s *Server) handlePauseSandbox(w http.ResponseWriter, r *http.Request, sandboxID string) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	sb, err := s.store.GetSandbox(sandboxID)
	if err != nil {
		log.Printf("get sandbox %s: %v", sandboxID, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	if sb == nil {
		writeJSONError(w, "Sandbox not found", http.StatusNotFound)
		return
	}
	if sb.ContainerID == "" {
		writeJSONError(w, "Sandbox has no container", http.StatusBadRequest)
		return
	}

	if err := s.manager.PauseContainer(sb.ContainerID); err != nil {
		log.Printf("pause sandbox %s: %v", sandboxID, err)
		writeJSONError(w, fmt.Sprintf("Failed to pause container: %v", err), http.StatusInternalServerError)
		return
	}

	if err := s.store.UpdateSandboxStatus(sandboxID, "paused"); err != nil {
		log.Printf("pause sandbox %s: update status: %v", sandboxID, err)
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"sandbox_id": sandboxID,
		"status":     "paused",
	})
}

func (s *Server) handleResumeSandbox(w http.ResponseWriter, r *http.Request, sandboxID string) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	sb, err := s.store.GetSandbox(sandboxID)
	if err != nil {
		log.Printf("get sandbox %s: %v", sandboxID, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	if sb == nil {
		writeJSONError(w, "Sandbox not found", http.StatusNotFound)
		return
	}
	if sb.ContainerID == "" {
		writeJSONError(w, "Sandbox has no container", http.StatusBadRequest)
		return
	}

	if err := s.manager.UnpauseContainer(sb.ContainerID); err != nil {
		log.Printf("resume sandbox %s: %v", sandboxID, err)
		writeJSONError(w, fmt.Sprintf("Failed to resume container: %v", err), http.StatusInternalServerError)
		return
	}

	if err := s.store.UpdateSandboxStatus(sandboxID, "running"); err != nil {
		log.Printf("resume sandbox %s: update status: %v", sandboxID, err)
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"sandbox_id": sandboxID,
		"status":     "running",
	})
}
