package internal

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// newTestAccount creates an account with a live session whose cookie value is token.
func newTestAccount(t *testing.T, s *Store, username, token string, admin bool) *User {
	t.Helper()
	u, err := s.CreateLocalAccount(username, "password-"+username, admin)
	if err != nil {
		t.Fatalf("create account %s: %v", username, err)
	}
	if err := s.CreateSession(token, u.ID); err != nil {
		t.Fatalf("create session: %v", err)
	}
	return u
}

// newAuthServer builds a Server on the fake-backed orchestrator with two
// ordinary users (tokens tok-a, tok-b) and an admin (tok-admin).
func newAuthServer(t *testing.T) (*Server, *testEnv, map[string]*User) {
	t.Helper()
	e := newTestEnv(t)
	users := map[string]*User{
		"a":     newTestAccount(t, e.store, "alice", "tok-a", false),
		"b":     newTestAccount(t, e.store, "bob", "tok-b", false),
		"admin": newTestAccount(t, e.store, "root", "tok-admin", true),
	}
	s := NewServer(e.cfg, e.store, e.o, e.tmpls, nil, e.broker, nil, nil, nil, nil, nil, nil)
	return s, e, users
}

func do(s *Server, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.AddCookie(&http.Cookie{Name: "session_token", Value: token})
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	return w
}

func login(s *Server, username, password string) *httptest.ResponseRecorder {
	form := url.Values{"username": {username}, "password": {password}}
	req := httptest.NewRequest("POST", "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	return w
}

func sessionCookie(w *httptest.ResponseRecorder) string {
	for _, c := range w.Result().Cookies() {
		if c.Name == "session_token" {
			return c.Value
		}
	}
	return ""
}

// ---- accounts and login ----

func TestAuthPasswordIsHashed(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.CreateLocalAccount("carol", "correct-horse", false); err != nil {
		t.Fatal(err)
	}
	_, hash, err := s.GetUserByUsername("carol")
	if err != nil || hash == "" {
		t.Fatalf("hash = %q, err = %v", hash, err)
	}
	if hash == "correct-horse" || !strings.HasPrefix(hash, "$2") {
		t.Fatalf("password not stored as bcrypt: %q", hash)
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte("correct-horse")) != nil {
		t.Fatal("hash does not verify")
	}
}

func TestAuthAccountValidation(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.CreateLocalAccount("dave", "short", false); err == nil {
		t.Fatal("short password accepted")
	}
	if _, err := s.CreateLocalAccount("dave", strings.Repeat("x", 73), false); err == nil {
		t.Fatal("over-long password accepted")
	}
	if _, err := s.CreateLocalAccount("  ", "long-enough-pw", false); err == nil {
		t.Fatal("blank username accepted")
	}
	if _, err := s.CreateLocalAccount("dave", "long-enough-pw", false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateLocalAccount("dave", "another-long-pw", false); err != ErrUsernameTaken {
		t.Fatalf("duplicate username: got %v, want ErrUsernameTaken", err)
	}
}

func TestAuthLogin(t *testing.T) {
	s, _, _ := newAuthServer(t)

	w := login(s, "alice", "password-alice")
	if w.Code != http.StatusFound {
		t.Fatalf("login = %d: %s", w.Code, w.Body.String())
	}
	tok := sessionCookie(w)
	if tok == "" {
		t.Fatal("no session cookie")
	}
	if w := do(s, "GET", "/api/templates", tok, ""); w.Code != http.StatusOK {
		t.Fatalf("authenticated request = %d", w.Code)
	}

	// Each login gets its own session.
	tok2 := sessionCookie(login(s, "alice", "password-alice"))
	if tok2 == "" || tok2 == tok {
		t.Fatalf("second login reused session: %q vs %q", tok2, tok)
	}
}

func TestAuthLoginRejectsBadCredentials(t *testing.T) {
	s, _, _ := newAuthServer(t)
	for name, c := range map[string][2]string{
		"wrong password": {"alice", "nope-nope-nope"},
		"unknown user":   {"mallory", "password-alice"},
		"empty":          {"", ""},
	} {
		w := login(s, c[0], c[1])
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s: login = %d, want 401", name, w.Code)
		}
		if sessionCookie(w) != "" {
			t.Errorf("%s: session cookie issued", name)
		}
	}
}

func TestAuthSharedPasswordNoLongerWorks(t *testing.T) {
	s, _, _ := newAuthServer(t)
	form := url.Values{"password": {"password-alice"}}
	req := httptest.NewRequest("POST", "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("password-only login = %d, want 401", w.Code)
	}
}

func TestAuthRequiresSession(t *testing.T) {
	s, _, _ := newAuthServer(t)
	if w := do(s, "GET", "/api/templates", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("no cookie = %d, want 401", w.Code)
	}
	if w := do(s, "GET", "/api/templates", "forged", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("forged cookie = %d, want 401", w.Code)
	}
	if w := do(s, "GET", "/dashboard", "", ""); w.Code != http.StatusFound {
		t.Fatalf("dashboard without session = %d, want redirect", w.Code)
	}
}

func TestAuthExpiredSession(t *testing.T) {
	s, e, users := newAuthServer(t)
	past := now().Add(-time.Hour).Format(timeFormat)
	if _, err := e.store.DB().Exec(`UPDATE sessions SET expires_at = ? WHERE token = 'tok-a'`, past); err != nil {
		t.Fatal(err)
	}
	if w := do(s, "GET", "/api/templates", "tok-a", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("expired session = %d, want 401", w.Code)
	}
	_ = users
}

func TestAuthLogout(t *testing.T) {
	s, _, _ := newAuthServer(t)
	if w := do(s, "POST", "/logout", "tok-a", ""); w.Code != http.StatusFound {
		t.Fatalf("logout = %d", w.Code)
	}
	if w := do(s, "GET", "/api/templates", "tok-a", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("session usable after logout: %d", w.Code)
	}
	if w := do(s, "GET", "/api/templates", "tok-b", ""); w.Code != http.StatusOK {
		t.Fatalf("logout ended someone else's session: %d", w.Code)
	}
}

func TestAuthBootstrapAdmin(t *testing.T) {
	store := newTestStore(t)
	cfg := &Config{AdminUsername: "boss", AdminPassword: "first-password"}
	if err := EnsureBootstrapAdmin(store, cfg); err != nil {
		t.Fatal(err)
	}
	u, err := store.Authenticate("boss", "first-password")
	if err != nil || u == nil || !u.IsAdmin {
		t.Fatalf("bootstrap admin = %+v, err %v", u, err)
	}

	// A later start with a different env password must not reset the account.
	cfg.AdminPassword = "changed-password"
	if err := EnsureBootstrapAdmin(store, cfg); err != nil {
		t.Fatal(err)
	}
	if u, _ := store.Authenticate("boss", "first-password"); u == nil {
		t.Fatal("bootstrap rewrote an existing account's password")
	}
	if u, _ := store.Authenticate("boss", "changed-password"); u != nil {
		t.Fatal("env password replaced the stored password")
	}
}

func TestAuthConfigRequiresAdminPassword(t *testing.T) {
	t.Setenv("BASE_DOMAIN", "example.com")
	t.Setenv("ADMIN_PASSWORD", "")
	t.Setenv("SHARED_PASSWORD", "")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("config loaded without an admin password")
	}
	t.Setenv("ADMIN_PASSWORD", "short")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("config accepted a too-short admin password")
	}
	t.Setenv("ADMIN_PASSWORD", "long-enough-pw")
	cfg, err := LoadConfig()
	if err != nil || cfg.AdminUsername != "admin" {
		t.Fatalf("cfg = %+v, err %v", cfg, err)
	}
}

func TestAuthAdminCreatesUsers(t *testing.T) {
	s, _, _ := newAuthServer(t)

	body := `{"username":"erin","password":"erin-password"}`
	if w := do(s, "POST", "/api/users", "tok-a", body); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin create = %d, want 403", w.Code)
	}
	if w := do(s, "GET", "/api/users", "tok-a", ""); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin list = %d, want 403", w.Code)
	}
	if w := do(s, "POST", "/api/users", "", body); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous create = %d, want 401", w.Code)
	}

	if w := do(s, "POST", "/api/users", "tok-admin", body); w.Code != http.StatusCreated {
		t.Fatalf("admin create = %d: %s", w.Code, w.Body.String())
	}
	if w := do(s, "POST", "/api/users", "tok-admin", body); w.Code != http.StatusConflict {
		t.Fatalf("duplicate create = %d, want 409", w.Code)
	}
	if w := do(s, "POST", "/api/users", "tok-admin", `{"username":"x","password":"short"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("weak password = %d, want 400", w.Code)
	}

	// The new account can sign in and is not an admin.
	w := login(s, "erin", "erin-password")
	if w.Code != http.StatusFound {
		t.Fatalf("new user login = %d", w.Code)
	}
	if w := do(s, "GET", "/api/users", sessionCookie(w), ""); w.Code != http.StatusForbidden {
		t.Fatalf("new user is admin: %d", w.Code)
	}

	// The list never exposes password hashes or session tokens.
	w = do(s, "GET", "/api/users", "tok-admin", "")
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "$2") || strings.Contains(w.Body.String(), "session") {
		t.Fatalf("list = %d, leaks secrets: %s", w.Code, w.Body.String())
	}
}

// ---- ownership ----

func ownedExec(t *testing.T, e *testEnv, owner *User, state ExecutionState) *Execution {
	t.Helper()
	ex := e.newExec(t, "gated", state)
	if _, err := e.store.DB().Exec(`UPDATE executions SET user_id = ? WHERE id = ?`, nilIfEmpty(ownerID(owner)), ex.ID); err != nil {
		t.Fatal(err)
	}
	ex.UserID = ownerID(owner)
	if state == StateAwaitingApproval {
		// The review-queue page dereferences the pending action.
		pa := pendingActionJSON(&PendingAction{Tool: "confidence_review", Title: "review"})
		if _, err := e.store.DB().Exec(`UPDATE executions SET pending_action = ? WHERE id = ?`, pa, ex.ID); err != nil {
			t.Fatal(err)
		}
	}
	return ex
}

// linkSandbox points the execution at the sandbox, as provisioning does.
func linkSandbox(t *testing.T, e *testEnv, ex *Execution, sb *Sandbox) {
	t.Helper()
	if _, err := e.store.DB().Exec(`UPDATE executions SET sandbox_id = ? WHERE id = ?`, sb.ID, ex.ID); err != nil {
		t.Fatal(err)
	}
}

func ownerID(u *User) string {
	if u == nil {
		return ""
	}
	return u.ID
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func TestOwnershipInvokeRecordsOwner(t *testing.T) {
	s, e, users := newAuthServer(t)
	w := do(s, "POST", "/api/invoke", "tok-a", `{"template_id":"auto"}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("invoke = %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Data struct {
			ID string `json:"execution_id"`
		} `json:"data"`
	}
	json.Unmarshal(w.Body.Bytes(), &resp)
	ex, _ := e.store.GetExecution(resp.Data.ID)
	if ex == nil || ex.UserID != users["a"].ID {
		t.Fatalf("execution owner = %+v, want %s", ex, users["a"].ID)
	}
}

func TestOwnershipExecutionIsolation(t *testing.T) {
	s, e, users := newAuthServer(t)
	exA := ownedExec(t, e, users["a"], StateAwaitingApproval)
	linkSandbox(t, e, exA, e.newSandbox(t, exA, "10.0.0.5"))

	base := "/api/executions/" + exA.ID

	// Owner sees it.
	if w := do(s, "GET", base, "tok-a", ""); w.Code != http.StatusOK {
		t.Fatalf("owner GET = %d: %s", w.Code, w.Body.String())
	}

	// Another user gets 404 (not 403) for every execution route.
	probes := []struct{ method, path string }{
		{"GET", base},
		{"GET", base + "/stream"},
		{"GET", base + "/chat"},
		{"GET", base + "/chat/stream"},
		{"GET", base + "/files/out.txt"},
		{"POST", base + "/approve"},
		{"POST", base + "/approve-with-edit"},
		{"POST", base + "/reject"},
		{"POST", base + "/re-investigate"},
		{"POST", base + "/steer"},
		{"POST", base + "/takeover"},
		{"POST", base + "/continue"},
		{"POST", base + "/restore"},
		{"POST", base + "/stop"},
		{"POST", base + "/retry"},
		{"POST", base + "/reassign"},
	}
	for _, p := range probes {
		w := do(s, p.method, p.path, "tok-b", `{"message":"x","template_id":"auto"}`)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s %s as other user = %d, want 404", p.method, p.path, w.Code)
		}
	}
	for _, p := range probes {
		if w := do(s, p.method, p.path, "tok-b", `{}`); strings.Contains(w.Body.String(), exA.ID) && w.Code == http.StatusOK {
			t.Errorf("%s %s leaked the execution", p.method, p.path)
		}
	}

	// The refused calls changed nothing.
	if got := e.get(t, exA.ID); got.State != StateAwaitingApproval {
		t.Fatalf("other user changed state to %s", got.State)
	}
	if w := do(s, "GET", "/chat/"+exA.ID, "tok-b", ""); w.Code != http.StatusNotFound {
		t.Fatalf("chat page as other user = %d, want 404", w.Code)
	}
}

func TestOwnershipExecutionLists(t *testing.T) {
	s, e, users := newAuthServer(t)
	pendA := ownedExec(t, e, users["a"], StateAwaitingApproval)
	pendB := ownedExec(t, e, users["b"], StateAwaitingApproval)
	deadA := ownedExec(t, e, users["a"], StateDeadLetter)
	deadB := ownedExec(t, e, users["b"], StateDeadLetter)
	system := ownedExec(t, e, nil, StateDeadLetter) // webhook/cron

	check := func(name, token, path string, want, notWant []string) {
		t.Helper()
		w := do(s, "GET", path, token, "")
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %s = %d", name, path, w.Code)
		}
		body := w.Body.String()
		for _, id := range want {
			if !strings.Contains(body, id) {
				t.Errorf("%s: %s missing %s", name, path, id)
			}
		}
		for _, id := range notWant {
			if strings.Contains(body, id) {
				t.Errorf("%s: %s leaked %s", name, path, id)
			}
		}
	}

	check("pending as a", "tok-a", "/api/executions/pending", []string{pendA.ID}, []string{pendB.ID})
	check("pending as b", "tok-b", "/api/executions/pending", []string{pendB.ID}, []string{pendA.ID})
	check("dead letters as a", "tok-a", "/api/executions/dead-letters", []string{deadA.ID}, []string{deadB.ID, system.ID})
	check("dead letters as b", "tok-b", "/api/executions/dead-letters", []string{deadB.ID}, []string{deadA.ID, system.ID})
	check("dead letters as admin", "tok-admin", "/api/executions/dead-letters", []string{system.ID}, []string{deadA.ID, deadB.ID})

	check("dashboard as a", "tok-a", "/dashboard", []string{pendA.ID[:8]}, []string{pendB.ID[:8], deadB.ID[:8]})
	check("dashboard as b", "tok-b", "/dashboard", []string{pendB.ID[:8]}, []string{pendA.ID[:8], deadA.ID[:8]})
	check("review queue as a", "tok-a", "/dashboard/reviews", []string{pendA.ID}, []string{pendB.ID})
	check("dead letter page as b", "tok-b", "/dashboard/dead-letters", []string{deadB.ID}, []string{deadA.ID, system.ID})
	check("chat page as a", "tok-a", "/chat", nil, []string{pendB.ID, deadB.ID})
}

func TestOwnershipSystemExecutionsAreAdminOnly(t *testing.T) {
	s, e, users := newAuthServer(t)
	sys := ownedExec(t, e, nil, StateCompleted)
	if w := do(s, "GET", "/api/executions/"+sys.ID, "tok-a", ""); w.Code != http.StatusNotFound {
		t.Fatalf("user read system execution = %d, want 404", w.Code)
	}
	if w := do(s, "GET", "/api/executions/"+sys.ID, "tok-admin", ""); w.Code != http.StatusOK {
		t.Fatalf("admin read system execution = %d, want 200", w.Code)
	}
	// An admin does not get blanket access to other users' executions.
	exA := ownedExec(t, e, users["a"], StateCompleted)
	if w := do(s, "GET", "/api/executions/"+exA.ID, "tok-admin", ""); w.Code != http.StatusNotFound {
		t.Fatalf("admin read user execution = %d, want 404", w.Code)
	}
}

func TestOwnershipDuplicateEventDoesNotLeak(t *testing.T) {
	s, _, _ := newAuthServer(t)
	hdr := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/invoke", strings.NewReader(`{"template_id":"auto"}`))
		req.Header.Set("Idempotency-Key", "shared-key")
		req.AddCookie(&http.Cookie{Name: "session_token", Value: token})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w
	}
	first := hdr("tok-a")
	if first.Code != http.StatusAccepted {
		t.Fatalf("first invoke = %d", first.Code)
	}
	var resp struct {
		Data struct {
			ID string `json:"execution_id"`
		} `json:"data"`
	}
	json.Unmarshal(first.Body.Bytes(), &resp)

	other := hdr("tok-b")
	if strings.Contains(other.Body.String(), resp.Data.ID) {
		t.Fatalf("duplicate key exposed another user's execution: %s", other.Body.String())
	}
}

func TestOwnershipSandboxIsolation(t *testing.T) {
	s, e, users := newAuthServer(t)
	exA := ownedExec(t, e, users["a"], StateExecuting)
	sbA := e.newSandbox(t, exA, "10.0.0.7")
	if _, err := e.store.DB().Exec(`UPDATE sandboxes SET user_id = ? WHERE id = ?`, users["a"].ID, sbA.ID); err != nil {
		t.Fatal(err)
	}
	exB := ownedExec(t, e, users["b"], StateExecuting)
	sbB := e.newSandbox(t, exB, "10.0.0.8")
	if _, err := e.store.DB().Exec(`UPDATE sandboxes SET user_id = ? WHERE id = ?`, users["b"].ID, sbB.ID); err != nil {
		t.Fatal(err)
	}

	// Lists are filtered.
	w := do(s, "GET", "/api/sandboxes", "tok-a", "")
	if !strings.Contains(w.Body.String(), sbA.ID) || strings.Contains(w.Body.String(), sbB.ID) {
		t.Fatalf("sandbox list for a: %s", w.Body.String())
	}

	// B cannot touch A's sandbox through any route.
	for _, p := range []struct{ method, path string }{
		{"POST", "/api/sandboxes/" + sbA.ID + "/destroy"},
		{"POST", "/api/sandboxes/" + sbA.ID + "/pause"},
		{"POST", "/api/sandboxes/" + sbA.ID + "/resume"},
		{"GET", "/api/sandbox/" + sbA.ID + "/artifacts"},
		{"GET", "/api/sandbox/" + sbA.ID + "/artifacts/out.txt"},
	} {
		if w := do(s, p.method, p.path, "tok-b", ""); w.Code != http.StatusNotFound {
			t.Errorf("%s %s as other user = %d, want 404", p.method, p.path, w.Code)
		}
	}
	if sb, _ := e.store.GetSandbox(sbA.ID); sb == nil {
		t.Fatal("other user destroyed the sandbox")
	}
	if w := do(s, "GET", "/api/sandbox/"+sbA.ID+"/artifacts", "tok-a", ""); w.Code != http.StatusOK {
		t.Fatalf("owner artifact list = %d", w.Code)
	}
}

func TestOwnershipArtifactsNotReadableByOtherUser(t *testing.T) {
	s, e, users := newAuthServer(t)
	exA := ownedExec(t, e, users["a"], StateCompleted)
	dir := filepath.Join(e.dataDir, "artifacts", exA.ID)
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "report.txt"), []byte("secret"), 0o644)

	if w := do(s, "GET", "/api/executions/"+exA.ID+"/files/report.txt", "tok-a", ""); w.Code != http.StatusOK || w.Body.String() != "secret" {
		t.Fatalf("owner download = %d %q", w.Code, w.Body.String())
	}
	if w := do(s, "GET", "/api/executions/"+exA.ID+"/files/report.txt", "tok-b", ""); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "secret") {
		t.Fatalf("other user download = %d %q", w.Code, w.Body.String())
	}
}

func TestOwnershipPooledSandboxFollowsExecution(t *testing.T) {
	s, e, users := newAuthServer(t)
	ex := ownedExec(t, e, users["a"], StateExecuting)
	sb := e.newSandbox(t, ex, "10.0.0.9") // no sandbox owner, like a pool container
	linkSandbox(t, e, ex, sb)

	if w := do(s, "GET", "/api/sandbox/"+sb.ID+"/artifacts", "tok-a", ""); w.Code != http.StatusOK {
		t.Fatalf("user with an execution on the sandbox = %d, want 200", w.Code)
	}
	if w := do(s, "GET", "/api/sandbox/"+sb.ID+"/artifacts", "tok-b", ""); w.Code != http.StatusNotFound {
		t.Fatalf("unrelated user on ownerless sandbox = %d, want 404", w.Code)
	}
}

func TestOwnershipContainerDestroyIsAdminOnly(t *testing.T) {
	s, _, _ := newAuthServer(t)
	if w := do(s, "POST", "/api/sandboxes/container/sb-x/destroy", "tok-a", ""); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin container destroy = %d, want 403", w.Code)
	}
}

func TestOwnershipSandboxCreatedForExecutionOwner(t *testing.T) {
	e := newTestEnv(t)
	owner := newTestAccount(t, e.store, "frank", "tok-f", false)
	e.agent.messages = []SessionMessagesResponse{userMsg("x"), assistantReply("plain text")}
	ex := ownedExec(t, e, owner, StateQueued)

	e.o.provisionSem <- struct{}{}
	e.o.provisionAndExecute(context.Background(), ex)

	sbs, err := e.store.ListSandboxes(owner)
	if err != nil || len(sbs) != 1 {
		t.Fatalf("owner's sandboxes = %d, err %v; sandbox user_id was not set", len(sbs), err)
	}
	if other, _ := e.store.ListSandboxes(&User{ID: "someone-else"}); len(other) != 0 {
		t.Fatalf("another user sees %d sandboxes", len(other))
	}
}
