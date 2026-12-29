package internal

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

func (s *Server) handleCreateTrigger(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Source          string            `json:"source"`
		TemplateID      string            `json:"template_id"`
		EventFilter     []string          `json:"event_filter"`
		Secret          string            `json:"secret"`
		ParamExtractors map[string]string `json:"param_extractors"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.Source == "" || req.TemplateID == "" {
		writeJSONError(w, "source and template_id are required", http.StatusBadRequest)
		return
	}

	if !s.templates.Exists(req.TemplateID) {
		writeJSONError(w, "Unknown template: "+req.TemplateID, http.StatusNotFound)
		return
	}

	eventFilterJSON := "[]"
	if len(req.EventFilter) > 0 {
		b, _ := json.Marshal(req.EventFilter)
		eventFilterJSON = string(b)
	}

	extractorsJSON := ""
	if len(req.ParamExtractors) > 0 {
		b, _ := json.Marshal(req.ParamExtractors)
		extractorsJSON = string(b)
	}

	var secretBytes []byte
	if req.Secret != "" {
		sealed, err := s.webhookHandler.SealSecret([]byte(req.Secret))
		if err != nil {
			writeJSONError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		secretBytes = sealed
	}

	now := now()
	t := &DBTrigger{
		ID:              uuid.New().String(),
		Source:          req.Source,
		TemplateID:      req.TemplateID,
		EventFilter:     eventFilterJSON,
		WebhookSecret:   secretBytes,
		ParamExtractors: extractorsJSON,
		Enabled:         true,
		CreatedAt:       now,
		UpdatedAt:       now,
	}

	if err := s.store.CreateTrigger(t); err != nil {
		writeJSONError(w, "Failed to create trigger", http.StatusInternalServerError)
		return
	}

	if req.Secret != "" {
		v := NewHMACVerifier(map[string][]byte{req.Source: []byte(req.Secret)})
		s.webhookHandler.RegisterVerifier(req.Source, v)
	}

	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"id": t.ID,
	})
}

func (s *Server) handleListTriggers(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	triggers, err := s.store.ListTriggers()
	if err != nil {
		writeJSONError(w, "Failed to list triggers", http.StatusInternalServerError)
		return
	}

	type triggerInfo struct {
		ID          string   `json:"id"`
		Source      string   `json:"source"`
		TemplateID  string   `json:"template_id"`
		EventFilter []string `json:"event_filter"`
		Enabled     bool     `json:"enabled"`
		CreatedAt   string   `json:"created_at"`
		UpdatedAt   string   `json:"updated_at"`
	}

	var result []triggerInfo
	for _, t := range triggers {
		var events []string
		if t.EventFilter != "" {
			json.Unmarshal([]byte(t.EventFilter), &events)
		}
		result = append(result, triggerInfo{
			ID:          t.ID,
			Source:      t.Source,
			TemplateID:  t.TemplateID,
			EventFilter: events,
			Enabled:     t.Enabled,
			CreatedAt:   t.CreatedAt.Format(time.RFC3339),
			UpdatedAt:   t.UpdatedAt.Format(time.RFC3339),
		})
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"triggers": result,
	})
}

func (s *Server) handleUpdateTrigger(w http.ResponseWriter, r *http.Request) {
	if r.Method != "PUT" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 3 || parts[0] != "api" || parts[1] != "triggers" { // api triggers <id>
		http.NotFound(w, r)
		return
	}
	id := parts[2]

	existing, err := s.store.GetTrigger(id)
	if err != nil {
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	if existing == nil {
		writeJSONError(w, "Trigger not found", http.StatusNotFound)
		return
	}

	var req struct {
		Source          string            `json:"source"`
		TemplateID      string            `json:"template_id"`
		EventFilter     []string          `json:"event_filter"`
		Secret          string            `json:"secret"`
		ParamExtractors map[string]string `json:"param_extractors"`
		Enabled         *bool             `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.Source != "" {
		existing.Source = req.Source
	}
	if req.TemplateID != "" {
		if !s.templates.Exists(req.TemplateID) {
			writeJSONError(w, "Unknown template: "+req.TemplateID, http.StatusNotFound)
			return
		}
		existing.TemplateID = req.TemplateID
	}
	if req.EventFilter != nil {
		b, _ := json.Marshal(req.EventFilter)
		existing.EventFilter = string(b)
	}
	if req.Secret != "" {
		sealed, err := s.webhookHandler.SealSecret([]byte(req.Secret))
		if err != nil {
			writeJSONError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		existing.WebhookSecret = sealed
	}
	if req.ParamExtractors != nil {
		b, _ := json.Marshal(req.ParamExtractors)
		existing.ParamExtractors = string(b)
	}
	if req.Enabled != nil {
		existing.Enabled = *req.Enabled
	}
	existing.UpdatedAt = now()

	if err := s.store.UpdateTrigger(existing); err != nil {
		writeJSONError(w, "Failed to update trigger", http.StatusInternalServerError)
		return
	}

	if req.Secret != "" {
		v := NewHMACVerifier(map[string][]byte{existing.Source: []byte(req.Secret)})
		s.webhookHandler.RegisterVerifier(existing.Source, v)
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"id": existing.ID,
	})
}
