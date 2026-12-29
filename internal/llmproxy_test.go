package internal

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func newLLMProxyEnv(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var auths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"usage":{"prompt_tokens":3,"completion_tokens":4}}`))
	}))
	t.Cleanup(upstream.Close)

	store := newTestStore(t)
	reg := NewTemplateRegistry()
	reg.templates["t1"] = &AgentTemplate{ID: "t1"}
	if err := store.CreateSandbox(&Sandbox{
		ID: "sb1", Subdomain: "sb1", ContainerIP: "127.0.0.1", TemplateID: "t1",
		Password: "sandbox-pw", Status: "running", LastActive: now(), CreatedAt: now(),
	}); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{OpenRouterAPIKey: "sk-real-key", LLMProviderBaseURL: upstream.URL + "/api/v1"}
	srv := httptest.NewServer(NewLLMProxy(store, reg, cfg))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), auths...)
	}
}

func llmRequest(t *testing.T, base, auth string) int {
	t.Helper()
	req, _ := http.NewRequest("POST", base+"/llm-proxy/openrouter/chat/completions", nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestLLMProxyRejectsUnknownToken(t *testing.T) {
	srv, upstreamAuths := newLLMProxyEnv(t)
	for _, auth := range []string{"", "Bearer sk-placeholder", "Bearer sbx-deadbeef", "Bearer " + LLMProxyToken("other-pw")} {
		if code := llmRequest(t, srv.URL, auth); code != http.StatusUnauthorized {
			t.Errorf("auth %q: status = %d, want 401", auth, code)
		}
	}
	if n := len(upstreamAuths()); n != 0 {
		t.Fatalf("upstream was called %d times for rejected requests", n)
	}
}

func TestLLMProxyAcceptsSandboxTokenAndSwapsInRealKey(t *testing.T) {
	srv, upstreamAuths := newLLMProxyEnv(t)
	if code := llmRequest(t, srv.URL, "Bearer "+LLMProxyToken("sandbox-pw")); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	got := upstreamAuths()
	if len(got) != 1 || got[0] != "Bearer sk-real-key" {
		t.Fatalf("upstream Authorization = %v, want the real key", got)
	}
}
