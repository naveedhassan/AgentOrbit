package internal

import (
	"strings"
	"testing"
)

func testManager() *Manager {
	return NewManager("af-sandbox:latest", "agentorbit_af-internal", "/tmp", "artifacts", "/t", "/st", "tpl",
		"http://orchestrator:8080/llm-proxy/openrouter", "https://openrouter.ai/api/v1", "http://orchestrator:8080")
}

func TestManagerArgsHaveNoRealAPIKey(t *testing.T) {
	const realKey = "sk-or-REAL-SECRET-KEY"
	t.Setenv("OPENROUTER_API_KEY", realKey)
	m := testManager()
	for _, suspended := range []bool{false, true} {
		args := m.containerRunArgs("sb-1", "sandbox-pw", "exec1", "explorer", nil, suspended)
		joined := strings.Join(args, "\x00")
		if strings.Contains(joined, realKey) {
			t.Fatalf("docker args contain the real API key: %v", args)
		}
		if strings.Contains(joined, "OPENROUTER_API_KEY=") {
			t.Fatalf("docker args set OPENROUTER_API_KEY: %v", args)
		}
		if !strings.Contains(joined, "LLM_PROXY_TOKEN="+LLMProxyToken("sandbox-pw")) {
			t.Fatalf("docker args missing the per-sandbox LLM token: %v", args)
		}
	}
}

func TestManagerArgsLimitsNetworkAndProxy(t *testing.T) {
	m := testManager()
	m.SetEgressProxy("http://orchestrator:3128")
	m.SetLimits(SandboxLimits{Memory: "1g", CPUs: "1.5", PidsLimit: 100})
	args := m.containerRunArgs("sb-1", "pw", "exec1", "explorer", nil, false)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--network agentorbit_af-internal",
		"--memory 1g", "--cpus 1.5", "--pids-limit 100",
		"HTTPS_PROXY=http://orchestrator:3128", "NO_PROXY=localhost,127.0.0.1,orchestrator",
		"LLM_PROXY_BASE_URL=http://orchestrator:8080/llm-proxy/openrouter",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("args missing %q:\n%s", want, joined)
		}
	}
	if args[len(args)-1] != "af-sandbox:latest" {
		t.Errorf("non-suspended run should end with the image, got %v", args[len(args)-2:])
	}
	susp := m.containerRunArgs("sb-1", "pw", "exec1", "explorer", nil, true)
	if got := strings.Join(susp[len(susp)-3:], " "); got != "af-sandbox:latest sleep infinity" {
		t.Errorf("suspended tail = %q", got)
	}
}

func TestManagerDefaultLimitsApplied(t *testing.T) {
	args := strings.Join(testManager().containerRunArgs("n", "pw", "e", "t", nil, false), " ")
	for _, want := range []string{"--memory 2g", "--cpus 2", "--pids-limit 512"} {
		if !strings.Contains(args, want) {
			t.Errorf("default args missing %q", want)
		}
	}
	if strings.Contains(args, "HTTP_PROXY=") {
		t.Error("no proxy env expected when egress proxy is unset")
	}
}

func TestLLMProxyTokenIsPerSandbox(t *testing.T) {
	if LLMProxyToken("a") == LLMProxyToken("b") {
		t.Fatal("tokens must differ per sandbox password")
	}
	if LLMProxyToken("a") != LLMProxyToken("a") {
		t.Fatal("token must be deterministic")
	}
	if strings.Contains(LLMProxyToken("a"), "a") && strings.Contains(LLMProxyToken("secretpw"), "secretpw") {
		t.Fatal("token must not embed the password")
	}
}
