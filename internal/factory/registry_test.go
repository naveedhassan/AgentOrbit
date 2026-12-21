package factory

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

func TestCompileAndMaterialize(t *testing.T) {
	files := mustRead(t, "testdata/valid/full")
	files["skills/conventions/extra.txt"] = []byte("factory-wide")
	files["workers/coder/skills/conventions/SKILL.md"] = []byte("# worker conventions")
	files["workers/coder/skills/testing/SKILL.md"] = []byte("# testing")
	v := &Version{ID: "3f9a12cd-0000-0000-0000-000000000000", N: 1, Files: files, Status: StatusPublished}
	dir := t.TempDir()
	c, err := Compile(v, dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.Foreman != "lead" || len(c.Workers) != 4 {
		t.Fatalf("compiled = %+v", c)
	}
	coder := c.Workers["coder"]
	if coder.TemplateID != "fv-3f9a12cd-coder" || coder.Model != "m-coder" || coder.CeilingTimeout != "6h0m0s" ||
		coder.ActivityTimeout != "20m0s" || !coder.Spawnable || coder.Foreman {
		t.Errorf("coder = %+v", coder)
	}
	if !reflect.DeepEqual(coder.EgressAllow, []string{"registry.npmjs.org"}) {
		t.Errorf("coder egress = %v", coder.EgressAllow)
	}
	if !reflect.DeepEqual(coder.Connectors, []string{"docs"}) {
		t.Errorf("coder connectors = %v", coder.Connectors)
	}
	if h := c.Workers["helper"]; len(h.Connectors) != 0 { // clears mcpServers
		t.Errorf("helper connectors = %v", h.Connectors)
	}
	if c.Workers["lead"].Spawnable {
		t.Error("the foreman is not spawnable")
	}
	if c.DefaultWorker() != "coder" {
		t.Errorf("default worker = %q", c.DefaultWorker())
	}

	if err := Materialize(c); err != nil {
		t.Fatal(err)
	}
	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(dir, rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := read("fv-3f9a12cd-coder/AGENTS.md"); got != "You write code.\n" {
		t.Errorf("AGENTS.md = %q", got)
	}
	var oc struct {
		Model        string
		Instructions []string
		Skills       struct{ Paths []string }
		MCP          map[string]map[string]any `json:"mcp"`
	}
	if err := json.Unmarshal([]byte(read("fv-3f9a12cd-coder/opencode.json")), &oc); err != nil {
		t.Fatal(err)
	}
	if oc.Model != "m-coder" || oc.Instructions[0] != "/home/agent/.templates/fv-3f9a12cd-coder/AGENTS.md" ||
		oc.Skills.Paths[0] != "/home/agent/.templates/fv-3f9a12cd-coder/skills" {
		t.Errorf("opencode.json = %+v", oc)
	}
	if oc.MCP["orchestrator"]["url"] != OrchestratorMCPURL || oc.MCP["docs"]["url"] != ConnectorProxyURL("docs") {
		t.Errorf("mcp = %v", oc.MCP)
	}
	// Worker skills win on a name clash; other factory skills are kept.
	if got := read("fv-3f9a12cd-coder/skills/conventions/SKILL.md"); got != "# worker conventions" {
		t.Errorf("conventions = %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "fv-3f9a12cd-coder/skills/conventions/extra.txt")); err == nil {
		t.Error("the factory-wide skill must be replaced as a whole")
	}
	if got := read("fv-3f9a12cd-lead/skills/conventions/extra.txt"); got != "factory-wide" {
		t.Errorf("lead conventions = %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "fv-3f9a12cd-lead/skills/testing")); err == nil {
		t.Error("worker-scoped skills must not reach other workers")
	}
	// mcpServers urls never reach opencode.json: the proxy decides.
	if s := read("fv-3f9a12cd-coder/opencode.json"); strings.Contains(s, "docs.example.com") {
		t.Errorf("coder opencode.json = %s", s)
	}
	// The helper clears mcpServers: only the orchestrator remains.
	if s := read("fv-3f9a12cd-helper/opencode.json"); strings.Contains(s, "docs") {
		t.Errorf("helper opencode.json = %s", s)
	}
}

func TestCompileSpawnableBy(t *testing.T) {
	files := mustRead(t, "testdata/valid/minimal")
	files["workers/a/worker.md"] = []byte("---\n---\nA.\n")
	files["workers/b/worker.md"] = []byte("---\nspawnableBy: []\n---\nB.\n")
	files["workers/c/worker.md"] = []byte("---\nspawnableBy: [a]\n---\nC.\n")
	files["workers/d/worker.md"] = []byte("---\nspawnableBy: [lead]\n---\nD.\n")
	c, err := Compile(&Version{ID: "abcdef12", Files: files, Status: StatusPublished}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range c.SpawnableWorkers() {
		got = append(got, w.Worker)
	}
	if !reflect.DeepEqual(got, []string{"a", "d"}) {
		t.Errorf("spawnable = %v", got)
	}
}

func TestRegistrySeedEnsureInstall(t *testing.T) {
	s := newTestStore(t)
	var installed []string
	reg := NewRegistry(s, t.TempDir(), func(cw *CompiledWorker) error {
		installed = append(installed, cw.TemplateID)
		return nil
	})
	min := mustRead(t, "testdata/valid/minimal")
	fsys := fstest.MapFS{"README": {Data: []byte("not a factory dir")}}
	for p, b := range min {
		fsys["one/"+p] = &fstest.MapFile{Data: b}
	}
	if err := reg.Seed(fsys); err != nil {
		t.Fatal(err)
	}
	c, err := reg.Published("one")
	if err != nil {
		t.Fatal(err)
	}
	want := TemplateIDFor(c.Version, "lead")
	if !reflect.DeepEqual(installed, []string{want}) {
		t.Errorf("installed = %v, want [%s]", installed, want)
	}
	if _, err := os.Stat(filepath.Join(reg.Dir(), want, "opencode.json")); err != nil {
		t.Errorf("not materialized: %v", err)
	}
	// Cached: a second Ensure installs nothing new.
	if _, err := reg.Ensure(c.Version.ID); err != nil || len(installed) != 1 {
		t.Errorf("ensure again = %v, installed %v", err, installed)
	}
	reg.LoadAll([]string{"missing-version"}) // logged, not fatal
	if _, err := reg.Ensure("missing-version"); err == nil {
		t.Error("unknown version must fail")
	}
}
