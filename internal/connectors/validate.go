package connectors

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
)

// nameRule is the catalog name rule, the same one AGENT_MCP_OVERRIDE names
// follow: factories and workers refer to servers by it.
var nameRule = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidName reports whether name can be a catalog server name.
func ValidName(name string) bool { return nameRule.MatchString(name) }

// Limits on admin-entered catalog fields.
const (
	maxDisplayName = 80
	maxURL         = 2048
	maxHeaders     = 20
	maxHeaderValue = 1024
	maxScopes      = 30
)

var (
	// ErrBuiltIn refuses to remove a built-in server (GitHub).
	ErrBuiltIn = errors.New("built-in server")
	// ErrExists refuses to add a server whose name is taken.
	ErrExists = errors.New("server already exists")
	// ErrNoServer is returned when editing or removing a server that is not
	// in the catalog.
	ErrNoServer = errors.New("server not in the catalog")
)

// ValidationError is a catalog field an admin must fix. Its message says
// which field and why.
type ValidationError struct{ Msg string }

func (e *ValidationError) Error() string { return e.Msg }

func invalid(format string, args ...any) error {
	return &ValidationError{Msg: fmt.Sprintf(format, args...)}
}

// secretHeaders may not be fixed headers: they carry credentials, which
// belong in a connection (stored encrypted, per user or shared), not in the
// catalog that every admin can read.
var secretHeaders = map[string]bool{
	"authorization": true, "proxy-authorization": true, "cookie": true,
	"x-api-key": true, "api-key": true, "apikey": true,
}

// secretHeaderWords mark a header name as a credential when they appear in it
// (X-Auth-Token, X-Access-Token, Private-Token, X-Client-Secret, ...).
var secretHeaderWords = []string{"auth", "token", "secret", "password", "passwd", "api-key", "apikey", "api_key", "session", "cookie", "credential"}

// reservedHeaders are set by the proxy or the HTTP client; a fixed header
// must not replace them.
var reservedHeaders = map[string]bool{
	"host": true, "content-type": true, "content-length": true, "content-encoding": true,
	"transfer-encoding": true, "connection": true, "keep-alive": true, "upgrade": true, "te": true, "trailer": true,
	"accept": true, "accept-encoding": true, "mcp-session-id": true, "mcp-protocol-version": true,
	"x-sandbox-token": true,
}

// ValidateURL accepts an https URL with a host and no credentials in it.
func ValidateURL(raw string) error {
	if raw == "" {
		return invalid("url is required")
	}
	if len(raw) > maxURL {
		return invalid("url is too long")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return invalid("url is not a valid URL")
	}
	if u.Scheme != "https" {
		return invalid("url must start with https://")
	}
	if u.Host == "" || u.Hostname() == "" {
		return invalid("url has no host")
	}
	if u.User != nil {
		return invalid("url must not hold a user name or password: use the server's sign-in instead")
	}
	if u.Fragment != "" {
		return invalid("url must not have a #fragment")
	}
	return nil
}

// ValidateHeaders checks fixed headers: valid names, no credentials, nothing
// the proxy sets itself, and values on one line.
func ValidateHeaders(h map[string]string) error {
	if len(h) > maxHeaders {
		return invalid("at most %d fixed headers", maxHeaders)
	}
	seen := map[string]string{}
	for name, value := range h {
		if !isToken(name) {
			return invalid("header name %q is not valid", name)
		}
		lower := strings.ToLower(name)
		if prev, dup := seen[lower]; dup {
			return invalid("headers %q and %q are the same header", prev, name)
		}
		seen[lower] = name
		if reservedHeaders[lower] {
			return invalid("header %s is set by AgentOrbit and can't be fixed", name)
		}
		if secretHeaders[lower] || containsAny(lower, secretHeaderWords) {
			return invalid("header %s looks like a credential: fixed headers are sent for every user and shown to admins, so put secrets in a connection token instead", name)
		}
		if len(value) > maxHeaderValue {
			return invalid("header %s: value is too long", name)
		}
		if strings.ContainsAny(value, "\r\n\x00") {
			return invalid("header %s: value must be on one line", name)
		}
	}
	return nil
}

// ValidateServer checks a catalog entry an admin is adding (existing nil) or
// editing (existing is the stored entry). It normalises srv in place:
// trimmed fields, display name defaulted to the name.
//
// New entries take auth none or bearer. An edit may also keep an imported
// entry's basic or api_key, and an http URL it already had (imported from
// an old credential or template), but not switch to either.
func ValidateServer(srv *Server, existing *Server) error {
	srv.Name = strings.TrimSpace(srv.Name)
	srv.DisplayName = strings.TrimSpace(srv.DisplayName)
	srv.URL = strings.TrimSpace(srv.URL)
	srv.AuthType = strings.TrimSpace(srv.AuthType)
	if !ValidName(srv.Name) {
		return invalid("name must be 1-64 letters, digits, '.', '_' or '-', starting with a letter or digit")
	}
	if existing != nil && srv.Name != existing.Name {
		return invalid("name can't be changed: factories refer to it")
	}
	if srv.DisplayName == "" {
		srv.DisplayName = srv.Name
	}
	if len([]rune(srv.DisplayName)) > maxDisplayName {
		return invalid("display_name is too long")
	}
	if strings.ContainsAny(srv.DisplayName, "\r\n\x00") {
		return invalid("display_name must be on one line")
	}
	if existing == nil || srv.URL != existing.URL {
		if err := ValidateURL(srv.URL); err != nil {
			return err
		}
	}
	switch srv.AuthType {
	case AuthNone, AuthBearer:
	case AuthBasic, AuthAPIKey:
		if existing == nil || existing.AuthType != srv.AuthType {
			return invalid("auth_type must be none or bearer")
		}
	default:
		return invalid("auth_type must be none or bearer")
	}
	headers := make(map[string]string, len(srv.Headers))
	for k, v := range srv.Headers {
		k = strings.TrimSpace(k)
		if _, dup := headers[k]; dup {
			return invalid("header %s is given twice", k)
		}
		headers[k] = strings.TrimSpace(v)
	}
	srv.Headers = headers
	if err := ValidateHeaders(srv.Headers); err != nil {
		return err
	}
	srv.TokenHelp.URL = strings.TrimSpace(srv.TokenHelp.URL)
	if srv.TokenHelp.URL != "" {
		u, err := url.Parse(srv.TokenHelp.URL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return invalid("token_help.url must be an http(s) link")
		}
	}
	scopes := srv.TokenHelp.Scopes[:0:0]
	for _, s := range srv.TokenHelp.Scopes {
		if s = strings.TrimSpace(s); s != "" {
			scopes = append(scopes, s)
		}
	}
	if len(scopes) > maxScopes {
		return invalid("at most %d scopes", maxScopes)
	}
	srv.TokenHelp.Scopes = scopes
	return nil
}

// isToken reports whether s is an HTTP header field name (RFC 9110 token).
func isToken(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, c := range []byte(s) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}
	return true
}

func containsAny(s string, words []string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// CreateServer adds a new catalog entry. It fails with ErrExists when the
// name is taken. Validation is the caller's (ValidateServer).
func (s *Store) CreateServer(ctx context.Context, srv Server) error {
	srv.BuiltIn = false
	added, err := insertServerIfAbsent(ctx, s.db, srv, s.stamp())
	if err != nil {
		return err
	}
	if !added {
		return ErrExists
	}
	return nil
}

// UpdateServer replaces the editable fields of an existing entry. Its name
// and built_in flag stay. Its connections stay too, unless the URL moves to
// another origin: then they are deleted and listed in the result, so no
// stored token is ever sent to a host it wasn't made for. It fails with
// ErrNoServer when absent.
func (s *Store) UpdateServer(ctx context.Context, srv Server) (Dropped, error) {
	existing, err := s.GetServer(ctx, srv.Name)
	if err != nil {
		return Dropped{}, err
	}
	if existing == nil {
		return Dropped{}, ErrNoServer
	}
	return s.putServerTx(ctx, srv)
}

// SameOrigin reports whether two server URLs share scheme, host and port
// (an absent port is the scheme's default). URLs that don't parse never
// match.
func SameOrigin(a, b string) bool {
	oa, okA := origin(a)
	ob, okB := origin(b)
	return okA && okB && oa == ob
}

func origin(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port), true
}

// RemoveServer deletes a catalog entry and its connections, unless it is
// built in (ErrBuiltIn). It fails with ErrNoServer when absent.
func (s *Store) RemoveServer(ctx context.Context, name string) error {
	srv, err := s.GetServer(ctx, name)
	if err != nil {
		return err
	}
	if srv == nil {
		return ErrNoServer
	}
	if srv.BuiltIn {
		return ErrBuiltIn
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM mcp_servers WHERE name = ? AND built_in = 0`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrBuiltIn
	}
	return nil
}

// ConnectedUsers returns the usernames with a personal connection to each
// server, sorted. Servers without any are absent.
func (s *Store) ConnectedUsers(ctx context.Context) (map[string][]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.server, COALESCE(u.username, c.user_id) FROM mcp_connections c
		LEFT JOIN users u ON u.id = c.user_id
		WHERE c.user_id IS NOT NULL
		ORDER BY c.server, 2`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var server, user string
		if err := rows.Scan(&server, &user); err != nil {
			return nil, err
		}
		out[server] = append(out[server], user)
	}
	return out, rows.Err()
}
