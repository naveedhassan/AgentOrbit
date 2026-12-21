package internal

import (
	"encoding/json"
	"net/http"
	"strings"
)

// handleCredentials serves /api/credentials: non-MCP secrets such as runner
// registry credentials (read by CredentialRegistryAuth). MCP servers and
// their tokens live in the connectors catalog, so a POST ignores the old MCP
// fields (allowed_templates, scopes) and refuses a catalog server's name.
func (s *Server) handleCredentials(w http.ResponseWriter, r *http.Request) {
	service := strings.TrimPrefix(r.URL.Path, "/api/credentials/")
	service = strings.Trim(service, "/")

	switch r.Method {
	case "GET":
		creds, err := s.mcpProxy.CredStore().ListByTemplate("")
		if err != nil {
			writeJSONError(w, "list credentials: "+err.Error(), http.StatusInternalServerError)
			return
		}
		out := make([]map[string]interface{}, 0, len(creds))
		for _, c := range creds {
			if IsHostCredential(c.ServiceName) {
				continue // host credentials are managed only through /api/hosts
			}
			out = append(out, map[string]interface{}{
				"service_name":      c.ServiceName,
				"auth_type":         c.AuthType,
				"allowed_templates": c.AllowedTemplates,
				"scopes":            c.Scopes,
				"created_at":        c.CreatedAt,
				"updated_at":        c.UpdatedAt,
			})
		}
		writeJSON(w, http.StatusOK, out)

	case "POST":
		var req struct {
			ServiceName string `json:"service_name"`
			AuthType    string `json:"auth_type"`
			Token       string `json:"token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, "invalid body", http.StatusBadRequest)
			return
		}
		if req.ServiceName == "" {
			writeJSONError(w, "service_name required", http.StatusBadRequest)
			return
		}
		if IsHostCredential(req.ServiceName) {
			writeJSONError(w, "the host: prefix is reserved for hosts", http.StatusBadRequest)
			return
		}
		if conns := s.mcpProxy.Connectors(); conns != nil {
			srv, err := conns.GetServer(r.Context(), req.ServiceName)
			if err != nil {
				writeJSONError(w, "check connectors: "+err.Error(), http.StatusInternalServerError)
				return
			}
			if srv != nil {
				writeJSONError(w, req.ServiceName+" is an MCP connector, not a credential: manage its connections on the Connectors page", http.StatusConflict)
				return
			}
		}
		if req.AuthType == "" {
			req.AuthType = "None"
		}
		cred := &Credential{
			ServiceName:      req.ServiceName,
			AuthType:         req.AuthType,
			Token:            []byte(req.Token),
			AllowedTemplates: []string{},
		}
		if err := s.mcpProxy.CredStore().CreateCredential(cred); err != nil {
			writeJSONError(w, "create credential: "+err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "service_name": req.ServiceName})

	case "DELETE":
		if service == "" {
			writeJSONError(w, "service name required", http.StatusBadRequest)
			return
		}
		if IsHostCredential(service) {
			writeJSONError(w, "host credentials are managed through /api/hosts", http.StatusBadRequest)
			return
		}
		if err := s.mcpProxy.CredStore().DeleteCredential(service); err != nil {
			writeJSONError(w, "delete: "+err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})

	default:
		writeJSONError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
