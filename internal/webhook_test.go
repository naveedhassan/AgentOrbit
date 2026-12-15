package internal

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

var webhookTestKey = bytes.Repeat([]byte{7}, 32)

func signBody(secret string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

func createSecretTrigger(t *testing.T, e *testEnv, h *WebhookHandler, source, secret string) *httptest.ResponseRecorder {
	t.Helper()
	s := &Server{store: e.store, templates: e.tmpls, webhookHandler: h}
	body := `{"source":"` + source + `","template_id":"auto","event_filter":["*"],"secret":"` + secret + `"}`
	rec := httptest.NewRecorder()
	s.handleCreateTrigger(rec, httptest.NewRequest("POST", "/api/triggers", strings.NewReader(body)))
	return rec
}

func postHook(h *WebhookHandler, source, body, sig string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/hooks/"+source, strings.NewReader(body))
	if sig != "" {
		req.Header.Set("X-Hub-Signature-256", sig)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestWebhookSecretSurvivesRestart(t *testing.T) {
	e := newTestEnv(t)
	h1 := NewWebhookHandler(e.store, e.o, e.tmpls)
	h1.SetSecretKey(webhookTestKey)
	if rec := createSecretTrigger(t, e, h1, "gh", "s3cret"); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}

	// The stored value is encrypted, not the plaintext secret.
	var stored []byte
	if err := e.store.db.QueryRow(`SELECT webhook_secret FROM triggers`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if len(stored) == 0 || bytes.Contains(stored, []byte("s3cret")) {
		t.Fatalf("webhook_secret must be stored encrypted, got %q", stored)
	}

	// "Restart": a fresh handler that re-registers secrets from the store.
	h2 := NewWebhookHandler(e.store, e.o, e.tmpls)
	h2.SetSecretKey(webhookTestKey)
	if err := h2.LoadSecrets(); err != nil {
		t.Fatalf("LoadSecrets: %v", err)
	}
	payload := `{"a":1}`
	if rec := postHook(h2, "gh", payload, signBody("s3cret", []byte(payload))); rec.Code != http.StatusOK {
		t.Errorf("signed after restart = %d %s", rec.Code, rec.Body.String())
	}
	if rec := postHook(h2, "gh", payload, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("unsigned after restart = %d, want 401", rec.Code)
	}
	if rec := postHook(h2, "gh", payload, signBody("wrong", []byte(payload))); rec.Code != http.StatusUnauthorized {
		t.Errorf("badly signed after restart = %d, want 401", rec.Code)
	}
}

func TestWebhookRefusesSourceWithSecretButNoVerifier(t *testing.T) {
	e := newTestEnv(t)
	h1 := NewWebhookHandler(e.store, e.o, e.tmpls)
	h1.SetSecretKey(webhookTestKey)
	createSecretTrigger(t, e, h1, "gh", "s3cret")

	// A handler that never loaded the secrets must fail closed, not accept anything.
	h2 := NewWebhookHandler(e.store, e.o, e.tmpls)
	payload := `{"a":1}`
	for name, sig := range map[string]string{"unsigned": "", "signed": signBody("s3cret", []byte(payload))} {
		if rec := postHook(h2, "gh", payload, sig); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s with no verifier = %d, want 401", name, rec.Code)
		}
	}
}

func TestWebhookSourceWithoutSecretStaysOpen(t *testing.T) {
	e := newTestEnv(t)
	h := NewWebhookHandler(e.store, e.o, e.tmpls)
	s := &Server{store: e.store, templates: e.tmpls, webhookHandler: h}
	rec := httptest.NewRecorder()
	s.handleCreateTrigger(rec, httptest.NewRequest("POST", "/api/triggers",
		strings.NewReader(`{"source":"open","template_id":"auto","event_filter":["*"]}`)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	if rec := postHook(h, "open", `{}`, ""); rec.Code != http.StatusOK {
		t.Errorf("unsigned to a source with no secret = %d, want 200", rec.Code)
	}
}

func TestWebhookSecretWithoutKeyIsRejected(t *testing.T) {
	e := newTestEnv(t)
	h := NewWebhookHandler(e.store, e.o, e.tmpls) // no key
	rec := createSecretTrigger(t, e, h, "gh", "s3cret")
	if rec.Code < 400 {
		t.Errorf("create with secret and no key = %d, want an error", rec.Code)
	}
	if ts, _ := e.store.ListTriggers(); len(ts) != 0 {
		t.Errorf("trigger must not be stored when its secret cannot be encrypted, got %d", len(ts))
	}
}
