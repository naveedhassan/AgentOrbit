package internal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Conformance: the orchestrator, pool and server are built with nothing but a
// ContainerRuntime. If a call site reached for the concrete *Manager (or
// docker itself) this would not compile or would run docker in the test.
func TestCallSitesCompileAgainstInterfaceOnly(t *testing.T) {
	var rt ContainerRuntime = newFakeRuntime()
	e := newTestEnv(t)

	pool := NewPoolManager(e.store, rt, e.tmpls, e.cfg)
	o := NewOrchestrator(e.store, rt, nil, e.tmpls, e.cfg, e.broker, pool, map[string]DeliveryAdapter{}, nil)
	s := NewServer(e.cfg, e.store, o, e.tmpls, rt, e.broker, nil, nil, nil, pool, nil, nil)
	if s.manager != rt || o.manager != rt || pool.manager != rt {
		t.Fatal("components do not hold the injected runtime")
	}

	// A nil runtime on the server falls back to the orchestrator's.
	if s2 := NewServer(e.cfg, e.store, o, e.tmpls, nil, e.broker, nil, nil, nil, nil, nil, nil); s2.manager != rt {
		t.Fatal("server did not inherit the orchestrator runtime")
	}
}

func TestAgentAddrComesFromRuntime(t *testing.T) {
	rt := newFakeRuntime()
	if got := agentAddr(rt, "sb-1"); got != "sb-1:4096" {
		t.Fatalf("addr = %q", got)
	}
	if got := agentAddr(&Manager{}, "sb-1"); got != "sb-1:4096" {
		t.Fatalf("docker addr = %q", got)
	}
}

func TestSessionPersistUsesRuntimeExecAndCopy(t *testing.T) {
	rt := newFakeRuntime()
	root := t.TempDir()
	ex := &Execution{ID: "abcdefgh-1"}
	if err := preserveSession(context.Background(), rt, ex, "sb-1", root); err != nil {
		t.Fatal(err)
	}
	if ex.SessionPath != sessionBackupPath(root, ex.ID) {
		t.Fatalf("session path %q", ex.SessionPath)
	}
	if err := restoreSession(context.Background(), rt, ex, "sb-2", root); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(rt.execs, "\n") + "\n" + strings.Join(rt.copies, "\n")
	for _, want := range []string{"sb-1:sqlite3", "out:sb-1:", "in:sb-2:", "sb-2:chown -R agent:agent"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
}

func TestRewriteMCPURLsUsesRuntimeExec(t *testing.T) {
	e := newTestEnv(t)
	dir := t.TempDir()
	cfg := `{"mcp":{"gh":{"type":"remote","url":"http://x/sse"}}}`
	if err := os.WriteFile(filepath.Join(dir, "opencode.json"), []byte(cfg), 0644); err != nil {
		t.Fatal(err)
	}
	e.tmpls.templates["mcp-t"] = &AgentTemplate{ID: "mcp-t", Path: dir}
	if err := e.o.rewriteMCPURLs("sb-9", "mcp-t"); err != nil {
		t.Fatal(err)
	}
	if got := e.rt.execStdin["sb-9"]; !strings.Contains(got, "/mcp-proxy/gh/sse") {
		t.Fatalf("stdin not piped through runtime Exec: %q", got)
	}
}

// Proxy identity goes through ContainerRuntime.Identify, not a source-IP lookup.
func TestProxyIdentityUsesRuntimeIdentify(t *testing.T) {
	s := newTestStore(t)
	now := time.Now().UTC()
	// The row's container_ip deliberately differs from the remote address, so
	// only the runtime can resolve it.
	sb := &Sandbox{ID: "sbx-1", Subdomain: "x", ContainerID: "sb-x", ContainerIP: "172.25.0.99", TemplateID: "worker", Password: "p", Status: "running", LastActive: now, CreatedAt: now}
	if err := s.CreateSandbox(sb); err != nil {
		t.Fatal(err)
	}
	rt := newFakeRuntime()
	rt.identities = map[string]SandboxRef{"10.1.2.3": {ID: "sbx-1", ContainerID: "sb-x", TemplateID: "worker"}}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.1.2.3:5555"

	// Unwired: falls back to the container_ip lookup, which does not match.
	if got, _, _ := s.proxySandbox(req); got != nil {
		t.Fatalf("unwired store resolved %+v", got)
	}

	s.SetIdentifier(rt.Identify)
	got, status, _ := s.proxySandbox(req)
	if got == nil || got.ID != "sbx-1" || status != 0 {
		t.Fatalf("got %+v status %d", got, status)
	}
	if len(rt.identified) == 0 || rt.identified[0] != "10.1.2.3:5555" {
		t.Fatalf("runtime Identify not called: %v", rt.identified)
	}

	req.RemoteAddr = "10.9.9.9:1"
	if got, status, _ := s.proxySandbox(req); got != nil || status != http.StatusUnauthorized {
		t.Fatalf("unknown addr: %+v %d", got, status)
	}

	// The egress proxy and the PR page guard share the same lookup.
	if sb2, err := s.IdentifySandbox("10.1.2.3:1"); err != nil || sb2 == nil {
		t.Fatalf("IdentifySandbox: %v %v", sb2, err)
	}
}

func TestLocalDockerIdentifyUsesSourceIP(t *testing.T) {
	m := &Manager{}
	if _, ok := m.Identify("172.25.0.6:1", ""); ok {
		t.Fatal("identified without a lookup")
	}
	m.SetSandboxLookup(func(ip string) (*Sandbox, error) {
		if ip == "172.25.0.6" {
			return &Sandbox{ID: "s1", ContainerID: "sb-1", TemplateID: "t"}, nil
		}
		return nil, nil
	})
	ref, ok := m.Identify("172.25.0.6:4000", "")
	if !ok || ref.ID != "s1" || ref.ContainerID != "sb-1" {
		t.Fatalf("ref %+v ok %v", ref, ok)
	}
	if _, ok := m.Identify("172.25.0.7:4000", ""); ok {
		t.Fatal("unknown IP identified")
	}
}
