package internal

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"agentorbit/internal/connectors"
)

// connectionTester checks a token against a catalog server
// (*connectors.Tester).
type connectionTester interface {
	Test(ctx context.Context, srv connectors.Server, token string) (connectors.TestResult, error)
}

// SetConnectors enables /api/connectors. Call before the first request.
// Without it (no CREDENTIAL_MASTER_KEY) the routes answer 503.
//
// It also enables the workstream preflight (required connectors and the
// repository check against GITHUB_API_URL) and the Agents dock's sources.
func (s *Server) SetConnectors(store *connectors.Store, tester connectionTester) {
	s.conns = store
	s.connTester = tester
	s.preflight = nil
	if store != nil {
		apiURL, gitURL := "", ""
		if s.cfg != nil {
			apiURL, gitURL = s.cfg.GitHubAPIURL, s.cfg.GitHubBaseURL
		}
		s.preflight = connectors.NewPreflighter(store, apiURL, gitURL, nil)
	}
	s.wireConnectorResolver()
}

// wireConnectorResolver gives the workstream manager the catalog (or takes
// it away), so the Agents dock can say which connection each server uses.
func (s *Server) wireConnectorResolver() {
	if s.workstreams == nil {
		return
	}
	if s.conns != nil {
		s.workstreams.SetConnectorResolver(s.conns)
	} else {
		s.workstreams.SetConnectorResolver(nil)
	}
}

func (s *Server) registerConnectorRoutes() {
	s.mux.HandleFunc("/api/me", s.requireAuth(s.handleMe))
	s.mux.HandleFunc("/api/connectors", s.requireAuth(s.handleConnectors))
	s.mux.HandleFunc("/api/connectors/", s.requireAuth(s.handleConnectors))
}

// handleMe serves GET /api/me: who is signed in, and whether they are an
// admin, so the app shows admin-only views only to admins.
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	u := userFrom(r)
	writeJSON(w, http.StatusOK, map[string]any{"id": u.ID, "username": u.Username, "is_admin": u.IsAdmin})
}

// ---- API shapes: no field ever holds a token ----

// connectorView is one catalog server as GET /api/connectors shows it to the
// signed-in user.
type connectorView struct {
	Name        string               `json:"name"`
	DisplayName string               `json:"display_name"`
	AuthType    string               `json:"auth_type"`
	TokenHelp   connectors.TokenHelp `json:"token_help"`
	BuiltIn     bool                 `json:"built_in"`
	Mine        *myConnectionView    `json:"mine"`
	Shared      *sharedView          `json:"shared"`
	NeededBy    []neededByView       `json:"needed_by"`
	// Admins only: absent for everyone else.
	*ConnectorCatalogView
}

// ConnectorCatalogView is what admins also see of a catalog server: where it is, its
// fixed headers, and who has connected to it.
type ConnectorCatalogView struct {
	URL       string            `json:"url"`
	Headers   map[string]string `json:"headers"`
	UserCount int               `json:"user_count"`
	Users     []string          `json:"users"` // usernames with a personal connection
}

type myConnectionView struct {
	Account    string `json:"account"`
	Status     string `json:"status"`
	LastError  string `json:"last_error"`
	LastUsedAt string `json:"last_used_at"` // "" when never used
	CreatedAt  string `json:"created_at"`
}

type sharedView struct {
	Account   string `json:"account"`
	Status    string `json:"status"`
	LastError string `json:"last_error,omitempty"` // admins only
}

// neededByView names a published factory that lists the server.
type neededByView struct {
	Factory  string `json:"factory"`
	Required bool   `json:"required"`
}

// connectionResult answers PUT …/connection and POST …/connection/test.
type connectionResult struct {
	Account string `json:"account"`
	Status  string `json:"status"`
	Error   string `json:"error"`
}

func viewMine(c *connectors.Connection) *myConnectionView {
	v := &myConnectionView{Account: c.Account, Status: c.Status, LastError: c.LastError, CreatedAt: c.CreatedAt.Format(time.RFC3339)}
	if !c.LastUsedAt.IsZero() {
		v.LastUsedAt = c.LastUsedAt.Format(time.RFC3339)
	}
	return v
}

// handleConnectors routes /api/connectors[/{name}/connection[/test]].
func (s *Server) handleConnectors(w http.ResponseWriter, r *http.Request) {
	// Second guard, as for hosts and the PR page: connections are for people;
	// an agent must never read or change them, even with a stolen cookie.
	if !s.humanOnly(w, r) {
		return
	}
	if u := userFrom(r); u == nil || u.ID == "" {
		// A user ID of "" would address the shared connection.
		writeJSONError(w, "Forbidden", http.StatusForbidden)
		return
	}
	if s.conns == nil {
		writeJSONError(w, "connectors are not available: the orchestrator has no CREDENTIAL_MASTER_KEY", http.StatusServiceUnavailable)
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/connectors"), "/")
	parts := strings.Split(rest, "/")
	switch {
	case rest == "":
		switch r.Method {
		case http.MethodGet:
			s.listConnectors(w, r)
		case http.MethodPost:
			if adminOnly(w, r) {
				s.createServer(w, r)
			}
		default:
			writeJSONError(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	case len(parts) == 1 && parts[0] == "probe" && r.Method == http.MethodPost:
		if adminOnly(w, r) {
			s.probeServer(w, r)
		}
	case len(parts) == 1 && parts[0] == "unknown" && r.Method == http.MethodGet:
		if adminOnly(w, r) {
			s.listUnknownConnectors(w, r)
		}
	case len(parts) == 1:
		switch r.Method {
		case http.MethodPut:
			if adminOnly(w, r) {
				s.updateServer(w, r, parts[0])
			}
		case http.MethodDelete:
			if adminOnly(w, r) {
				s.removeServer(w, r, parts[0])
			}
		default:
			writeJSONError(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	case len(parts) == 2 && parts[1] == "connection":
		switch r.Method {
		case http.MethodPut:
			s.putConnection(w, r, parts[0], userFrom(r).ID)
		case http.MethodDelete:
			s.deleteConnection(w, r, parts[0], userFrom(r).ID)
		default:
			writeJSONError(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	case len(parts) == 2 && parts[1] == "shared":
		if !adminOnly(w, r) {
			return
		}
		switch r.Method {
		case http.MethodPut:
			s.putConnection(w, r, parts[0], "")
		case http.MethodDelete:
			s.deleteConnection(w, r, parts[0], "")
		default:
			writeJSONError(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	case len(parts) == 3 && parts[1] == "connection" && parts[2] == "test":
		if r.Method != http.MethodPost {
			writeJSONError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.testConnection(w, r, parts[0])
	default:
		writeJSONError(w, "not found", http.StatusNotFound)
	}
}

// adminOnly answers 403 and returns false unless the caller is an admin.
// The catalog and shared connections belong to the whole orchestrator.
func adminOnly(w http.ResponseWriter, r *http.Request) bool {
	if u := userFrom(r); u == nil || !u.IsAdmin {
		writeJSONError(w, "Forbidden", http.StatusForbidden)
		return false
	}
	return true
}

func connectorsInternalError(w http.ResponseWriter, what string, err error) {
	log.Printf("connectors: %s: %v", what, err)
	writeJSONError(w, "Internal error", http.StatusInternalServerError)
}

// listConnectors serves GET /api/connectors: every catalog server with the
// caller's own connection and the shared one. Built-in servers come first.
func (s *Server) listConnectors(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	servers, err := s.conns.ListServers(ctx)
	if err != nil {
		connectorsInternalError(w, "list servers", err)
		return
	}
	conns, err := s.conns.ListConnectionsFor(ctx, userFrom(r).ID)
	if err != nil {
		connectorsInternalError(w, "list connections", err)
		return
	}
	isAdmin := userFrom(r).IsAdmin
	var users map[string][]string
	if isAdmin {
		if users, err = s.conns.ConnectedUsers(ctx); err != nil {
			connectorsInternalError(w, "list connected users", err)
			return
		}
	}
	neededBy := map[string][]neededByView{}
	needs, err := publishedConnectorNeeds(s.workstreams.Factories())
	if err != nil {
		connectorsInternalError(w, "list factory connectors", err)
		return
	}
	for _, n := range needs {
		neededBy[n.Name] = append(neededBy[n.Name], neededByView{Factory: n.Factory, Required: n.Required})
	}
	mine := map[string]*connectors.Connection{}
	shared := map[string]*connectors.Connection{}
	for i := range conns {
		c := &conns[i]
		if c.Shared() {
			shared[c.Server] = c
		} else {
			mine[c.Server] = c
		}
	}
	sort.SliceStable(servers, func(i, j int) bool {
		if servers[i].BuiltIn != servers[j].BuiltIn {
			return servers[i].BuiltIn
		}
		return strings.ToLower(servers[i].DisplayName) < strings.ToLower(servers[j].DisplayName)
	})
	out := make([]connectorView, 0, len(servers))
	for _, srv := range servers {
		v := connectorView{
			Name: srv.Name, DisplayName: srv.DisplayName, AuthType: srv.AuthType,
			TokenHelp: srv.TokenHelp, BuiltIn: srv.BuiltIn, NeededBy: neededBy[srv.Name],
		}
		if v.NeededBy == nil {
			v.NeededBy = []neededByView{}
		}
		if v.TokenHelp.Scopes == nil {
			v.TokenHelp.Scopes = []string{}
		}
		if c := mine[srv.Name]; c != nil {
			v.Mine = viewMine(c)
		}
		if c := shared[srv.Name]; c != nil {
			v.Shared = &sharedView{Account: c.Account, Status: c.Status}
			if isAdmin {
				v.Shared.LastError = c.LastError
			}
		}
		if isAdmin {
			v.ConnectorCatalogView = newCatalogView(srv, users[srv.Name])
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
}

// connectableServer returns the catalog server name for a connection
// request, or answers 404 (unknown) or 400 (needs no sign-in).
func (s *Server) connectableServer(w http.ResponseWriter, r *http.Request, name string) (*connectors.Server, bool) {
	srv, err := s.conns.GetServer(r.Context(), name)
	if err != nil {
		connectorsInternalError(w, "get server "+name, err)
		return nil, false
	}
	if srv == nil {
		writeJSONError(w, name+" is not in the connectors catalog", http.StatusNotFound)
		return nil, false
	}
	if srv.AuthType == connectors.AuthNone {
		writeJSONError(w, srv.DisplayName+" needs no sign-in: every workstream can use it without a connection", http.StatusBadRequest)
		return nil, false
	}
	return srv, true
}

// putConnection serves PUT /api/connectors/{name}/connection {token} for the
// caller's own connection, and PUT /api/connectors/{name}/shared {token}
// (admins, userID "") for the shared one. The token is tested first; a token
// that fails is not stored, and an existing connection stays as it was.
func (s *Server) putConnection(w http.ResponseWriter, r *http.Request, name, userID string) {
	var body struct {
		Token string `json:"token"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeJSONError(w, "invalid body: send {\"token\": \"...\"}", http.StatusBadRequest)
		return
	}
	token := strings.TrimSpace(body.Token)
	if token == "" {
		writeJSONError(w, "token is required", http.StatusBadRequest)
		return
	}
	srv, ok := s.connectableServer(w, r, name)
	if !ok {
		return
	}
	if s.connTester == nil {
		writeJSONError(w, "connection tests are not available", http.StatusServiceUnavailable)
		return
	}
	res, err := s.connTester.Test(r.Context(), *srv, token)
	if err != nil {
		// 422: the request was understood, the token didn't work. Nothing stored.
		writeJSONError(w, "The token didn't work, so it was not saved. "+err.Error(), http.StatusUnprocessableEntity)
		return
	}
	c, err := s.conns.PutConnection(r.Context(), srv.Name, userID, token, res.Account)
	if err != nil {
		connectorsInternalError(w, "store connection "+srv.Name, err)
		return
	}
	writeJSON(w, http.StatusOK, connectionResult{Account: c.Account, Status: c.Status})
}

// testConnection serves POST /api/connectors/{name}/connection/test: re-test
// the caller's stored token and record the outcome on the connection.
func (s *Server) testConnection(w http.ResponseWriter, r *http.Request, name string) {
	srv, ok := s.connectableServer(w, r, name)
	if !ok {
		return
	}
	uid := userFrom(r).ID
	c, token, err := s.conns.ConnectionWithToken(r.Context(), srv.Name, uid)
	if err != nil {
		connectorsInternalError(w, "read connection "+srv.Name, err)
		return
	}
	if c == nil {
		writeJSONError(w, "you have not connected "+srv.DisplayName, http.StatusNotFound)
		return
	}
	if s.connTester == nil {
		writeJSONError(w, "connection tests are not available", http.StatusServiceUnavailable)
		return
	}
	out := connectionResult{Account: c.Account, Status: connectors.StatusConnected}
	res, testErr := s.connTester.Test(r.Context(), *srv, token)
	reason := ""
	if testErr != nil {
		reason = testErr.Error()
		out.Status, out.Error = connectors.StatusFailing, reason
	} else if res.Account != "" {
		out.Account = res.Account
	}
	if err := s.conns.RecordTest(r.Context(), c.ID, res.Account, reason); err != nil {
		connectorsInternalError(w, "record test "+srv.Name, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// deleteConnection serves DELETE /api/connectors/{name}/connection, and
// DELETE /api/connectors/{name}/shared (admins, userID ""). Runs already
// going use the next connection in line (the shared one, if any) from their
// next call.
func (s *Server) deleteConnection(w http.ResponseWriter, r *http.Request, name, userID string) {
	srv, err := s.conns.GetServer(r.Context(), name)
	if err != nil {
		connectorsInternalError(w, "get server "+name, err)
		return
	}
	if srv == nil {
		writeJSONError(w, name+" is not in the connectors catalog", http.StatusNotFound)
		return
	}
	if err := s.conns.DeleteConnection(r.Context(), srv.Name, userID); err != nil {
		connectorsInternalError(w, "delete connection "+srv.Name, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"disconnected": srv.Name, "shared": userID == ""})
}

// ---- admin: the catalog and shared connections ----

// reservedServerNames are served in-process by the MCP proxy (built-in MCP
// services); a catalog entry with one of these names could never be reached.
var reservedServerNames = map[string]bool{"orchestrator": true}

// serverInput is the body of POST /api/connectors and PUT
// /api/connectors/{name}. It has no token field: the shared token goes to
// PUT …/shared, where it is tested before it is stored.
type serverInput struct {
	Name        string               `json:"name"`
	DisplayName string               `json:"display_name"`
	URL         string               `json:"url"`
	AuthType    string               `json:"auth_type"`
	Headers     map[string]string    `json:"headers"`
	TokenHelp   connectors.TokenHelp `json:"token_help"`
}

func (in serverInput) server() connectors.Server {
	return connectors.Server{Name: in.Name, DisplayName: in.DisplayName, URL: in.URL, AuthType: in.AuthType,
		Headers: in.Headers, TokenHelp: in.TokenHelp}
}

// serverView is a catalog entry as the admin routes return it.
type serverView struct {
	Name        string               `json:"name"`
	DisplayName string               `json:"display_name"`
	AuthType    string               `json:"auth_type"`
	TokenHelp   connectors.TokenHelp `json:"token_help"`
	BuiltIn     bool                 `json:"built_in"`
	ConnectorCatalogView
}

func newCatalogView(srv connectors.Server, users []string) *ConnectorCatalogView {
	v := &ConnectorCatalogView{URL: srv.URL, Headers: srv.Headers, UserCount: len(users), Users: users}
	if v.Headers == nil {
		v.Headers = map[string]string{}
	}
	if v.Users == nil {
		v.Users = []string{}
	}
	return v
}

func newServerView(srv connectors.Server, users []string) serverView {
	v := serverView{Name: srv.Name, DisplayName: srv.DisplayName, AuthType: srv.AuthType, TokenHelp: srv.TokenHelp,
		BuiltIn: srv.BuiltIn, ConnectorCatalogView: *newCatalogView(srv, users)}
	if v.TokenHelp.Scopes == nil {
		v.TokenHelp.Scopes = []string{}
	}
	return v
}

// decodeServerInput reads a catalog entry body. Unknown fields (a "token",
// say) are refused so nothing is silently dropped.
func decodeServerInput(w http.ResponseWriter, r *http.Request) (serverInput, bool) {
	var in serverInput
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeJSONError(w, "invalid body: "+err.Error(), http.StatusBadRequest)
		return in, false
	}
	return in, true
}

// writeCatalogError answers a store or validation error from a catalog
// change with the status that fits it.
func writeCatalogError(w http.ResponseWriter, name string, err error) {
	var ve *connectors.ValidationError
	switch {
	case errors.As(err, &ve):
		writeJSONError(w, ve.Error(), http.StatusBadRequest)
	case errors.Is(err, connectors.ErrExists):
		writeJSONError(w, name+" is already in the catalog: edit it instead", http.StatusConflict)
	case errors.Is(err, connectors.ErrNoServer):
		writeJSONError(w, name+" is not in the connectors catalog", http.StatusNotFound)
	case errors.Is(err, connectors.ErrBuiltIn):
		writeJSONError(w, name+" is built in and can't be removed: git pushes and pull requests depend on it. You can edit it instead.", http.StatusConflict)
	default:
		connectorsInternalError(w, "catalog "+name, err)
	}
}

// createServer serves POST /api/connectors (admins): add a catalog entry.
func (s *Server) createServer(w http.ResponseWriter, r *http.Request) {
	in, ok := decodeServerInput(w, r)
	if !ok {
		return
	}
	srv := in.server()
	if err := connectors.ValidateServer(&srv, nil); err != nil {
		writeCatalogError(w, srv.Name, err)
		return
	}
	if reservedServerNames[strings.ToLower(srv.Name)] {
		writeJSONError(w, srv.Name+" is a built-in AgentOrbit service: pick another name", http.StatusConflict)
		return
	}
	if err := s.conns.CreateServer(r.Context(), srv); err != nil {
		writeCatalogError(w, srv.Name, err)
		return
	}
	stored, err := s.conns.GetServer(r.Context(), srv.Name)
	if err != nil || stored == nil {
		connectorsInternalError(w, "read server "+srv.Name, err)
		return
	}
	writeJSON(w, http.StatusCreated, newServerView(*stored, nil))
}

// updateServer serves PUT /api/connectors/{name} (admins): replace a catalog
// entry's fields. The name is fixed. A new URL on the same origin, or new
// headers, apply from everyone's next call with the stored tokens; a URL on
// another origin deletes every connection instead (the answer lists them),
// since those tokens were made for the old server.
func (s *Server) updateServer(w http.ResponseWriter, r *http.Request, name string) {
	in, ok := decodeServerInput(w, r)
	if !ok {
		return
	}
	if in.Name != "" && in.Name != name {
		writeJSONError(w, "name can't be changed: factories refer to it", http.StatusBadRequest)
		return
	}
	in.Name = name
	ctx := r.Context()
	existing, err := s.conns.GetServer(ctx, name)
	if err != nil {
		connectorsInternalError(w, "get server "+name, err)
		return
	}
	if existing == nil {
		writeCatalogError(w, name, connectors.ErrNoServer)
		return
	}
	srv := in.server()
	if err := connectors.ValidateServer(&srv, existing); err != nil {
		writeCatalogError(w, name, err)
		return
	}
	dropped, err := s.conns.UpdateServer(ctx, srv)
	if err != nil {
		writeCatalogError(w, name, err)
		return
	}
	if dropped.Any() {
		log.Printf("connectors: %s moved %s to another host; deleted %d personal connections (shared: %v)",
			userFrom(r).Username, name, len(dropped.Users), dropped.Shared)
	}
	stored, err := s.conns.GetServer(ctx, name)
	if err != nil || stored == nil {
		connectorsInternalError(w, "read server "+name, err)
		return
	}
	users, err := s.conns.ConnectedUsers(ctx)
	if err != nil {
		connectorsInternalError(w, "list connected users", err)
		return
	}
	out := updateResult{serverView: newServerView(*stored, users[name]),
		Disconnected: disconnectedView{Users: dropped.Users, Shared: dropped.Shared}}
	if out.Disconnected.Users == nil {
		out.Disconnected.Users = []string{}
	}
	writeJSON(w, http.StatusOK, out)
}

// updateResult answers PUT /api/connectors/{name}: the stored entry, and the
// connections deleted because the URL moved to another host.
type updateResult struct {
	serverView
	Disconnected disconnectedView `json:"disconnected"`
}

type disconnectedView struct {
	Users  []string `json:"users"`  // usernames whose connection was deleted
	Shared bool     `json:"shared"` // the shared connection was deleted
}

// removeResult answers DELETE /api/connectors/{name}: who lost a connection.
type removeResult struct {
	Removed   string   `json:"removed"`
	Users     []string `json:"users"`      // usernames whose connection was deleted
	HadShared bool     `json:"had_shared"` // the shared connection was deleted too
	Factories []string `json:"factories"`  // published factories that list the server
}

// removeServer serves DELETE /api/connectors/{name} (admins): remove a
// catalog entry and every connection to it. Built-in servers are refused
// with 409.
func (s *Server) removeServer(w http.ResponseWriter, r *http.Request, name string) {
	ctx := r.Context()
	srv, err := s.conns.GetServer(ctx, name)
	if err != nil {
		connectorsInternalError(w, "get server "+name, err)
		return
	}
	if srv == nil {
		writeCatalogError(w, name, connectors.ErrNoServer)
		return
	}
	if srv.BuiltIn {
		writeCatalogError(w, srv.Name, connectors.ErrBuiltIn)
		return
	}
	users, err := s.conns.ConnectedUsers(ctx)
	if err != nil {
		connectorsInternalError(w, "list connected users", err)
		return
	}
	shared, err := s.conns.GetConnection(ctx, name, "")
	if err != nil {
		connectorsInternalError(w, "get shared connection "+name, err)
		return
	}
	needs, err := publishedConnectorNeeds(s.workstreams.Factories())
	if err != nil {
		connectorsInternalError(w, "list factory connectors", err)
		return
	}
	if err := s.conns.RemoveServer(ctx, name); err != nil {
		writeCatalogError(w, name, err)
		return
	}
	out := removeResult{Removed: name, Users: users[name], HadShared: shared != nil, Factories: []string{}}
	for _, n := range needs {
		if n.Name == name {
			out.Factories = append(out.Factories, n.Factory)
		}
	}
	if out.Users == nil {
		out.Users = []string{}
	}
	log.Printf("connectors: %s removed %s (%d personal connections, shared: %v)", userFrom(r).Username, name, len(out.Users), out.HadShared)
	writeJSON(w, http.StatusOK, out)
}

// probeInput is the body of POST /api/connectors/probe. Name is optional:
// when it names a catalog entry, the probe accepts what an edit of that
// entry may keep (an imported http URL or auth type).
type probeInput struct {
	Name     string            `json:"name"`
	URL      string            `json:"url"`
	AuthType string            `json:"auth_type"`
	Headers  map[string]string `json:"headers"`
	Token    string            `json:"token"`
}

// probeResult answers a probe that reached the server.
type probeResult struct {
	Tools      []string `json:"tools"`
	Account    string   `json:"account"`
	NeedsToken bool     `json:"needs_token"` // answered 401/403 to a probe without a token
	Message    string   `json:"message"`     // what it answered, when NeedsToken
}

// probeServer serves POST /api/connectors/probe (admins): call a server
// once (MCP initialize + tools/list) with the given URL, headers and,
// optionally, a token, and list its tools, so a wrong URL shows up before
// the entry is saved. Nothing is stored, and the token is never echoed.
func (s *Server) probeServer(w http.ResponseWriter, r *http.Request) {
	var in probeInput
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeJSONError(w, "invalid body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if s.connTester == nil {
		writeJSONError(w, "connection tests are not available", http.StatusServiceUnavailable)
		return
	}
	ctx := r.Context()
	srv := connectors.Server{Name: strings.TrimSpace(in.Name), URL: in.URL, AuthType: in.AuthType, Headers: in.Headers}
	var existing *connectors.Server
	if connectors.ValidName(srv.Name) {
		var err error
		if existing, err = s.conns.GetServer(ctx, srv.Name); err != nil {
			connectorsInternalError(w, "get server "+srv.Name, err)
			return
		}
	} else {
		srv.Name = "server" // not named yet: messages say "server answered ..."
	}
	if existing == nil && srv.AuthType == "" {
		srv.AuthType = connectors.AuthNone
	}
	if err := connectors.ValidateServer(&srv, existing); err != nil {
		writeCatalogError(w, srv.Name, err)
		return
	}
	token := strings.TrimSpace(in.Token)
	if srv.AuthType == connectors.AuthNone {
		token = "" // never send a token to a server that takes none
	}
	res, err := s.connTester.Test(ctx, srv, token)
	if err != nil {
		if token == "" && srv.AuthType != connectors.AuthNone && connectors.Refused(err) {
			// It answered and wants a token: the URL is right. Users' tokens are
			// tested when they connect.
			writeJSON(w, http.StatusOK, probeResult{Tools: []string{}, NeedsToken: true, Message: err.Error()})
			return
		}
		writeJSONError(w, "The server didn't answer as an MCP server: "+err.Error(), http.StatusUnprocessableEntity)
		return
	}
	out := probeResult{Tools: res.Tools, Account: res.Account}
	if out.Tools == nil {
		out.Tools = []string{}
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- factories and the catalog ----

// knownConnectors reports whether a name is in the catalog, read once per
// request. nil when there is no catalog (no CREDENTIAL_MASTER_KEY) or it
// can't be read: then no name is reported unknown.
func (s *Server) knownConnectors(ctx context.Context) knownFunc {
	if s.conns == nil {
		return nil
	}
	servers, err := s.conns.ListServers(ctx)
	if err != nil {
		log.Printf("connectors: list servers: %v", err)
		return nil
	}
	in := map[string]bool{}
	for _, srv := range servers {
		in[srv.Name] = true
	}
	return func(name string) bool { return in[name] }
}

// unknownConnectors returns the names that are not in the catalog, in the
// given order (factory.Handler.UnknownConnectors).
func (s *Server) unknownConnectors(ctx context.Context, names []string) []string {
	known := s.knownConnectors(ctx)
	if known == nil {
		return nil
	}
	out := []string{}
	for _, n := range names {
		if !known(n) {
			out = append(out, n)
		}
	}
	return out
}

// unknownConnectorView is one published factory listing a server that is
// not in the catalog.
type unknownConnectorView struct {
	Factory  string `json:"factory"`
	Name     string `json:"name"`
	Required bool   `json:"required"` // workstreams from the factory can't start without it
}

// listUnknownConnectors serves GET /api/connectors/unknown (admins): every
// published factory that names a server missing from the catalog, sorted
// by factory then server.
func (s *Server) listUnknownConnectors(w http.ResponseWriter, r *http.Request) {
	needs, err := publishedConnectorNeeds(s.workstreams.Factories())
	if err != nil {
		connectorsInternalError(w, "list factory connectors", err)
		return
	}
	known := s.knownConnectors(r.Context())
	out := []unknownConnectorView{}
	for _, n := range needs {
		if known != nil && !known(n.Name) {
			out = append(out, unknownConnectorView{Factory: n.Factory, Name: n.Name, Required: n.Required})
		}
	}
	writeJSON(w, http.StatusOK, out)
}
