package internal

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newTestServer(t *testing.T) *Server {
	t.Helper()

	store := newTestStore(t)

	newTestAccount(t, store, "tester", "test-token", false)

	templates := NewTemplateRegistry()
	templates.templates["kb-assistant"] = &AgentTemplate{
		ID:   "kb-assistant",
		Name: "KB Assistant",
	}

	return NewServer(
		&Config{Scheme: "http", ListenAddr: ":0", BaseDomain: "example.com"},
		store,
		nil, // orchestrator
		templates,
		newFakeRuntime(), // runtime
		nil, nil, nil, nil,
		nil, // pool
		nil, // webhookHandler
		nil, // chatRelay
	)
}

func TestHandleTakeover_Success(t *testing.T) {
	s := newTestServer(t)

	user, _ := s.store.GetUserBySession("test-token")

	sb := &Sandbox{
		ID:          "sb-1",
		UserID:      user.ID,
		Subdomain:   "sx-test",
		ContainerID: "sx-test",
		Password:    "pw123",
		Status:      "running",
	}
	if err := s.store.CreateSandbox(sb); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	ex := testExecution()
	ex.UserID = user.ID
	ex.State = StateExecuting
	ex.SandboxID = sb.ID
	if err := s.store.CreateExecution(ex); err != nil {
		t.Fatalf("create execution: %v", err)
	}

	req := httptest.NewRequest("POST", "/api/executions/"+ex.ID+"/takeover", nil)
	req.AddCookie(&http.Cookie{Name: "session_token", Value: "test-token"})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Ok   bool `json:"ok"`
		Data struct {
			SandboxURL string `json:"sandbox_url"`
			SessionID  string `json:"session_id"`
			Password   string `json:"password"`
			State      string `json:"state"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if resp.Data.SandboxURL == "" {
		t.Fatal("expected non-empty sandbox_url")
	}
	if resp.Data.SessionID != ex.SessionID {
		t.Fatalf("expected session %s, got %s", ex.SessionID, resp.Data.SessionID)
	}
	if resp.Data.State != "executing" {
		t.Fatalf("expected state executing, got %s", resp.Data.State)
	}
}

func TestHandleTakeover_WrongState(t *testing.T) {
	s := newTestServer(t)

	user, _ := s.store.GetUserBySession("test-token")
	ex := testExecution()
	ex.UserID = user.ID
	ex.State = StateCompleted
	if err := s.store.CreateExecution(ex); err != nil {
		t.Fatalf("create execution: %v", err)
	}

	req := httptest.NewRequest("POST", "/api/executions/"+ex.ID+"/takeover", nil)
	req.AddCookie(&http.Cookie{Name: "session_token", Value: "test-token"})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestHandleTakeover_NotFound(t *testing.T) {
	s := newTestServer(t)

	req := httptest.NewRequest("POST", "/api/executions/nonexistent/takeover", nil)
	req.AddCookie(&http.Cookie{Name: "session_token", Value: "test-token"})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

func TestHandleExplore_UnknownTemplate(t *testing.T) {
	s := newTestServer(t)

	body := `{"template_id": "nonexistent"}`
	req := httptest.NewRequest("POST", "/api/sessions/explore", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "session_token", Value: "test-token"})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandleTakeover_Unauthenticated(t *testing.T) {
	s := newTestServer(t)
	req := httptest.NewRequest("POST", "/api/executions/some-id/takeover", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}
}
