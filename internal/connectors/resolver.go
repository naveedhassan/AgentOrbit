package connectors

import (
	"context"
	"errors"
	"fmt"
)

// Caller says who is asking for a server.
type Caller struct {
	// UserID is the run's owner; "" for ownerless runs (template triggers,
	// webhooks), which can use only shared connections.
	UserID string
	// Allowed lists the servers the caller may use. nil skips the check
	// (orchestrator-side calls); an empty, non-nil list allows nothing.
	Allowed []string
}

// Source says which connection a server resolved to.
type Source string

const (
	SourceYours  Source = "yours"
	SourceShared Source = "shared"
	SourceNoAuth Source = "no_auth"
)

// Resolved is a server plus the token to call it with.
type Resolved struct {
	Server       Server
	Token        string // "" when the server needs no sign-in
	Source       Source
	ConnectionID string // "" for SourceNoAuth
	Account      string // the connection's account ("@login"), "" when unknown
}

// Resolver picks the connection a caller uses for a server.
type Resolver interface {
	// Resolve returns the server and token for c. Errors wrap
	// ErrUnknownServer, ErrNotAllowed or ErrNotConnected and name the
	// server and the fix.
	Resolve(ctx context.Context, c Caller, server string) (*Resolved, error)
}

var (
	ErrUnknownServer = errors.New("unknown server")
	ErrNotAllowed    = errors.New("server not allowed")
	ErrNotConnected  = errors.New("server not connected")
)

// Error is a resolution failure with a message meant for the agent or user.
type Error struct {
	Kind   error // ErrUnknownServer | ErrNotAllowed | ErrNotConnected
	Server string
	Msg    string
}

func (e *Error) Error() string { return e.Msg }
func (e *Error) Unwrap() error { return e.Kind }

var _ Resolver = (*Store)(nil)

// Resolve applies the caller's allowed list, then uses the caller's own
// connection, else the shared one, else no token for a server without
// sign-in.
func (s *Store) Resolve(ctx context.Context, c Caller, name string) (*Resolved, error) {
	if c.Allowed != nil && !contains(c.Allowed, name) {
		return nil, &Error{Kind: ErrNotAllowed, Server: name,
			Msg: fmt.Sprintf("%s is not one of this agent's MCP servers: add it to the factory's or template's MCP server list", name)}
	}
	srv, err := s.GetServer(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("get server %s: %w", name, err)
	}
	if srv == nil {
		return nil, &Error{Kind: ErrUnknownServer, Server: name,
			Msg: fmt.Sprintf("%s is not in the connectors catalog: an admin can add it on the Connectors page", name)}
	}
	if c.UserID != "" {
		conn, tok, err := s.connectionWithToken(ctx, name, c.UserID)
		if err != nil {
			return nil, err
		}
		if conn != nil {
			return &Resolved{Server: *srv, Token: tok, Source: SourceYours, ConnectionID: conn.ID, Account: conn.Account}, nil
		}
	}
	conn, tok, err := s.connectionWithToken(ctx, name, "")
	if err != nil {
		return nil, err
	}
	if conn != nil {
		return &Resolved{Server: *srv, Token: tok, Source: SourceShared, ConnectionID: conn.ID, Account: conn.Account}, nil
	}
	if srv.AuthType == AuthNone {
		return &Resolved{Server: *srv, Source: SourceNoAuth}, nil
	}
	who := "this run's owner"
	if c.UserID == "" {
		who = "this run (it has no owner, so it needs a shared connection)"
	} else if u := s.Username(ctx, c.UserID); u != "" {
		who = "@" + u
	}
	return nil, &Error{Kind: ErrNotConnected, Server: name,
		Msg: fmt.Sprintf("%s is not connected for %s: connect it on the Connectors page", name, who)}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
