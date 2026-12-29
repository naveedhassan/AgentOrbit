package internal

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"
)

type automationBody struct {
	Name              *string           `json:"name"`
	TriggerType       string            `json:"trigger_type"`
	CronExpr          *string           `json:"cron_expr"`
	TZ                *string           `json:"tz"`
	Filter            map[string]string `json:"filter"`
	Target            *string           `json:"target"`
	TargetExecutionID *string           `json:"target_execution_id"`
	MessageTemplate   *string           `json:"message_template"`
	Enabled           *bool             `json:"enabled"`
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// handleWorkstreamAutomations serves
//
//	GET    .../automations                 list
//	POST   .../automations                 create (a human creator is approval)
//	GET    .../automations/preview?cron_expr=&tz=&n=   next fire times
//	PATCH  .../automations/{aid}           edit, enable or disable
//	DELETE .../automations/{aid}
//	POST   .../automations/{aid}/approve
//	POST   .../automations/{aid}/test-fire fires now; refused while unapproved
func (s *Server) handleWorkstreamAutomations(w http.ResponseWriter, r *http.Request, parts []string) {
	ws, ok := s.loadWorkstream(w, r, parts[2])
	if !ok {
		return
	}
	fail := func(err error) {
		switch {
		case errors.Is(err, ErrAutomationNotFound):
			writeJSONError(w, "Automation not found", http.StatusNotFound)
		case errors.Is(err, ErrAutomationUnapproved):
			writeJSONError(w, "Approve the automation first", http.StatusConflict)
		case errors.Is(err, ErrInvalidWorkstream):
			writeJSONError(w, err.Error(), http.StatusBadRequest)
		default:
			log.Printf("automations %s: %v", ws.ID, err)
			writeJSONError(w, "Internal error", http.StatusInternalServerError)
		}
	}
	mgr := s.workstreams
	switch {
	case len(parts) == 4 && r.Method == http.MethodGet:
		list, err := mgr.store.ListAutomations(ws.ID)
		if err != nil {
			fail(err)
			return
		}
		if list == nil {
			list = []*Automation{}
		}
		writeJSON(w, http.StatusOK, list)
	case len(parts) == 4 && r.Method == http.MethodPost:
		var b automationBody
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			writeJSONError(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		a, err := mgr.CreateAutomation(ws.ID, AutomationInput{Name: str(b.Name), TriggerType: b.TriggerType, CronExpr: str(b.CronExpr),
			TZ: str(b.TZ), Filter: b.Filter, Target: str(b.Target), TargetExecutionID: str(b.TargetExecutionID),
			MessageTemplate: str(b.MessageTemplate)}, true)
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, http.StatusCreated, a)
	case len(parts) == 5 && parts[4] == "preview" && r.Method == http.MethodGet:
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		if n <= 0 || n > 10 {
			n = 5
		}
		times, err := NextFires(r.URL.Query().Get("cron_expr"), r.URL.Query().Get("tz"), mgr.clock.Now(), n)
		if err != nil {
			writeJSONError(w, err.Error(), http.StatusBadRequest)
			return
		}
		out := make([]string, len(times))
		for i, t := range times {
			out[i] = t.UTC().Format(time.RFC3339)
		}
		writeJSON(w, http.StatusOK, map[string]any{"next": out})
	case len(parts) == 5 && r.Method == http.MethodPatch:
		var b automationBody
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			writeJSONError(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		a, err := mgr.UpdateAutomation(ws.ID, parts[4], AutomationPatch{Name: b.Name, CronExpr: b.CronExpr, TZ: b.TZ,
			Filter: b.Filter, Target: b.Target, TargetExecution: b.TargetExecutionID, MessageTemplate: b.MessageTemplate, Enabled: b.Enabled})
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, http.StatusOK, a)
	case len(parts) == 5 && r.Method == http.MethodDelete:
		if err := mgr.DeleteAutomation(ws.ID, parts[4]); err != nil {
			fail(err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deleted": parts[4]})
	case len(parts) == 6 && parts[5] == "secret" && r.Method == http.MethodPost:
		a, err := mgr.RotateAutomationSecret(ws.ID, parts[4])
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, http.StatusOK, a)
	case len(parts) == 6 && parts[5] == "approve" && r.Method == http.MethodPost:
		a, err := mgr.ApproveAutomation(ws.ID, parts[4])
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, http.StatusOK, a)
	case len(parts) == 6 && parts[5] == "test-fire" && r.Method == http.MethodPost:
		a, err := mgr.store.GetAutomation(ws.ID, parts[4])
		if err == nil && a == nil {
			err = ErrAutomationNotFound
		}
		if err == nil {
			err = mgr.FireAutomation(a, automationVars{"event": "test"})
		}
		if err != nil {
			fail(err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"fired": a.ID})
	default:
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}
