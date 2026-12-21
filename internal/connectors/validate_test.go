package connectors

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestValidName(t *testing.T) {
	for _, ok := range []string{"github", "docs", "a", "my-server_2.v1", strings.Repeat("a", 64)} {
		if !ValidName(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", "-x", ".x", "_x", "a b", "host:x", "a/b", strings.Repeat("a", 65), "é"} {
		if ValidName(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestValidateServerNewEntry(t *testing.T) {
	good := func() Server {
		return Server{Name: " sentry ", DisplayName: " Sentry ", URL: " https://mcp.sentry.dev/mcp ", AuthType: AuthBearer,
			Headers:   map[string]string{" X-MCP-Toolsets ": " repos,issues "},
			TokenHelp: TokenHelp{URL: "https://sentry.io/tokens", Scopes: []string{" project:read ", "", "event:read"}}}
	}
	srv := good()
	if err := ValidateServer(&srv, nil); err != nil {
		t.Fatal(err)
	}
	if srv.Name != "sentry" || srv.DisplayName != "Sentry" || srv.URL != "https://mcp.sentry.dev/mcp" ||
		srv.Headers["X-MCP-Toolsets"] != "repos,issues" || len(srv.Headers) != 1 ||
		strings.Join(srv.TokenHelp.Scopes, ",") != "project:read,event:read" {
		t.Errorf("normalised = %+v", srv)
	}
	noDisplay := Server{Name: "docs", URL: "https://docs.example.com/mcp", AuthType: AuthNone}
	if err := ValidateServer(&noDisplay, nil); err != nil || noDisplay.DisplayName != "docs" {
		t.Errorf("display name default = %q, %v", noDisplay.DisplayName, err)
	}

	for name, c := range map[string]struct {
		edit func(*Server)
		want string
	}{
		"bad name":            {func(s *Server) { s.Name = "no spaces" }, "name must be"},
		"http url":            {func(s *Server) { s.URL = "http://mcp.sentry.dev/mcp" }, "https://"},
		"no url":              {func(s *Server) { s.URL = "" }, "url is required"},
		"no host":             {func(s *Server) { s.URL = "https:///mcp" }, "no host"},
		"userinfo in url":     {func(s *Server) { s.URL = "https://u:p@mcp.sentry.dev/mcp" }, "user name or password"},
		"basic for a new one": {func(s *Server) { s.AuthType = AuthBasic }, "none or bearer"},
		"api_key for new":     {func(s *Server) { s.AuthType = AuthAPIKey }, "none or bearer"},
		"oauth":               {func(s *Server) { s.AuthType = "oauth" }, "none or bearer"},
		"authorization":       {func(s *Server) { s.Headers = map[string]string{"Authorization": "Bearer x"} }, "credential"},
		"x-api-key":           {func(s *Server) { s.Headers = map[string]string{"x-api-key": "k"} }, "credential"},
		"auth token header":   {func(s *Server) { s.Headers = map[string]string{"X-Auth-Token": "k"} }, "credential"},
		"private token":       {func(s *Server) { s.Headers = map[string]string{"Private-Token": "k"} }, "credential"},
		"cookie":              {func(s *Server) { s.Headers = map[string]string{"Cookie": "a=b"} }, "credential"},
		"reserved header":     {func(s *Server) { s.Headers = map[string]string{"Mcp-Session-Id": "x"} }, "set by AgentOrbit"},
		"bad header name":     {func(s *Server) { s.Headers = map[string]string{"X Bad": "x"} }, "not valid"},
		"header newline":      {func(s *Server) { s.Headers = map[string]string{"X-A": "a\r\nX-B: b"} }, "one line"},
		"same header twice":   {func(s *Server) { s.Headers = map[string]string{"X-A": "1", "x-a": "2"} }, "same header"},
		"token help link":     {func(s *Server) { s.TokenHelp.URL = "javascript:alert(1)" }, "token_help.url"},
	} {
		srv := good()
		c.edit(&srv)
		err := ValidateServer(&srv, nil)
		var ve *ValidationError
		if !errors.As(err, &ve) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want a ValidationError with %q", name, err, c.want)
		}
	}
}

// An edit keeps what an imported entry already had (an http URL, basic or
// api_key sign-in) but can't switch to either, and can't rename.
func TestValidateServerEdit(t *testing.T) {
	imported := &Server{Name: "legacy", URL: "http://docs:8000/mcp", AuthType: AuthAPIKey}
	keep := Server{Name: "legacy", DisplayName: "Legacy docs", URL: "http://docs:8000/mcp", AuthType: AuthAPIKey}
	if err := ValidateServer(&keep, imported); err != nil {
		t.Errorf("keeping imported values: %v", err)
	}
	for name, srv := range map[string]Server{
		"new http url":    {Name: "legacy", URL: "http://other:8000/mcp", AuthType: AuthAPIKey},
		"switch to basic": {Name: "legacy", URL: "http://docs:8000/mcp", AuthType: AuthBasic},
		"rename":          {Name: "legacy2", URL: "http://docs:8000/mcp", AuthType: AuthAPIKey},
	} {
		if err := ValidateServer(&srv, imported); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	toHTTPS := Server{Name: "legacy", URL: "https://docs.example.com/mcp", AuthType: AuthBearer}
	if err := ValidateServer(&toHTTPS, imported); err != nil {
		t.Errorf("moving to https and bearer: %v", err)
	}
}

func TestCatalogCreateUpdateRemove(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	srv := Server{Name: "sentry", DisplayName: "Sentry", URL: "https://mcp.sentry.dev/mcp", AuthType: AuthBearer, BuiltIn: true}
	if err := s.CreateServer(ctx, srv); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetServer(ctx, "sentry"); got == nil || got.BuiltIn {
		t.Errorf("created = %+v (an admin can't add a built-in)", got)
	}
	if err := s.CreateServer(ctx, srv); !errors.Is(err, ErrExists) {
		t.Errorf("second create = %v, want ErrExists", err)
	}
	if err := s.UpdateServer(ctx, Server{Name: "ghost", URL: "https://x", AuthType: AuthNone}); !errors.Is(err, ErrNoServer) {
		t.Errorf("update unknown = %v, want ErrNoServer", err)
	}

	addUser(t, db, "u1")
	if _, err := db.Exec(`UPDATE users SET username = 'alice' WHERE id = 'u1'`); err != nil {
		t.Fatal(err)
	}
	addUser(t, db, "u2") // no username: listed by id
	for _, u := range []string{"u1", "u2", ""} {
		if _, err := s.PutConnection(ctx, "sentry", u, "tok-"+u, ""); err != nil {
			t.Fatal(err)
		}
	}
	// An edit keeps the connections and their tokens.
	srv.URL = "https://eu.sentry.dev/mcp"
	if err := s.UpdateServer(ctx, srv); err != nil {
		t.Fatal(err)
	}
	if _, tok, _ := s.ConnectionWithToken(ctx, "sentry", "u1"); tok != "tok-u1" {
		t.Errorf("token after edit = %q", tok)
	}
	users, err := s.ConnectedUsers(ctx)
	if err != nil || strings.Join(users["sentry"], ",") != "alice,u2" {
		t.Errorf("connected users = %v, %v", users, err)
	}

	if err := SeedBuiltins(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveServer(ctx, GitHub); !errors.Is(err, ErrBuiltIn) {
		t.Errorf("remove github = %v, want ErrBuiltIn", err)
	}
	if err := s.RemoveServer(ctx, "ghost"); !errors.Is(err, ErrNoServer) {
		t.Errorf("remove unknown = %v, want ErrNoServer", err)
	}
	if err := s.RemoveServer(ctx, "sentry"); err != nil {
		t.Fatal(err)
	}
	if n := countConns(t, db); n != 0 {
		t.Errorf("%d connections left after removing the server", n)
	}
}
