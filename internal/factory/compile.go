package factory

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// TemplatePrefix starts every compiled template id.
const TemplatePrefix = "fv-"

// SandboxTemplatesRoot is where the templates directory is mounted inside a
// sandbox (manager.go, remote_docker.go).
const SandboxTemplatesRoot = "/home/agent/.templates"

// OrchestratorMCPURL is the built-in orchestrator MCP service as written in
// template opencode.json files; the sandbox entrypoint rewrites remote MCP
// URLs to the orchestrator's proxy.
const OrchestratorMCPURL = "http://orchestrator:8080/mcp-proxy/orchestrator/sse"

// CompiledWorker is one factory worker turned into the plain data the
// orchestrator needs to build an agent template. Package internal converts it
// into an AgentTemplate (this package does not import internal).
type CompiledWorker struct {
	TemplateID      string   // fv-<version8>-<worker>
	VersionID       string   //
	FactoryName     string   // factory.yaml name
	Worker          string   // worker directory name
	Foreman         bool     //
	Description     string   //
	Model           string   // effective model ("" = sandbox default)
	EgressAllow     []string // x-agentorbit.egressAllow + networkPolicy.allowedHosts
	ActivityTimeout string   // Go duration or ""
	CeilingTimeout  string   //
	// IdleTimeoutMinutes keeps the container after a turn
	// (x-agentorbit.idleTimeoutMinutes, DefaultIdleTimeoutMinutes if unset).
	IdleTimeoutMinutes int
	Dir                string // materialized template directory
	// Spawnable says whether the foreman may start this worker (spawnableBy).
	Spawnable bool
	// Runner is the worker's container, from its effective runner (nil when
	// it has none: the default sandbox).
	Runner *CompiledRunner
	// Connectors are the catalog MCP servers the worker's agents may call
	// through the orchestrator's proxy, sorted: the factory's
	// x-agentorbit.connectors plus the worker's remote mcpServers names,
	// narrowed by the worker's own list. Never nil; [] = none.
	Connectors []string
}

// CompiledRunner is what AgentOrbit needs of runners/<name>.yaml.
type CompiledRunner struct {
	Name           string
	Image          string   // platform.linux.dockerImage ("" = default sandbox image)
	RegistrySecret string   // platform.linux.registryCredentialSecretName
	VCPUs          int      // instanceShape.vcpus (0 = default)
	MemoryGb       int      // instanceShape.memoryGb (0 = default)
	SetupCommands  []string // run as root in /workspace before the agent starts
	// BootstrapCommands (x-agentorbit) run as root before the git check
	// and the clone.
	BootstrapCommands []string
}

func compileRunner(r *Runner) *CompiledRunner {
	if r == nil {
		return nil
	}
	cr := &CompiledRunner{Name: r.Name, Image: r.DockerImage()}
	if r.Platform.Linux != nil {
		cr.RegistrySecret = r.Platform.Linux.RegistryCredentialSecretName
	}
	if r.InstanceShape != nil {
		cr.VCPUs, cr.MemoryGb = r.InstanceShape.VCPUs, r.InstanceShape.MemoryGb
	}
	for _, c := range r.XAgentOrbit.BootstrapCommands {
		if strings.TrimSpace(c) != "" {
			cr.BootstrapCommands = append(cr.BootstrapCommands, c)
		}
	}
	for _, c := range r.SetupCommands {
		if c != nil && strings.TrimSpace(*c) != "" {
			cr.SetupCommands = append(cr.SetupCommands, *c)
		}
	}
	return cr
}

// Compiled is a parsed, compiled factory version.
type Compiled struct {
	Version *Version
	Factory *Factory
	Workers map[string]*CompiledWorker // by worker name
	Foreman string                     // foreman worker name

	graphOnce sync.Once
	graph     *StageGraph
}

// TemplateID returns the template id of the named worker ("" if unknown).
func (c *Compiled) TemplateID(worker string) string {
	if w := c.Workers[worker]; w != nil {
		return w.TemplateID
	}
	return ""
}

// SpawnableWorkers lists the workers the foreman may start, sorted by name.
func (c *Compiled) SpawnableWorkers() []*CompiledWorker {
	var out []*CompiledWorker
	for _, name := range sortedKeys(c.Workers) {
		if w := c.Workers[name]; w.Spawnable {
			out = append(out, w)
		}
	}
	return out
}

// DefaultWorker is the worker start_worker uses when none is named: the first
// spawnable non-foreman worker by name ("" when there is none).
func (c *Compiled) DefaultWorker() string {
	if ws := c.SpawnableWorkers(); len(ws) > 0 {
		return ws[0].Worker
	}
	return ""
}

// TemplateIDFor builds the template id of a worker in a version.
func TemplateIDFor(v *Version, worker string) string {
	return TemplatePrefix + v.Short() + "-" + worker
}

// Compile parses a version and produces one CompiledWorker per worker. It
// does not write files; see Materialize.
func Compile(v *Version, dir string) (*Compiled, error) {
	f, problems := Parse(v.Files)
	if len(problems) > 0 || f == nil {
		return nil, fmt.Errorf("factory version %s (v%d) is invalid: %d problems, first: %v", v.ID, v.N, len(problems), first(problems))
	}
	c := &Compiled{Version: v, Factory: f, Workers: map[string]*CompiledWorker{}}
	fm := f.Foreman()
	if fm == nil {
		return nil, fmt.Errorf("factory version %s has no foreman", v.ID)
	}
	c.Foreman = fm.Name
	for name, w := range f.Workers {
		e := w.Effective
		x := e.XAgentOrbit
		cw := &CompiledWorker{
			TemplateID:  TemplateIDFor(v, name),
			VersionID:   v.ID,
			FactoryName: f.Name,
			Worker:      name,
			Foreman:     w.Role == RoleForeman,
			Description: w.Description,
			Model:       platformModel(e.Model()),
		}
		cw.Dir = filepath.Join(dir, cw.TemplateID)
		cw.EgressAllow = append(cw.EgressAllow, x.EgressAllow...)
		if e.NetworkPolicy != nil {
			cw.EgressAllow = append(cw.EgressAllow, e.NetworkPolicy.AllowedHosts...)
		}
		if e.Runner != "" {
			cw.Runner = compileRunner(f.Runners[e.Runner])
		}
		cw.Connectors = f.WorkerConnectors(w)
		if x.ActivityTimeout != nil {
			cw.ActivityTimeout = x.ActivityTimeout.Duration.String()
		}
		if x.CeilingTimeout != nil {
			cw.CeilingTimeout = x.CeilingTimeout.Duration.String()
		}
		cw.IdleTimeoutMinutes = DefaultIdleTimeoutMinutes
		if x.IdleTimeoutMinutes != nil {
			cw.IdleTimeoutMinutes = *x.IdleTimeoutMinutes
		}
		// spawnableBy omitted: only the foreman; [] nobody; list: allowlist.
		// With a blueprint the graph decides; the foreman drives it.
		if !cw.Foreman {
			cw.Spawnable = w.SpawnableBy == nil || contains(w.SpawnableBy, fm.Name)
		}
		c.Workers[name] = cw
	}
	return c, nil
}

func first(p []Problem) any {
	if len(p) == 0 {
		return nil
	}
	return p[0]
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// materializeFormat versions what Materialize writes. Bump it whenever the
// output for the same factory version changes (e.g. how models are mapped),
// so directories written by an older orchestrator are rewritten.
const materializeFormat = "3"

// formatFile records the materializeFormat a template directory was written with.
const formatFile = ".agentorbit-format"

// Materialize writes each worker's template directory:
//
//	AGENTS.md      = worker.md body
//	opencode.json  = {model, instructions, mcp: orchestrator + the worker's connectors, skills}
//	skills/**      = workers/<w>/skills/** + skills/** (worker wins on a name clash)
//
// Directories are written to a temporary name and renamed, so an existing
// directory is complete. Versions are immutable, but what the compiler writes
// for them can change: a directory is kept only when its formatFile says it
// was written by this materializeFormat.
func Materialize(c *Compiled) error {
	for _, name := range sortedKeys(c.Workers) {
		cw := c.Workers[name]
		if b, err := os.ReadFile(filepath.Join(cw.Dir, formatFile)); err == nil && strings.TrimSpace(string(b)) == materializeFormat {
			continue
		}
		if err := materializeWorker(c, cw); err != nil {
			return fmt.Errorf("materialize %s: %w", cw.TemplateID, err)
		}
	}
	return nil
}

func materializeWorker(c *Compiled, cw *CompiledWorker) error {
	w := c.Factory.Workers[cw.Worker]
	tmp := cw.Dir + ".tmp"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := os.MkdirAll(tmp, 0755); err != nil {
		return err
	}
	write := func(rel string, b []byte) error {
		p := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			return err
		}
		return os.WriteFile(p, b, 0644)
	}
	if err := write("AGENTS.md", []byte(w.Prompt)); err != nil {
		return err
	}

	// Skills: factory-wide, then worker-scoped ones replace same-named skills.
	skills := skillFiles(c.Factory.Files, "skills/")
	for name, files := range skillFiles(c.Factory.Files, "workers/"+cw.Worker+"/skills/") {
		skills[name] = files
	}
	for skill, files := range skills {
		for rel, b := range files {
			if err := write("skills/"+skill+"/"+rel, b); err != nil {
				return err
			}
		}
	}

	root := SandboxTemplatesRoot + "/" + cw.TemplateID
	oc := map[string]any{
		"instructions": []string{root + "/AGENTS.md"},
	}
	if cw.Model != "" {
		oc["model"] = cw.Model
	}
	if len(skills) > 0 {
		oc["skills"] = map[string]any{"paths": []string{root + "/skills"}}
	}
	// One remote entry per allowed connector, pointed at the orchestrator's
	// proxy: the catalog entry decides the upstream URL, headers and token.
	// (mcpServers urls and headers are not used; stdio entries never compile.)
	mcp := map[string]any{}
	for _, name := range cw.Connectors {
		mcp[name] = map[string]any{"type": "remote", "url": ConnectorProxyURL(name)}
	}
	mcp[BuiltinMCPServer] = map[string]any{"type": "remote", "url": OrchestratorMCPURL}
	oc["mcp"] = mcp
	b, err := json.MarshalIndent(oc, "", "  ")
	if err != nil {
		return err
	}
	if err := write("opencode.json", append(b, '\n')); err != nil {
		return err
	}
	if err := write(formatFile, []byte(materializeFormat+"\n")); err != nil {
		return err
	}
	if err := os.RemoveAll(cw.Dir); err != nil {
		return err
	}
	return os.Rename(tmp, cw.Dir)
}

// skillFiles groups the files under prefix by skill directory name.
func skillFiles(files map[string][]byte, prefix string) map[string]map[string][]byte {
	out := map[string]map[string][]byte{}
	for p, b := range files {
		rest, ok := strings.CutPrefix(p, prefix)
		if !ok {
			continue
		}
		i := strings.Index(rest, "/")
		if i <= 0 {
			continue
		}
		if out[rest[:i]] == nil {
			out[rest[:i]] = map[string][]byte{}
		}
		out[rest[:i]][rest[i+1:]] = b
	}
	return out
}

// platformModel maps Warp's platform-chosen model names (auto, auto-genius,
// auto-efficient, ...) to "" so the worker runs the sandbox's default model;
// OpenCode knows no model by those names. Real ids ("provider/model") and
// other names pass through.
func platformModel(m string) string {
	if !strings.Contains(m, "/") && (m == "auto" || strings.HasPrefix(m, "auto-")) {
		return ""
	}
	return m
}
