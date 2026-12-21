package internal

import (
	"net/http"
	"testing"
)

// Credentials, triggers and metrics have no owner: they are shared by every
// user of the orchestrator, and credentials and triggers act system-wide. An
// ordinary account must not read or change them; an admin can.
func TestSharedResourcesAreAdminOnly(t *testing.T) {
	_, e, _ := newAuthServer(t)
	proxy := NewMCPProxy(&memCredStore{creds: map[string]*Credential{}}, nil, e.tmpls, e.store, nil, e.cfg)
	s := NewServer(e.cfg, e.store, e.o, e.tmpls, nil, e.broker, proxy, nil, nil, nil, nil, nil)

	cases := []struct{ method, path, body string }{
		{"GET", "/api/credentials", ""},
		{"POST", "/api/credentials", `{"service_name":"x","auth_type":"Bearer","token":"t"}`},
		{"DELETE", "/api/credentials/x", ""},
		{"GET", "/api/triggers", ""},
		{"POST", "/api/triggers", `{"source":"github","template_id":"kb-assistant"}`},
		{"PUT", "/api/triggers/abc", `{"enabled":false}`},
		{"GET", "/api/metrics", ""},
	}
	for _, c := range cases {
		if w := do(s, c.method, c.path, "tok-a", c.body); w.Code != http.StatusForbidden {
			t.Errorf("%s %s as an ordinary user = %d, want 403", c.method, c.path, w.Code)
		}
		if w := do(s, c.method, c.path, "", c.body); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a session = %d, want 401", c.method, c.path, w.Code)
		}
	}
	for _, p := range []string{"/api/credentials", "/api/triggers", "/api/metrics"} {
		if w := do(s, "GET", p, "tok-admin", ""); w.Code != http.StatusOK {
			t.Errorf("GET %s as admin = %d, want 200: %s", p, w.Code, w.Body.String())
		}
	}
}

// PUT /api/triggers/{id} used to 404 for every id: the handler looked for the
// id one path segment too far along.
func TestUpdateTriggerFindsItsTrigger(t *testing.T) {
	_, e, _ := newAuthServer(t)
	proxy := NewMCPProxy(&memCredStore{creds: map[string]*Credential{}}, nil, e.tmpls, e.store, nil, e.cfg)
	s := NewServer(e.cfg, e.store, e.o, e.tmpls, nil, e.broker, proxy, nil, nil, nil, NewWebhookHandler(e.store, e.o, e.tmpls), nil)

	w := do(s, "POST", "/api/triggers", "tok-admin", `{"source":"hooksrc","template_id":"auto"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create trigger = %d %s", w.Code, w.Body)
	}
	var created struct {
		ID string `json:"id"`
	}
	decodeData(t, w.Body.Bytes(), &created)

	w = do(s, "PUT", "/api/triggers/"+created.ID, "tok-admin", `{"enabled":false,"event_filter":["push"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("update trigger = %d %s", w.Code, w.Body)
	}
	got, err := e.store.GetTrigger(created.ID)
	if err != nil || got == nil || got.Enabled || got.EventFilter != `["push"]` {
		t.Errorf("trigger after update = %+v (err %v)", got, err)
	}
	if c := do(s, "PUT", "/api/triggers/missing", "tok-admin", `{"enabled":false}`).Code; c != http.StatusNotFound {
		t.Errorf("update of an unknown trigger = %d, want 404", c)
	}
}
