package factory

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func mustRead(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	files, err := ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	return files
}

func mustParse(t *testing.T, files map[string][]byte) *Factory {
	t.Helper()
	f, probs := Parse(files)
	if len(probs) > 0 {
		for _, p := range probs {
			t.Errorf("unexpected problem: %s", p)
		}
		t.FailNow()
	}
	return f
}

func TestValidFixtures(t *testing.T) {
	dirs, _ := filepath.Glob("testdata/valid/*")
	if len(dirs) == 0 {
		t.Fatal("no valid fixtures")
	}
	for _, dir := range dirs {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			mustParse(t, mustRead(t, dir))
		})
	}
}

// TestInvalidFixtures has one fixture per rule; each must report a problem
// at the given path and line whose message contains the given text.
func TestInvalidFixtures(t *testing.T) {
	cases := []struct {
		dir, path string
		line      int
		contains  string
	}{
		{"missing-factory", "factory.yaml", 0, "factory.yaml is required"},
		{"bad-version", "factory.yaml", 1, `unsupported schemaVersion "v1alpha1"`},
		{"unknown-key", "factory.yaml", 4, `unknown key "alias"`},
		{"duplicate-key", "factory.yaml", 6, `duplicate key "model" (first defined on line 5)`},
		{"yaml-syntax", "factory.yaml", 3, "invalid YAML"},
		{"no-workers", "", 0, "at least one worker"},
		{"no-foreman", "", 0, "workerRole: foreman; none does"},
		{"bad-role", "workers/lead/worker.md", 2, `workerRole: "FOREMAN" is not allowed; use one of "foreman", "triage", "spec", "implement", "review", "verify", "custom"`},
		{"two-foremen", "workers/zed/worker.md", 3, "found 2 (lead, zed)"},
		{"missing-runner", "workers/coder/worker.md", 3, `runner "gpu" not found`},
		{"missing-default-runner", "factory.yaml", 6, `runner "standard" not found`},
		{"spawnable-with-blueprint", "workers/coder/worker.md", 2, "spawnableBy must not be declared"},
		{"spawnable-unknown", "workers/coder/worker.md", 4, `no worker named "ghost"`},
		{"stage-duplicate", "factory.yaml", 15, `stage name "b" is already used on line 13`},
		{"stage-reserved", "factory.yaml", 10, `invalid stage name "end"`},
		{"end-unreachable", "factory.yaml", 5, "end is not reachable from start"},
		{"start-to-end", "factory.yaml", 10, "start.to must target a stage in the same scope, not end"},
		{"unknown-edge", "factory.yaml", 14, `to targets "nowhere"`},
		{"root-not-foreman", "factory.yaml", 6, `blueprint.worker must be the foreman worker "lead"`},
		{"unknown-stage-worker", "factory.yaml", 9, `worker "ghost" not found`},
		{"foreman-nested", "factory.yaml", 13, "must not be staffed inside a nested scope"},
		{"prompt-file-missing", "factory.yaml", 9, `prompt file "stages/a.md" not found`},
		{"runner-mac", "runners/mac.yaml", 3, `platform.os "macos" is not supported`},
		{"runner-mac", "runners/mac.yaml", 4, "platform.mac is not supported"},
		{"runner-bootstrap", "runners/box.yaml", 6, "bootstrapCommands: command 1 is empty"},
		{"runner-bootstrap", "runners/box.yaml", 7, `unknown key "setup" (allowed in a runner: bootstrapCommands)`},
		{"runner-computer-use", "runners/gui.yaml", 4, "computerUse is not supported"},
		{"runner-no-image", "runners/bare.yaml", 1, "missing property 'platform'"},
		{"x-unknown-key", "workers/lead/worker.md", 5, `x-agentorbit: unknown key "idleTimeout"`},
		{"x-bad-values", "factory.yaml", 6, "autonomy must be low, medium or high"},
		{"x-bad-values", "factory.yaml", 7, "idleTimeoutMinutes must be between 0 and 240"},
		{"x-bad-values", "factory.yaml", 8, `invalid duration "soon"`},
		{"frontmatter-missing", "workers/coder/worker.md", 1, "must start with a --- line"},
		{"worker-extends", "workers/coder/worker.md", 2, "extends (shared workers) is not supported"},
		{"worker-schema", "workers/coder/worker.md", 2, "model and harness are mutually exclusive"},
		{"automation-unknown-worker", "automations/nightly/automation.md", 2, `worker "ghost" not found`},
		{"automation-stage-no-blueprint", "automations/nightly/automation.md", 2, "require a blueprint"},
		{"required-repo-unknown", "workers/coder/worker.md", 3, "acme/app is not declared"},
		{"connectors-list-in-factory", "factory.yaml", 6, "connectors in factory.yaml must be a map"},
		{"connectors-map-in-worker", "workers/lead/worker.md", 4, "connectors in a worker must be a list"},
		{"connectors-unknown-in-worker", "workers/lead/worker.md", 6, `"sentry" is not one of the factory's connectors (it lists github)`},
		{"connectors-bad-value", "factory.yaml", 8, `connectors.sentry must be required or optional, not "mandatory"`},
		{"mcp-stdio", "factory.yaml", 7, "mcpServers.files runs a local command (stdio)"},
	}
	covered := map[string]bool{}
	for _, tc := range cases {
		covered[tc.dir] = true
		t.Run(tc.dir, func(t *testing.T) {
			_, probs := Parse(mustRead(t, filepath.Join("testdata/invalid", tc.dir)))
			if len(probs) == 0 {
				t.Fatal("expected problems, got none")
			}
			for _, p := range probs {
				if p.Path == tc.path && p.Line == tc.line && strings.Contains(p.Message, tc.contains) {
					return
				}
			}
			t.Errorf("no problem %s:%d containing %q; got:", tc.path, tc.line, tc.contains)
			for _, p := range probs {
				t.Errorf("  %s", p)
			}
		})
	}
	// Every invalid fixture must be covered by the table.
	dirs, _ := filepath.Glob("testdata/invalid/*")
	for _, d := range dirs {
		if !covered[filepath.Base(d)] {
			t.Errorf("fixture %s has no test case", d)
		}
	}
}

func TestBuiltinFactories(t *testing.T) {
	root := filepath.Join("..", "..", "factories")
	dirs, _ := filepath.Glob(filepath.Join(root, "*", "factory.yaml"))
	for i := range dirs {
		dirs[i] = filepath.Dir(dirs[i])
	}
	if len(dirs) != 6 {
		t.Fatalf("want 6 built-in factories, found %d", len(dirs))
	}
	leadPrompt, _ := os.ReadFile("../../templates/lead/AGENTS.md")
	workerPrompt, _ := os.ReadFile("../../templates/worker/AGENTS.md")
	var oc struct{ Model string }
	b, _ := os.ReadFile("../../templates/worker/opencode.json")
	if err := json.Unmarshal(b, &oc); err != nil || oc.Model == "" {
		t.Fatalf("read worker opencode.json: %v", err)
	}
	for _, dir := range dirs {
		id := filepath.Base(dir)
		t.Run(id, func(t *testing.T) {
			f := mustParse(t, mustRead(t, dir))
			fm := f.Foreman()
			if fm == nil || fm.Name != "lead" {
				t.Fatalf("foreman = %+v, want lead", fm)
			}
			if fm.Prompt != string(leadPrompt) {
				t.Error("lead prompt differs from templates/lead/AGENTS.md")
			}
			w := f.Workers["worker"]
			if w == nil || w.Prompt != string(workerPrompt) {
				t.Error("worker prompt differs from templates/worker/AGENTS.md")
			}
			for _, wk := range f.Workers {
				if wk.Effective.Model() != oc.Model {
					t.Errorf("%s model = %q, want %q", wk.Name, wk.Effective.Model(), oc.Model)
				}
			}
			// x-agentorbit carries the starter's settings and wizard text
			// (internal/starters is removed in Phase 2; skip once it is gone).
			sb, err := os.ReadFile(filepath.Join("..", "starters", id+".json"))
			if err != nil {
				return
			}
			var st struct {
				Title      string         `json:"title"`
				GoalPrompt string         `json:"goal_prompt"`
				GoalHints  []string       `json:"goal_hints"`
				Settings   map[string]any `json:"settings"`
			}
			if err := json.Unmarshal(sb, &st); err != nil {
				t.Fatal(err)
			}
			x := f.XAgentOrbit
			if f.Name != st.Title || x.GoalPrompt != st.GoalPrompt || !reflect.DeepEqual(x.GoalHints, st.GoalHints) {
				t.Errorf("name/goal text differ from starter: %q %q %v", f.Name, x.GoalPrompt, x.GoalHints)
			}
			if x.Autonomy != st.Settings["autonomy"] {
				t.Errorf("autonomy = %q, want %v", x.Autonomy, st.Settings["autonomy"])
			}
			if x.WorkerCap == nil || float64(*x.WorkerCap) != st.Settings["worker_cap"] {
				t.Errorf("workerCap = %v, want %v", x.WorkerCap, st.Settings["worker_cap"])
			}
			if v, ok := st.Settings["max_open_prs"]; ok {
				if x.MaxOpenPRs == nil || float64(*x.MaxOpenPRs) != v {
					t.Errorf("maxOpenPRs = %v, want %v", x.MaxOpenPRs, v)
				}
			} else if x.MaxOpenPRs != nil {
				t.Errorf("maxOpenPRs set but starter has none")
			}
		})
	}
}

func TestInheritance(t *testing.T) {
	f := mustParse(t, mustRead(t, "testdata/valid/full"))
	defaultHarness := Harness{Type: "opencode", Model: "m-default", ReasoningLevel: "high", Auth: &HarnessAuth{Source: "environment"}}
	factoryHook := HookSource{Format: "cursor", Path: "/etc/hooks"}
	defaultHook := HookSource{Format: "cursor", Path: "/opt/hooks"}
	docs := map[string]MCPServer{"docs": {URL: "https://docs.example.com/mcp"}}
	intp := func(i int) *int { return &i }

	lead := f.Workers["lead"].Effective
	if !reflect.DeepEqual(lead.Harness, defaultHarness) || lead.Runner != "standard" {
		t.Errorf("lead (all omitted) should inherit workerDefaults: %+v", lead)
	}
	if !reflect.DeepEqual(lead.Secrets, []string{"GH_TOKEN"}) || !reflect.DeepEqual(lead.MCPServers, docs) {
		t.Errorf("lead secrets/mcp = %v %v", lead.Secrets, lead.MCPServers)
	}
	if !reflect.DeepEqual(lead.Hooks, []HookSource{defaultHook, factoryHook}) {
		t.Errorf("lead hooks = %+v, want default then factory", lead.Hooks)
	}
	if lead.NetworkPolicy != nil {
		t.Errorf("lead networkPolicy = %+v, want nil (inherit, none)", lead.NetworkPolicy)
	}

	coder := f.Workers["coder"].Effective
	if !reflect.DeepEqual(coder.Harness, Harness{Model: "m-coder"}) {
		t.Errorf("coder model override should replace the harness: %+v", coder.Harness)
	}
	if coder.Runner != "big" {
		t.Errorf("coder runner = %q", coder.Runner)
	}
	if coder.Secrets == nil || len(coder.Secrets) != 0 {
		t.Errorf("coder secrets: [] must clear, got %#v", coder.Secrets)
	}
	if !reflect.DeepEqual(coder.MCPServers, docs) {
		t.Errorf("coder mcpServers should inherit, got %v", coder.MCPServers)
	}
	if !reflect.DeepEqual(coder.RequiredRepos, []RepoRef{{Owner: "acme", Name: "app"}}) {
		t.Errorf("coder requiredRepos = %v", coder.RequiredRepos)
	}
	x := coder.XAgentOrbit
	if *x.IdleTimeoutMinutes != 30 || x.CeilingTimeout.Duration != 6*time.Hour ||
		x.ActivityTimeout.Duration != 20*time.Minute || !reflect.DeepEqual(x.WorkerCap, intp(4)) || x.Autonomy != "medium" {
		t.Errorf("coder x-agentorbit should overlay the factory's: %+v", x)
	}
	if *f.Workers["lead"].Effective.XAgentOrbit.IdleTimeoutMinutes != 10 {
		t.Error("lead idleTimeoutMinutes should come from factory.yaml")
	}

	rev := f.Workers["reviewer"].Effective
	if !reflect.DeepEqual(rev.Harness, defaultHarness) || rev.Runner != "standard" {
		t.Errorf("reviewer: null model/runner must inherit: %+v", rev)
	}
	if !reflect.DeepEqual(rev.Hooks, []HookSource{factoryHook}) {
		t.Errorf("reviewer: hooks [] clears worker hooks but keeps factory hooks: %+v", rev.Hooks)
	}
	if rev.NetworkPolicy == nil || len(rev.NetworkPolicy.AllowedHosts) != 0 {
		t.Errorf("reviewer: networkPolicy {} must be a non-nil deny-all policy: %+v", rev.NetworkPolicy)
	}

	help := f.Workers["helper"].Effective
	if !reflect.DeepEqual(help.Harness, Harness{Type: "opencode", Model: "m-default"}) {
		t.Errorf("helper: null reasoningLevel/auth must clear: %+v", help.Harness)
	}
	if help.MCPServers == nil || len(help.MCPServers) != 0 {
		t.Errorf("helper: mcpServers {} must clear: %#v", help.MCPServers)
	}

	a := f.Automations["nightly"].Effective
	if a.Runner != "big" || a.Harness.Model != "m-coder" {
		t.Errorf("automation should inherit its worker: %+v", a)
	}
	if len(a.RequiredRepos) != 2 {
		t.Errorf("automation requiredRepos are additive: %v", a.RequiredRepos)
	}
}

func TestBlueprintDecode(t *testing.T) {
	f := mustParse(t, mustRead(t, "testdata/valid/full"))
	b := f.Blueprint
	if b == nil || b.Worker != "lead" || len(b.Start) != 1 || b.Start[0].Stage != "triage" {
		t.Fatalf("blueprint = %+v", b)
	}
	if got := stageList(b.Stages); got != "triage, work" {
		t.Errorf("root stages = %s", got)
	}
	tri := b.Stages[0]
	if len(tri.To) != 2 || tri.To[0] != (Edge{Stage: "work", When: "the request is actionable", Line: tri.To[0].Line}) {
		t.Errorf("triage edges = %+v", tri.To)
	}
	work := b.Stages[1]
	if work.Worker != "coder" || stageList(work.Stages) != "implement, review" {
		t.Errorf("work scope = %+v", work)
	}
	if work.Stages[0].PromptFile != "stages/implement.md" {
		t.Errorf("implement prompt file = %q", work.Stages[0].PromptFile)
	}
	rev := work.Stages[1]
	if len(rev.Gates) != 1 || rev.Gates[0].Name != "approve" || rev.Gates[0].Outputs != "approved or rejected" {
		t.Errorf("review gates = %+v", rev.Gates)
	}
	if f.Extensions["x-other"] == nil {
		t.Error("other x- keys must be kept")
	}
}

func TestDuplicateKeyInFrontmatter(t *testing.T) {
	files := mustRead(t, "testdata/valid/minimal")
	files["workers/lead/worker.md"] = []byte("---\nworkerRole: foreman\nworkerRole: custom\n---\nbody\n")
	_, probs := Parse(files)
	if len(probs) != 1 || probs[0].Line != 3 || !strings.Contains(probs[0].Message, `duplicate key "workerRole" (first defined on line 2)`) {
		t.Errorf("got %v", probs)
	}
}

func TestCRLFAndEmptyFrontmatter(t *testing.T) {
	files := mustRead(t, "testdata/valid/minimal")
	files["factory.yaml"] = bytes.ReplaceAll(files["factory.yaml"], []byte("\n"), []byte("\r\n"))
	files["workers/lead/worker.md"] = []byte("---\r\nworkerRole: foreman\r\n---\r\nline1\r\nline2\r\n")
	files["workers/empty/worker.md"] = []byte("---\n---\nprompt\n")
	f := mustParse(t, files)
	if f.Workers["lead"].Prompt != "line1\nline2\n" {
		t.Errorf("prompt = %q", f.Workers["lead"].Prompt)
	}
	if w := f.Workers["empty"]; w.Role != RoleCustom || w.Prompt != "prompt\n" {
		t.Errorf("empty frontmatter worker = %+v", w)
	}
}

func TestInvalidPath(t *testing.T) {
	files := mustRead(t, "testdata/valid/minimal")
	files["../escape.yaml"] = []byte("x")
	_, probs := Parse(files)
	if len(probs) != 1 || !strings.Contains(probs[0].Message, "invalid path") {
		t.Errorf("got %v", probs)
	}
}

func TestReadZipStripsTopDir(t *testing.T) {
	files := mustRead(t, "testdata/valid/minimal")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, b := range files {
		w, _ := zw.Create("minimal/" + name)
		_, _ = w.Write(b)
	}
	w, _ := zw.Create("__MACOSX/._factory.yaml")
	_, _ = w.Write([]byte("junk"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := ReadZip(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, files) {
		t.Errorf("zip files = %v, want %v", keys(got), keys(files))
	}
	mustParse(t, got)
}

func keys(m map[string][]byte) []string { return sortedKeys(m) }

func TestConnectorsDecode(t *testing.T) {
	f := mustParse(t, mustRead(t, "testdata/valid/connectors"))
	want := []Need{{Name: "github", Required: true}, {Name: "sentry"}}
	if s := f.XAgentOrbit.Connectors; s == nil || s.List || !reflect.DeepEqual(s.Needs, want) {
		t.Errorf("factory connectors = %+v, want %v sorted by name", s, want)
	}
	if s := f.Workers["coder"].XAgentOrbit.Connectors; s == nil || !s.List || !reflect.DeepEqual(s.Names, []string{"github"}) {
		t.Errorf("coder connectors = %+v", s)
	}
	if s := f.Workers["helper"].XAgentOrbit.Connectors; s == nil || !s.List || s.Names == nil || len(s.Names) != 0 {
		t.Errorf("helper connectors: [] must decode as an empty list, got %+v", s)
	}
	if s := f.Workers["lead"].XAgentOrbit.Connectors; s != nil {
		t.Errorf("lead connectors: absent must stay nil (inherit), got %+v", s)
	}
	// The worker's list doesn't overlay the factory's map.
	if s := f.Workers["coder"].Effective.XAgentOrbit.Connectors; s == nil || s.List {
		t.Errorf("coder effective connectors = %+v, want the factory's map", s)
	}
	// Legacy remote mcpServers names count as optional connectors.
	needs := f.ConnectorNeeds()
	if !reflect.DeepEqual(needs, []Need{{Name: "docs"}, {Name: "github", Required: true}, {Name: "sentry"}}) {
		t.Errorf("needs = %v", needs)
	}
	if w := f.LegacyMCPWarnings(); len(w) != 1 || !strings.Contains(w[0], "mcpServers.docs: its url and headers are ignored") {
		t.Errorf("legacy warnings = %v", w)
	}
	b, _ := json.Marshal(f.XAgentOrbit)
	if !strings.Contains(string(b), `"connectors":{"github":"required","sentry":"optional"}`) {
		t.Errorf("factory x-agentorbit json = %s", b)
	}
	b, _ = json.Marshal(f.Workers["helper"].XAgentOrbit)
	if !strings.Contains(string(b), `"connectors":[]`) {
		t.Errorf("helper x-agentorbit json = %s", b)
	}
}

func TestConnectorsProblems(t *testing.T) {
	base := mustRead(t, "testdata/valid/minimal")
	cases := map[string]struct {
		factoryX, worker, want string
	}{
		"orchestrator listed":  {"connectors: {orchestrator: required}", "", `"orchestrator" is built in`},
		"bad name":             {"connectors: {\"bad name\": optional}", "", `"bad name" is not a valid server name`},
		"value is a map":       {"connectors: {github: {required: true}}", "", "must be required or optional, not a map"},
		"scalar":               {"connectors: github", "", "must be a map of server name to required or optional"},
		"listed twice":         {"connectors: {github: required}", "connectors: [github, github]", `"github" is listed twice`},
		"worker without needs": {"", "connectors: [github]", `"github" is not one of the factory's connectors (it lists none)`},
		"stdio in worker":      {"", "", "mcpServers.local runs a local command"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			files := map[string][]byte{}
			for k, v := range base {
				files[k] = v
			}
			if tc.factoryX != "" {
				files["factory.yaml"] = append(append([]byte{}, base["factory.yaml"]...), []byte("x-agentorbit:\n  "+tc.factoryX+"\n")...)
			}
			front := "workerRole: foreman\n"
			if tc.worker != "" {
				front += "x-agentorbit:\n  " + tc.worker + "\n"
			}
			if name == "stdio in worker" {
				front += "mcpServers:\n  local: {command: uvx}\n"
			}
			files["workers/lead/worker.md"] = []byte("---\n" + front + "---\nLead.\n")
			_, probs := Parse(files)
			for _, p := range probs {
				if strings.Contains(p.Message, tc.want) {
					return
				}
			}
			t.Errorf("no problem containing %q; got %v", tc.want, probs)
		})
	}
}
