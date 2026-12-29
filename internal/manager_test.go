package internal

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

func TestManagerMountsPerExecutionWorkspace(t *testing.T) {
	m := testManager()
	m.SetWorkspaces("agentorbit_workspaces", func(execID string) WorkspaceSpec {
		if execID != "exec1" {
			return WorkspaceSpec{}
		}
		return WorkspaceSpec{RepoPath: "/git-proxy/ws1/o/r", Branch: "ws-ws1/TASK-1", Dir: "/workspace/r", TaskID: "TASK-1"}
	})
	for _, suspended := range []bool{false, true} { // sc- restores mount the same tree
		args := strings.Join(m.containerRunArgs("sb-1", "pw", "exec1", "worker", nil, suspended), " ")
		for _, want := range []string{
			"--mount type=volume,source=agentorbit_workspaces,target=/workspace,volume-subpath=exec1",
			"WORKSPACE_REPO_URL=http://orchestrator:8080/git-proxy/ws1/o/r",
			"WORKSPACE_BRANCH=ws-ws1/TASK-1", "WORKSPACE_DIR=/workspace/r", "WORKSPACE_TASK=TASK-1",
		} {
			if !strings.Contains(args, want) {
				t.Errorf("suspended=%v: args missing %q:\n%s", suspended, want, args)
			}
		}
	}
	// No repo (a lead, or a workstream without one): the mount, no clone.
	lead := strings.Join(m.containerRunArgs("sb-2", "pw", "exec2", "lead", nil, false), " ")
	if !strings.Contains(lead, "volume-subpath=exec2") || strings.Contains(lead, "WORKSPACE_REPO_URL") {
		t.Errorf("lead args:\n%s", lead)
	}
	// Pool containers have no execution and no workspace.
	if pool := strings.Join(m.containerRunArgs("sb-p", "pw", "", "t", nil, false), " "); strings.Contains(pool, "/workspace") {
		t.Errorf("pool args mount a workspace:\n%s", pool)
	}

	m.SetBindMounts(true)
	bind := strings.Join(m.containerRunArgs("sb-1", "pw", "exec1", "worker", nil, false), " ")
	if !strings.Contains(bind, "--mount type=bind,source=/tmp/workspaces/exec1,target=/workspace") {
		t.Errorf("bind args:\n%s", bind)
	}
}

// Successive workers of one task (blueprint stages, retries) mount the
// task's tree, so a stage finds the files the previous one left.
func TestManagerMountsTaskWorkspaceForTaskWorkers(t *testing.T) {
	m := testManager()
	key := TaskWorkspaceKey("ws1", "TASK-1")
	m.SetWorkspaces("agentorbit_workspaces", func(execID string) WorkspaceSpec {
		if execID == "lead" {
			return WorkspaceSpec{}
		}
		return WorkspaceSpec{Key: key, TaskID: "TASK-1"} // draft and review stage, no repo
	})
	for _, exec := range []string{"draft", "review"} {
		args := strings.Join(m.containerRunArgs("sb-"+exec, "pw", exec, "worker", nil, false), " ")
		if !strings.Contains(args, "target=/workspace,volume-subpath="+key) || strings.Contains(args, "target=/workspace,volume-subpath="+exec) {
			t.Errorf("%s args:\n%s", exec, args)
		}
	}
	if lead := strings.Join(m.containerRunArgs("sb-l", "pw", "lead", "lead", nil, false), " "); !strings.Contains(lead, "volume-subpath=lead") {
		t.Errorf("lead args:\n%s", lead)
	}
	m.SetBindMounts(true)
	if bind := strings.Join(m.containerRunArgs("sb-r", "pw", "review", "worker", nil, false), " "); !strings.Contains(bind, "source=/tmp/workspaces/"+key+",target=/workspace") {
		t.Errorf("bind args:\n%s", bind)
	}
}

func TestStartAgentRunsInTheWorkingTree(t *testing.T) {
	cmd := strings.Join(startAgentCmd, " ")
	if !strings.Contains(cmd, `cd "${WORKSPACE_DIR:-/nonexistent}"`) || !strings.Contains(cmd, "exec opencode web") || !strings.HasPrefix(cmd, "bash -c "+agentExecPrelude) {
		t.Errorf("start command = %q", cmd)
	}
	if !strings.Contains(setupEnvScript, `git clone -q "$WORKSPACE_REPO_URL" "$WORKSPACE_DIR"`) {
		t.Error("the sc- restore setup script does not clone the workspace")
	}
	if !strings.Contains(setupEnvScript, `"/workspace/**": "allow"`) {
		t.Error("OpenCode may not read /workspace")
	}
	for name, script := range map[string]string{"setup": setupEnvScript, "wip": wipScript, "start": startAgentCmd[2]} {
		if out, err := exec.Command("bash", "-n", "-c", script).CombinedOutput(); err != nil {
			t.Errorf("%s script does not parse: %v\n%s", name, err, out)
		}
	}
}

func TestManagerRunsRunnerImageFromSpec(t *testing.T) {
	m := testManager()
	specs := map[string]*SandboxSpec{
		"py":    {Image: "python:3.12-bookworm", CPUs: "16", Memory: "64g", SetupCommands: []string{"pip install -r requirements.txt"}},
		"small": {CPUs: "1", Memory: "512m"},
		"setup": {SetupCommands: []string{"apt-get install -y maven"}},
	}
	m.SetSandboxSpecs(func(id string) *SandboxSpec { return specs[id] }, SandboxLimits{CPUs: "8", Memory: "16g"}, "agentorbit_toolbox", nil)

	py := m.containerRunArgs("sb-1", "pw", "e1", "py", nil, false)
	joined := strings.Join(py, " ")
	for _, want := range []string{
		"--user 0 --entrypoint /opt/agentorbit/entrypoint.sh",
		"-v agentorbit_toolbox:/opt/agentorbit:ro",
		"--cpus 8", "--memory 16g", // capped
		`SETUP_COMMANDS=["pip install -r requirements.txt"]`,
		"PIP_CACHE_DIR=/workspace/.cache/pip", "npm_config_cache=/workspace/.cache/npm",
		"GRADLE_USER_HOME=/workspace/.cache/gradle", "GOMODCACHE=/workspace/.cache/go-mod",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("runner args missing %q:\n%s", want, joined)
		}
	}
	if py[len(py)-1] != "python:3.12-bookworm" {
		t.Errorf("image = %q", py[len(py)-1])
	}
	// sc- restores build the same container.
	if susp := strings.Join(m.containerRunArgs("sc-e1", "pw", "e1", "py", nil, true), " "); !strings.Contains(susp, "python:3.12-bookworm sleep infinity") ||
		!strings.Contains(susp, "--entrypoint /opt/agentorbit/entrypoint.sh") {
		t.Errorf("suspended runner args:\n%s", susp)
	}

	// The sandbox image with a smaller shape: no toolbox, no root.
	small := strings.Join(m.containerRunArgs("sb-2", "pw", "e2", "small", nil, false), " ")
	if !strings.Contains(small, "--cpus 1") || !strings.Contains(small, "--memory 512m") ||
		strings.Contains(small, "--user") || strings.Contains(small, "toolbox") || !strings.HasSuffix(small, "af-sandbox:latest") {
		t.Errorf("small args:\n%s", small)
	}
	// Setup commands need root, so the sandbox image gets the toolbox too.
	if setup := strings.Join(m.containerRunArgs("sb-3", "pw", "e3", "setup", nil, false), " "); !strings.Contains(setup, "--user 0") {
		t.Errorf("setup args:\n%s", setup)
	}
	// No spec: the defaults, unchanged.
	def := strings.Join(m.containerRunArgs("sb-4", "pw", "e4", "other", nil, false), " ")
	if strings.Contains(def, "--user") || strings.Contains(def, "SETUP_COMMANDS") || !strings.Contains(def, "--cpus 2 --pids-limit 512") {
		t.Errorf("default args:\n%s", def)
	}
}

func TestResolveSandboxCaps(t *testing.T) {
	max := SandboxLimits{CPUs: "4", Memory: "8g"}
	for _, c := range []struct{ cpus, mem, wantCPUs, wantMem string }{
		{"2", "4g", "2", "4g"}, {"6", "12g", "4", "8g"}, {"bad", "nope", "4", "8g"},
	} {
		r := resolveSandbox(&SandboxSpec{CPUs: c.cpus, Memory: c.mem}, "img", DefaultSandboxLimits, max, false)
		if r.Limits.CPUs != c.wantCPUs || r.Limits.Memory != c.wantMem {
			t.Errorf("%s/%s -> %s/%s", c.cpus, c.mem, r.Limits.CPUs, r.Limits.Memory)
		}
	}
	if h := registryHost("python:3.12"); h != "https://index.docker.io/v1/" {
		t.Errorf("docker hub host = %q", h)
	}
	if h := registryHost("localhost:5000/x/y"); h != "localhost:5000" {
		t.Errorf("local registry host = %q", h)
	}
}

// The local toolbox volume is checked against the sandbox image id: once per
// id, and again (with the new id, which makes the fill script refill a
// volume stamped with the old one) after the image is rebuilt.
func TestManagerRefillsToolboxWhenSandboxImageChanges(t *testing.T) {
	m := testManager()
	m.toolboxVol = "tb_custom"
	imageID := "sha256:aaa"
	var runs []string
	m.toolboxDocker = func(args ...string) ([]byte, error) {
		switch args[0] {
		case "image":
			return []byte(imageID + "\n"), nil
		case "run":
			joined := strings.Join(args, " ")
			if !strings.Contains(joined, "-v tb_custom:/out") {
				t.Errorf("fill args = %s", joined)
			}
			runs = append(runs, args[len(args)-1])
			return []byte("TOOLBOX_FILLED\n"), nil
		}
		return nil, fmt.Errorf("unexpected docker %v", args)
	}
	for i := 0; i < 3; i++ {
		if err := m.ensureToolbox(); err != nil {
			t.Fatal(err)
		}
	}
	if len(runs) != 1 || runs[0] != "sha256:aaa" {
		t.Fatalf("fills = %v, want one stamped sha256:aaa", runs)
	}
	imageID = "sha256:bbb"
	if err := m.ensureToolbox(); err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || runs[1] != "sha256:bbb" {
		t.Fatalf("fills = %v, want a refill stamped sha256:bbb", runs)
	}
	// A failed fill is not cached: the next start tries again.
	imageID = "sha256:ccc"
	fail := true
	inner := m.toolboxDocker
	m.toolboxDocker = func(args ...string) ([]byte, error) {
		if args[0] == "run" && fail {
			return []byte("boom"), fmt.Errorf("exit 1")
		}
		return inner(args...)
	}
	if err := m.ensureToolbox(); err == nil {
		t.Fatal("want the fill error")
	}
	fail = false
	if err := m.ensureToolbox(); err != nil || runs[len(runs)-1] != "sha256:ccc" {
		t.Fatalf("retry: %v %v", err, runs)
	}
}

// toolboxFillScript itself, run with sh against temp dirs standing in for the
// image's /opt/agentorbit and the volume at /out: a matching stamp leaves the
// volume alone; a new image id refills it in place (renaming files over the
// old ones, dropping files the image no longer has) and restamps it.
func TestToolboxFillScriptRefillsOnlyOnImageChange(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	src, out := filepath.Join(dir, "src"), filepath.Join(dir, "out")
	write := func(p, s string, mode os.FileMode) {
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(s), mode); err != nil {
			t.Fatal(err)
		}
	}
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
	script := strings.ReplaceAll(strings.ReplaceAll(toolboxFillScript, ToolboxMount, src), "/out", out)
	fill := func(id string) string {
		o, err := exec.Command("sh", "-c", script, "toolbox-fill", id).CombinedOutput()
		if err != nil {
			t.Fatalf("fill %s: %v\n%s", id, err, o)
		}
		return strings.TrimSpace(string(o))
	}
	write(filepath.Join(src, "entrypoint.sh"), "v1", 0o755)
	write(filepath.Join(src, "bin", "opencode"), "oc1", 0o755)
	write(filepath.Join(src, "bin", "old-tool"), "x", 0o755)
	os.MkdirAll(out, 0o755)

	if got := fill("sha256:aaa"); got != "TOOLBOX_FILLED" || read(filepath.Join(out, "entrypoint.sh")) != "v1" || read(filepath.Join(out, ".image-id")) != "sha256:aaa" {
		t.Fatalf("first fill: %q, entrypoint %q, stamp %q", got, read(filepath.Join(out, "entrypoint.sh")), read(filepath.Join(out, ".image-id")))
	}
	// A running sandbox holds the old opencode open; a refill must not disturb it.
	held, err := os.Open(filepath.Join(out, "bin", "opencode"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	// Same image: untouched.
	write(filepath.Join(src, "entrypoint.sh"), "v2", 0o755) // (not a rebuild: same id)
	if got := fill("sha256:aaa"); got != "TOOLBOX_FRESH" || read(filepath.Join(out, "entrypoint.sh")) != "v1" {
		t.Fatalf("same id: %q, entrypoint %q", got, read(filepath.Join(out, "entrypoint.sh")))
	}
	// Rebuilt image: refilled, stale files gone, restamped.
	write(filepath.Join(src, "bin", "opencode"), "oc2", 0o755)
	os.Remove(filepath.Join(src, "bin", "old-tool"))
	if got := fill("sha256:bbb"); got != "TOOLBOX_FILLED" {
		t.Fatalf("new id: %q", got)
	}
	if read(filepath.Join(out, "entrypoint.sh")) != "v2" || read(filepath.Join(out, "bin", "opencode")) != "oc2" || read(filepath.Join(out, ".image-id")) != "sha256:bbb" {
		t.Errorf("after refill: entrypoint %q, opencode %q, stamp %q", read(filepath.Join(out, "entrypoint.sh")), read(filepath.Join(out, "bin", "opencode")), read(filepath.Join(out, ".image-id")))
	}
	if _, err := os.Stat(filepath.Join(out, "bin", "old-tool")); !os.IsNotExist(err) {
		t.Errorf("a file the new image lacks was kept")
	}
	if _, err := os.Stat(filepath.Join(out, ".next")); !os.IsNotExist(err) {
		t.Errorf("staging dir left behind")
	}
	if fi, err := os.Stat(filepath.Join(out, "entrypoint.sh")); err != nil || fi.Mode()&0o111 == 0 {
		t.Errorf("entrypoint not executable: %v %v", fi, err)
	}
	if b, _ := io.ReadAll(held); string(b) != "oc1" {
		t.Errorf("the open old binary changed under its reader: %q", b)
	}
	// An empty volume (or one filled by make toolbox, without a stamp) is filled.
	os.Remove(filepath.Join(out, ".image-id"))
	if got := fill("sha256:bbb"); got != "TOOLBOX_FILLED" {
		t.Errorf("unstamped volume: %q", got)
	}
}

// AO_DUMP_SETUP_ENV=<file> writes the sc- restore path's setup script (as
// SetupEnvironment runs it) for images/sandbox/entrypoint_test.sh.
func TestDumpSetupEnvScript(t *testing.T) {
	path := os.Getenv("AO_DUMP_SETUP_ENV")
	if path == "" {
		t.Skip("set AO_DUMP_SETUP_ENV to write the script")
	}
	if err := os.WriteFile(path, []byte(agentExecPrelude+setupEnvScript+agentOverrideScript), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The restore path runs as uid 1000 after a root entrypoint (toolbox mode):
// it must not write fixed /tmp paths the entrypoint could own.
func TestRestoreScriptsUseNoFixedTmpFiles(t *testing.T) {
	ep, err := os.ReadFile(filepath.Join("..", "images", "sandbox", "entrypoint.sh"))
	if err != nil {
		t.Fatal(err)
	}
	fixed := regexp.MustCompile(`/tmp/[A-Za-z0-9_.-]+\.json`)
	for name, s := range map[string]string{"setupEnvScript": setupEnvScript, "agentOverrideScript": agentOverrideScript, "entrypoint.sh": string(ep)} {
		for _, line := range strings.Split(s, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			if m := fixed.FindString(line); m != "" {
				t.Errorf("%s writes the fixed path %s: %s", name, m, strings.TrimSpace(line))
			}
		}
	}
}
