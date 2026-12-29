package connectors

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestResolveOwnerThenSharedThenNoAuth(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	addServer(t, s, "gh", AuthBearer)
	addServer(t, s, "public", AuthNone)
	addUser(t, db, "alice")
	addUser(t, db, "bob")
	mine, _ := s.PutConnection(ctx, "gh", "alice", "alice-tok", "@alice")
	shared, _ := s.PutConnection(ctx, "gh", "", "shared-tok", "@bot")

	cases := []struct {
		name   string
		caller Caller
		server string
		token  string
		source Source
		connID string
	}{
		{"owner's own", Caller{UserID: "alice"}, "gh", "alice-tok", SourceYours, mine.ID},
		{"owner without one gets shared", Caller{UserID: "bob"}, "gh", "shared-tok", SourceShared, shared.ID},
		{"ownerless gets shared", Caller{}, "gh", "shared-tok", SourceShared, shared.ID},
		{"no sign-in", Caller{UserID: "bob"}, "public", "", SourceNoAuth, ""},
	}
	for _, c := range cases {
		res, err := s.Resolve(ctx, c.caller, c.server)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if res.Token != c.token || res.Source != c.source || res.ConnectionID != c.connID || res.Server.Name != c.server {
			t.Errorf("%s: got %+v", c.name, res)
		}
	}

	// Without the shared connection, bob is not connected; alice still is.
	if err := s.DeleteConnection(ctx, "gh", ""); err != nil {
		t.Fatal(err)
	}
	_, err := s.Resolve(ctx, Caller{UserID: "bob"}, "gh")
	if !errors.Is(err, ErrNotConnected) || !strings.Contains(err.Error(), "gh is not connected") || !strings.Contains(err.Error(), "Connectors page") {
		t.Errorf("bob = %v", err)
	}
	_, err = s.Resolve(ctx, Caller{}, "gh")
	if !errors.Is(err, ErrNotConnected) || !strings.Contains(err.Error(), "shared connection") {
		t.Errorf("ownerless = %v", err)
	}
	if res, err := s.Resolve(ctx, Caller{UserID: "alice"}, "gh"); err != nil || res.Source != SourceYours {
		t.Errorf("alice = %+v %v", res, err)
	}
}

func TestResolveAllowedList(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	addServer(t, s, "public", AuthNone)
	addServer(t, s, "other", AuthNone)

	if _, err := s.Resolve(ctx, Caller{Allowed: []string{"public"}}, "public"); err != nil {
		t.Errorf("listed server: %v", err)
	}
	_, err := s.Resolve(ctx, Caller{Allowed: []string{"public"}}, "other")
	if !errors.Is(err, ErrNotAllowed) || !strings.Contains(err.Error(), "other") {
		t.Errorf("unlisted server = %v", err)
	}
	if _, err := s.Resolve(ctx, Caller{Allowed: []string{}}, "public"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("empty list = %v, want not allowed", err)
	}
	if _, err := s.Resolve(ctx, Caller{Allowed: nil}, "other"); err != nil {
		t.Errorf("nil list skips the check: %v", err)
	}
	// The list is checked before the catalog, so a sandbox can't probe it.
	if _, err := s.Resolve(ctx, Caller{Allowed: []string{"public"}}, "ghost"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("unlisted unknown server = %v", err)
	}
}

func TestResolveUnknownServer(t *testing.T) {
	s, _ := newTestStore(t)
	_, err := s.Resolve(context.Background(), Caller{UserID: "x"}, "ghost")
	var re *Error
	if !errors.Is(err, ErrUnknownServer) || !errors.As(err, &re) || re.Server != "ghost" || !strings.Contains(err.Error(), "catalog") {
		t.Errorf("err = %v", err)
	}
}

// A missing connection names the user who needs to connect it.
func TestResolveNotConnectedNamesTheUser(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	addServer(t, s, "gh", AuthBearer)
	addUser(t, db, "u1")
	if _, err := db.Exec(`UPDATE users SET username = 'naveed' WHERE id = 'u1'`); err != nil {
		t.Fatal(err)
	}
	addUser(t, db, "u2") // no username: falls back to "this run's owner"

	_, err := s.Resolve(ctx, Caller{UserID: "u1"}, "gh")
	if want := "gh is not connected for @naveed: connect it on the Connectors page"; err == nil || err.Error() != want {
		t.Errorf("u1 = %v, want %q", err, want)
	}
	_, err = s.Resolve(ctx, Caller{UserID: "u2"}, "gh")
	if err == nil || !strings.Contains(err.Error(), "for this run's owner") {
		t.Errorf("u2 = %v", err)
	}
}
