package factory

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCompileRunnerIntoSandboxSpec(t *testing.T) {
	files := mustRead(t, "testdata/valid/full")
	files["runners/big.yaml"] = []byte(`instanceShape: {vcpus: 8, memoryGb: 16}
setupCommands:
  - apt-get update
  - "  "
  - pip install -r requirements.txt
platform:
  os: linux
  linux: {dockerImage: "ghcr.io/acme/py:3.12-bookworm", registryCredentialSecretName: GHCR}
x-agentorbit:
  bootstrapCommands: ["apt-get update && apt-get install -y git"]
`)
	c, err := Compile(&Version{ID: "3f9a12cd", Files: files, Status: StatusPublished}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	want := &CompiledRunner{Name: "big", Image: "ghcr.io/acme/py:3.12-bookworm", RegistrySecret: "GHCR",
		VCPUs: 8, MemoryGb: 16, SetupCommands: []string{"apt-get update", "pip install -r requirements.txt"},
		BootstrapCommands: []string{"apt-get update && apt-get install -y git"}}
	if got := c.Workers["coder"].Runner; !reflect.DeepEqual(got, want) {
		t.Errorf("coder runner = %+v", got)
	}
	// Inherited from workerDefaults.
	if got := c.Workers["helper"]; got == nil || got.Runner == nil || got.Runner.Name != "standard" || got.Runner.Image != "af-sandbox:latest" {
		t.Errorf("helper runner = %+v", got)
	}
	// runner: null inherits (OFS §4).
	if got := c.Workers["reviewer"].Runner; got == nil || got.Name != "standard" {
		t.Errorf("reviewer runner = %+v", got)
	}
	// No runner anywhere: the default sandbox.
	min, err := Compile(&Version{ID: "abcdef12", Files: mustRead(t, "testdata/valid/minimal"), Status: StatusPublished}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, w := range min.Workers {
		if w.Runner != nil {
			t.Errorf("%s runner = %+v", name, w.Runner)
		}
	}
}

func TestCompileTimersInheritFromFactory(t *testing.T) {
	c, err := Compile(&Version{ID: "3f9a12cd", Files: mustRead(t, "testdata/valid/full"), Status: StatusPublished}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// coder overrides idleTimeoutMinutes and ceilingTimeout, inherits activityTimeout.
	if w := c.Workers["coder"]; w.IdleTimeoutMinutes != 30 || w.CeilingTimeout != "6h0m0s" || w.ActivityTimeout != "20m0s" {
		t.Errorf("coder timers = idle %d, activity %q, ceiling %q", w.IdleTimeoutMinutes, w.ActivityTimeout, w.CeilingTimeout)
	}
	// helper inherits all three from factory.yaml.
	if w := c.Workers["helper"]; w.IdleTimeoutMinutes != 10 || w.CeilingTimeout != "2h0m0s" || w.ActivityTimeout != "20m0s" {
		t.Errorf("helper timers = idle %d, activity %q, ceiling %q", w.IdleTimeoutMinutes, w.ActivityTimeout, w.CeilingTimeout)
	}
	// Nothing set anywhere: the default idle timeout, role-default timeouts.
	min, err := Compile(&Version{ID: "abcdef12", Files: mustRead(t, "testdata/valid/minimal"), Status: StatusPublished}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, w := range min.Workers {
		if w.IdleTimeoutMinutes != DefaultIdleTimeoutMinutes || w.ActivityTimeout != "" || w.CeilingTimeout != "" {
			t.Errorf("%s timers = idle %d, activity %q, ceiling %q", name, w.IdleTimeoutMinutes, w.ActivityTimeout, w.CeilingTimeout)
		}
	}
}

func TestPlatformModelNamesUseTheDefaultModel(t *testing.T) {
	for in, want := range map[string]string{
		"auto": "", "auto-genius": "", "auto-efficient": "",
		"": "", "openrouter/auto": "openrouter/auto", "m-coder": "m-coder", "autopilot": "autopilot",
	} {
		if got := platformModel(in); got != want {
			t.Errorf("platformModel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMaterializeRewritesTemplatesFromAnOlderFormat(t *testing.T) {
	files := mustRead(t, "testdata/valid/minimal")
	c, err := Compile(&Version{ID: "abcdef12", Files: files, Status: StatusPublished}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cw := c.Workers[c.Foreman]
	oc := filepath.Join(cw.Dir, "opencode.json")
	// A directory written by an older orchestrator: no format stamp.
	os.Remove(filepath.Join(cw.Dir, formatFile))
	os.WriteFile(oc, []byte(`{"model":"auto"}`), 0644)
	if err := Materialize(c); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(oc); strings.Contains(string(b), `"auto"`) {
		t.Errorf("stale template kept: %s", b)
	}
	// A current one is left alone.
	os.WriteFile(oc, []byte(`{"kept":true}`), 0644)
	if err := Materialize(c); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(oc); !strings.Contains(string(b), "kept") {
		t.Errorf("current template rewritten: %s", b)
	}
}

func TestCompileConnectors(t *testing.T) {
	c, err := Compile(&Version{ID: "c0ffee12", Files: mustRead(t, "testdata/valid/connectors"), Status: StatusPublished}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for worker, want := range map[string][]string{
		"lead":   {"github", "sentry"}, // absent: inherits all
		"coder":  {"github"},           // narrowed
		"helper": {},                   // []: none
		"reader": {"docs", "sentry"},   // a legacy remote entry counts; github is not on its list
	} {
		if got := c.Workers[worker].Connectors; !reflect.DeepEqual(got, want) {
			t.Errorf("%s connectors = %#v, want %#v", worker, got, want)
		}
	}
	if err := Materialize(c); err != nil {
		t.Fatal(err)
	}
	mcp := func(worker string) map[string]map[string]any {
		b, err := os.ReadFile(filepath.Join(c.Workers[worker].Dir, "opencode.json"))
		if err != nil {
			t.Fatal(err)
		}
		var oc struct {
			MCP map[string]map[string]any `json:"mcp"`
		}
		if err := json.Unmarshal(b, &oc); err != nil {
			t.Fatal(err)
		}
		return oc.MCP
	}
	if m := mcp("coder"); len(m) != 2 || m["github"]["url"] != "http://orchestrator:8080/mcp-proxy/github/sse" ||
		m["github"]["type"] != "remote" || m[BuiltinMCPServer]["url"] != OrchestratorMCPURL {
		t.Errorf("coder mcp = %v", m)
	}
	if m := mcp("helper"); len(m) != 1 || m[BuiltinMCPServer] == nil {
		t.Errorf("helper mcp = %v, want only the orchestrator", m)
	}
	// The legacy entry's url and headers are dropped: the proxy decides.
	if m := mcp("reader"); m["docs"]["url"] != ConnectorProxyURL("docs") || m["docs"]["headers"] != nil || m["github"] != nil {
		t.Errorf("reader mcp = %v", m)
	}
}

func TestMaterializeRewritesFormat2Templates(t *testing.T) {
	c, err := Compile(&Version{ID: "c0ffee12", Files: mustRead(t, "testdata/valid/connectors"), Status: StatusPublished}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cw := c.Workers["reader"]
	os.MkdirAll(cw.Dir, 0755)
	// What format 2 wrote: the factory's own url and headers.
	os.WriteFile(filepath.Join(cw.Dir, "opencode.json"), []byte(`{"mcp":{"docs":{"type":"remote","url":"https://docs.example.com/mcp"}}}`), 0644)
	os.WriteFile(filepath.Join(cw.Dir, formatFile), []byte("2\n"), 0644)
	if err := Materialize(c); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(cw.Dir, "opencode.json"))
	if strings.Contains(string(b), "docs.example.com") || !strings.Contains(string(b), ConnectorProxyURL("docs")) {
		t.Errorf("format 2 template not rewritten: %s", b)
	}
	if f, _ := os.ReadFile(filepath.Join(cw.Dir, formatFile)); strings.TrimSpace(string(f)) != "3" {
		t.Errorf("format = %q", f)
	}
}
