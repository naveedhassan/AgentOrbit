package internal

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

type Manager struct {
	image               string
	network             string
	dataRoot            string
	artifactsVol        string
	templatesDir        string
	sharedTemplatesDir  string
	sharedTemplatesVol  string
	limits              SandboxLimits
	egressProxyURL      string
	llmProxyBaseURL     string
	baseURL             string
	orchestratorBaseURL string

	workstreamsVol string
	workspacesVol  string
	workspaceFor   func(execID string) WorkspaceSpec
	specFor        func(templateID string) *SandboxSpec
	maxLimits      SandboxLimits
	toolboxVol     string
	registryAuth   RegistryAuth
	toolboxMu      sync.Mutex
	toolboxImageID string // the sandbox image the volume was last checked against
	// toolboxDocker runs a docker command for the toolbox (a test seam).
	toolboxDocker  func(args ...string) ([]byte, error)
	bindMounts     bool
	workstreamFor  func(execID string) string
	agentConfigFor func(execID string) AgentConfig
	sandboxLookup  func(containerIP string) (*Sandbox, error)
}

func NewManager(image, network, dataRoot, artifactsVol, templatesDir, sharedTemplatesDir, sharedTemplatesVol, llmProxyBaseURL, baseURL, orchestratorBaseURL string) *Manager {
	return &Manager{
		image:               image,
		network:             network,
		dataRoot:            dataRoot,
		artifactsVol:        artifactsVol,
		templatesDir:        templatesDir,
		sharedTemplatesDir:  sharedTemplatesDir,
		sharedTemplatesVol:  sharedTemplatesVol,
		limits:              DefaultSandboxLimits,
		llmProxyBaseURL:     llmProxyBaseURL,
		baseURL:             baseURL,
		orchestratorBaseURL: orchestratorBaseURL,
	}
}

// SandboxLimits are the per-container resource caps applied at docker run.
type SandboxLimits struct {
	Memory    string // docker --memory, e.g. "2g"
	CPUs      string // docker --cpus, e.g. "2"
	PidsLimit int    // docker --pids-limit
}

// DefaultSandboxLimits are applied when none are configured.
var DefaultSandboxLimits = SandboxLimits{Memory: "2g", CPUs: "2", PidsLimit: 512}

// SetLimits overrides the per-container resource caps. Empty or zero fields
// keep the defaults.
func (m *Manager) SetLimits(l SandboxLimits) {
	if l.Memory != "" {
		m.limits.Memory = l.Memory
	}
	if l.CPUs != "" {
		m.limits.CPUs = l.CPUs
	}
	if l.PidsLimit > 0 {
		m.limits.PidsLimit = l.PidsLimit
	}
}

// SetWorkstreams enables the per-workstream shared folder: executions that
// belong to a workstream (looked up by execution ID) get the volume subpath
// <workstream id> mounted read-write at /home/agent/shared.
// SetAgentConfigSource lets fresh sandboxes read their per-agent override
// (model, skills, MCP names) when they are created.
// SetSandboxLookup sets how Identify maps a source IP on the sandbox network to
// a sandbox record (the store's container_ip lookup).
func (m *Manager) SetSandboxLookup(f func(containerIP string) (*Sandbox, error)) {
	m.sandboxLookup = f
}

func (m *Manager) SetAgentConfigSource(f func(execID string) AgentConfig) { m.agentConfigFor = f }

// SetBindMounts makes sandboxes bind-mount DataRoot/artifacts/<exec> and
// DataRoot/workstreams/<ws> from the host filesystem instead of named-volume
// subpaths. Use it when the orchestrator runs on the host (outside compose),
// where DataRoot is a host directory the docker daemon can see.
func (m *Manager) SetBindMounts(on bool) { m.bindMounts = on }

func (m *Manager) SetWorkstreams(volume string, workstreamFor func(execID string) string) {
	m.workstreamsVol = volume
	m.workstreamFor = workstreamFor
}

// SetWorkspaces enables the per-execution working tree: every execution gets
// the volume subpath <execution id> (or, with bind mounts, the host directory
// DataRoot/workspaces/<execution id>) at /workspace, and spec tells a worker
// which repo to clone there and on which branch.
func (m *Manager) SetWorkspaces(volume string, spec func(execID string) WorkspaceSpec) {
	m.workspacesVol = volume
	m.workspaceFor = spec
}

// SetSandboxSpecs makes containers follow their template's runner: image,
// size (capped by max), setup commands; runner images get the toolbox volume.
func (m *Manager) SetSandboxSpecs(specFor func(templateID string) *SandboxSpec, max SandboxLimits, toolboxVolume string, auth RegistryAuth) {
	m.specFor, m.maxLimits, m.toolboxVol, m.registryAuth = specFor, max, toolboxVolume, auth
}

// sandboxFor resolves the container of a template.
func (m *Manager) sandboxFor(templateID, execID string) sandboxRun {
	var spec *SandboxSpec
	if m.specFor != nil {
		spec = m.specFor(templateID)
	}
	return resolveSandbox(spec, m.image, m.limits, m.maxLimits, execID != "")
}

// SetEgressProxy sets the forward proxy URL sandboxes use for outbound web
// access (HTTP_PROXY / HTTPS_PROXY). Empty disables the variables.
func (m *Manager) SetEgressProxy(url string) { m.egressProxyURL = url }

// LLMProxyToken is the credential a sandbox presents to /llm-proxy. It is
// derived from the sandbox password, so the orchestrator can verify it
// without storing anything extra and it survives orchestrator restarts.
func LLMProxyToken(sandboxPassword string) string {
	mac := hmac.New(sha256.New, []byte(sandboxPassword))
	mac.Write([]byte("llm-proxy"))
	return "sbx-" + hex.EncodeToString(mac.Sum(nil))
}

// containerRunArgs builds the `docker run` arguments for a sandbox. It never
// includes the real OpenRouter API key: the sandbox gets a per-sandbox token
// for the LLM proxy and reaches the web only through the egress proxy.
func (m *Manager) containerRunArgs(name, sandboxPassword, execID, templateID string, dataSources []string, suspended bool) []string {
	env := []string{
		"OPENROUTER_BASE_URL=" + m.baseURL,
		"OPENCODE_SERVER_PASSWORD=" + sandboxPassword,
		"LLM_PROXY_TOKEN=" + LLMProxyToken(sandboxPassword),
		"TEMPLATE_ID=" + templateID,
	}
	if m.agentConfigFor != nil && execID != "" {
		env = append(env, agentOverrideEnv(m.agentConfigFor(execID))...)
	}
	if m.llmProxyBaseURL != "" {
		env = append(env, "LLM_PROXY_BASE_URL="+m.llmProxyBaseURL)
	}
	if m.orchestratorBaseURL != "" {
		env = append(env, "ORCHESTRATOR_BASE_URL="+m.orchestratorBaseURL)
	}
	if m.workspaceFor != nil && execID != "" {
		env = append(env, m.workspaceFor(execID).env(m.orchestratorBaseURL)...)
	}
	run := m.sandboxFor(templateID, execID)
	env = append(env, run.Env...)
	if m.egressProxyURL != "" {
		noProxy := "localhost,127.0.0.1,orchestrator"
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			env = append(env, k+"="+m.egressProxyURL)
		}
		env = append(env, "NO_PROXY="+noProxy, "no_proxy="+noProxy)
	}
	volumes := []string{}
	for _, ds := range dataSources {
		switch ds {
		case "/home/agent/knowledge-base":
			volumes = append(volumes, "kb:/home/agent/knowledge-base:ro")
		}
	}
	if m.sharedTemplatesVol != "" {
		volumes = append(volumes, m.sharedTemplatesVol+":/home/agent/.templates:ro")
	}

	if run.Toolbox && m.toolboxVol != "" {
		volumes = append(volumes, m.toolboxVol+":"+ToolboxMount+":ro")
	}

	args := []string{"run", "-d", "--name", name, "--network", m.network, "--restart", "no"}
	args = append(args,
		"--memory", run.Limits.Memory,
		"--cpus", run.Limits.CPUs,
		"--pids-limit", strconv.Itoa(run.Limits.PidsLimit),
	)
	if run.Toolbox {
		// The entrypoint creates the agent user, runs setup as root, then
		// drops to uid 1000.
		args = append(args, "--user", "0", "--entrypoint", toolboxEntrypoint)
	}
	for _, e := range env {
		args = append(args, "-e", e)
	}
	for _, v := range volumes {
		args = append(args, "-v", v)
	}
	if m.bindMounts {
		args = append(args, "--mount",
			fmt.Sprintf("type=bind,source=%s,target=/home/agent/output", m.hostPath("artifacts", execID)))
	} else {
		args = append(args, "--mount",
			fmt.Sprintf("type=volume,source=%s,target=/home/agent/output,volume-subpath=%s", m.artifactsVol, execID))
	}
	if (m.workstreamsVol != "" || m.bindMounts) && m.workstreamFor != nil && execID != "" {
		if wsID := m.workstreamFor(execID); wsID != "" && m.bindMounts {
			_ = os.MkdirAll(m.hostPath("workstreams", wsID), 0755)
			args = append(args, "--mount",
				fmt.Sprintf("type=bind,source=%s,target=/home/agent/shared", m.hostPath("workstreams", wsID)))
		} else if wsID != "" {
			args = append(args, "--mount",
				fmt.Sprintf("type=volume,source=%s,target=/home/agent/shared,volume-subpath=%s", m.workstreamsVol, wsID))
		}
	}
	if key := m.workspaceKey(execID); key != "" && m.bindMounts {
		args = append(args, "--mount",
			fmt.Sprintf("type=bind,source=%s,target=%s", m.hostPath("workspaces", key), WorkspaceMount))
	} else if key != "" && m.workspacesVol != "" {
		args = append(args, "--mount",
			fmt.Sprintf("type=volume,source=%s,target=%s,volume-subpath=%s", m.workspacesVol, WorkspaceMount, key))
	}
	args = append(args, run.Image)
	if suspended {
		args = append(args, "sleep", "infinity")
	}
	return args
}

// hostPath is the absolute host path of DataRoot/<parts...> for bind mounts.
func (m *Manager) hostPath(parts ...string) string {
	p := filepath.Join(append([]string{m.dataRoot}, parts...)...)
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func (m *Manager) runContainer(name, sandboxPassword, execID, templateID string, dataSources []string, suspended bool) (containerID string, containerIP string, err error) {
	if m.ContainerExists(name) {
		m.ForceRemoveContainer(name)
	}
	// Pre-create the per-execution subdirectory — volume-subpath requires it to exist.
	if err := os.MkdirAll(filepath.Join(m.dataRoot, "artifacts", execID), 0755); err != nil {
		return "", "", fmt.Errorf("create artifact dir: %w", err)
	}
	if execID != "" && (m.bindMounts || m.workspacesVol != "") {
		// Also pre-created for volume-subpath; world-writable because the
		// sandbox user differs from the orchestrator's.
		dir := localWorkspaceDir(m.dataRoot, m.workspaceKey(execID))
		if err := os.MkdirAll(dir, 0777); err != nil {
			return "", "", fmt.Errorf("create workspace dir: %w", err)
		}
		os.Chmod(dir, 0777)
	}
	if run := m.sandboxFor(templateID, execID); run.Toolbox || run.RegistrySecret != "" {
		if run.Toolbox {
			if err := m.ensureToolbox(); err != nil {
				return "", "", err
			}
		}
		if run.RegistrySecret != "" {
			if err := m.pullWithAuth(run.Image, run.RegistrySecret); err != nil {
				return "", "", err
			}
		}
	}
	args := m.containerRunArgs(name, sandboxPassword, execID, templateID, dataSources, suspended)

	// The id is stdout's last line; stderr carries pull progress ("Unable to
	// find image ... locally") when the image is not present yet.
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("docker", args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", "", fmt.Errorf("docker run: %s: %w", strings.TrimSpace(stderr.String()+"\n"+stdout.String()), err)
	}
	containerID = strings.TrimSpace(stdout.String())
	if i := strings.LastIndexByte(containerID, '\n'); i >= 0 {
		containerID = containerID[i+1:]
	}
	if containerID == "" {
		containerID = name // docker accepts the name wherever it takes the id
	}

	ip, ipErr := m.GetContainerIP(containerID)
	if ipErr == nil && ip != "" {
		containerIP = ip
	}

	return containerID, containerIP, nil
}

func (m *Manager) CreateContainer(name, sandboxPassword, execID, templateID string, dataSources []string) (containerID string, containerIP string, err error) {
	return m.runContainer(name, sandboxPassword, execID, templateID, dataSources, false)
}

func (m *Manager) GetContainerIP(containerID string) (string, error) {
	// Use index to safely handle network names containing hyphens or other
	// characters that are invalid in Go template dot-notation identifiers.
	format := `{{(index .NetworkSettings.Networks "` + m.network + `").IPAddress}}`
	out, err := exec.Command("docker", "inspect", "--format", format, containerID).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker inspect IP: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (m *Manager) StopContainer(id string) error {
	out, err := exec.Command("docker", "stop", "--time", "10", id).CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker stop: %s: %w", strings.TrimSpace(string(out)), err)
	}
	exec.Command("docker", "rm", "-f", id).Run()
	return nil
}

func (m *Manager) ForceRemoveContainer(id string) error {
	out, err := exec.Command("docker", "rm", "-f", id).CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker rm: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func (m *Manager) IsRunning(id string) bool {
	out, err := exec.Command("docker", "inspect", "--format", "{{.State.Running}}", id).CombinedOutput()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "true"
}

type DockerContainer struct {
	Name   string
	Status string // "running", "paused", "exited", etc.
	Host   string // host id; empty for the local daemon
}

// ListContainers returns all containers whose names start with any of the given prefixes.
func (m *Manager) ListContainers(prefixes ...string) ([]DockerContainer, error) {
	out, err := exec.Command("docker", "ps", "-a", "--format", "{{.Names}}\t{{.Status}}").Output()
	if err != nil {
		return nil, fmt.Errorf("docker ps: %w", err)
	}
	var result []DockerContainer
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			continue
		}
		name, rawStatus := parts[0], strings.ToLower(parts[1])
		matched := false
		for _, p := range prefixes {
			if strings.HasPrefix(name, p) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		status := "exited"
		switch {
		case strings.HasPrefix(rawStatus, "up") && strings.Contains(rawStatus, "paused"):
			status = "paused"
		case strings.HasPrefix(rawStatus, "up"):
			status = "running"
		}
		result = append(result, DockerContainer{Name: name, Status: status})
	}
	return result, nil
}

func (m *Manager) ContainerExists(id string) bool {
	out, err := exec.Command("docker", "inspect", "--format", "{{.ID}}", id).CombinedOutput()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) != ""
}

// SelfStarting reports whether templateID runs a runner image (see ContainerRuntime).
func (m *Manager) SelfStarting(execID, templateID string) bool {
	return m.sandboxFor(templateID, execID).Toolbox
}

func (m *Manager) CreateContainerSuspended(name, sandboxPassword, execID, templateID string, dataSources []string) (containerID string, containerIP string, err error) {
	return m.runContainer(name, sandboxPassword, execID, templateID, dataSources, true)
}

func (m *Manager) InitSharedTemplates() {
	entries, err := os.ReadDir(m.templatesDir)
	if err != nil {
		log.Printf("init shared templates: read %s: %v", m.templatesDir, err)
		return
	}
	var count int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		src := filepath.Join(m.templatesDir, e.Name())
		dst := filepath.Join(m.sharedTemplatesDir, e.Name())
		filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(src, path)
			target := filepath.Join(dst, rel)
			if info.IsDir() {
				os.MkdirAll(target, 0755)
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				log.Printf("init shared templates: read %s: %v", path, err)
				return nil
			}
			os.WriteFile(target, data, 0644)
			count++
			return nil
		})
	}
	log.Printf("init shared templates: copied %d files across %d templates to %s", count, len(entries), m.sharedTemplatesDir)
}

func (m *Manager) PauseContainer(id string) error {
	out, err := exec.Command("docker", "pause", id).CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker pause: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func (m *Manager) UnpauseContainer(id string) error {
	out, err := exec.Command("docker", "unpause", id).CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker unpause: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func (m *Manager) BuildImage(tag, dockerfileDir string) error {
	var buf bytes.Buffer
	cmd := exec.Command("docker", "build", "-t", tag, dockerfileDir)
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker build: %s: %w", strings.TrimSpace(buf.String()), err)
	}
	return nil
}

// SetupEnvironment writes the OpenCode config inside a freshly created
// container, as the agent (the container may run as root).
func (m *Manager) SetupEnvironment(ctx context.Context, containerName string, cfg AgentConfig) error {
	script := agentExecPrelude + setupEnvScript + agentOverrideScript
	args := []string{"exec", "-u", AgentUID}
	for _, e := range agentOverrideEnv(cfg) {
		args = append(args, "-e", e)
	}
	args = append(args, containerName, "bash", "-c", script)
	cmd := exec.CommandContext(ctx, "docker", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("setup container env: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

// StartAgent launches the OpenCode web server inside the container, in the
// working tree when there is one.
func (m *Manager) StartAgent(ctx context.Context, containerName string) error {
	cmd := exec.CommandContext(ctx, "docker", append([]string{"exec", "-d", "-u", AgentUID, containerName}, startAgentCmd...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("start opencode: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

// PreserveSession copies the OpenCode session store out of the container.
func (m *Manager) PreserveSession(ctx context.Context, ex *Execution, containerName, dataRoot string) error {
	return preserveSession(ctx, m, ex, containerName, dataRoot)
}

// RestoreSession copies a preserved session store into the container.
func (m *Manager) RestoreSession(ctx context.Context, ex *Execution, containerName, dataRoot string) error {
	return restoreSession(ctx, m, ex, containerName, dataRoot)
}

// AgentAddr is the container's Docker DNS name on the sandbox network.
func (m *Manager) AgentAddr(id string) (string, error) {
	return id + ":4096", nil
}

// Exec runs cmd in the container with docker exec.
func (m *Manager) Exec(ctx context.Context, id string, cmd []string, opts ExecOpts) ([]byte, error) {
	args := []string{"exec"}
	if opts.Stdin != nil {
		args = append(args, "-i")
	}
	if opts.User != "" {
		args = append(args, "-u", opts.User)
	}
	args = append(args, id)
	args = append(args, cmd...)
	c := exec.CommandContext(ctx, "docker", args...)
	if opts.Stdin != nil {
		c.Stdin = opts.Stdin
	}
	return c.CombinedOutput()
}

// CopyIn copies a host path into the container with docker cp.
func (m *Manager) CopyIn(ctx context.Context, id, hostSrc, ctrDst string) error {
	out, err := exec.CommandContext(ctx, "docker", "cp", hostSrc, id+":"+ctrDst).CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker cp in: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

// CopyOut copies a container path to the host with docker cp.
func (m *Manager) CopyOut(ctx context.Context, id, ctrSrc, hostDst string) error {
	out, err := exec.CommandContext(ctx, "docker", "cp", id+":"+ctrSrc, hostDst).CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker cp out: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

// Identify maps a request's source IP on the sandbox network to its sandbox.
func (m *Manager) Identify(remoteAddr, token string) (SandboxRef, bool) {
	if token != "" || m.sandboxLookup == nil {
		return SandboxRef{}, false
	}
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	if host == "" {
		return SandboxRef{}, false
	}
	sb, err := m.sandboxLookup(host)
	if err != nil || sb == nil {
		return SandboxRef{}, false
	}
	return SandboxRef{ID: sb.ID, ContainerID: sb.ContainerID, TemplateID: sb.TemplateID}, true
}

// workspaceKey names execID's working tree (its task's for a task worker).
func (m *Manager) workspaceKey(execID string) string {
	if execID == "" || m.workspaceFor == nil {
		return execID
	}
	return m.workspaceFor(execID).keyFor(execID)
}

// RemoveWorkspace deletes a working tree by key (see WorkspaceKey).
func (m *Manager) RemoveWorkspace(key string) error {
	return removeLocalWorkspace(m.dataRoot, key)
}

// startAgentCmd starts OpenCode in the working tree (WORKSPACE_DIR, else
// /workspace when mounted, else the home directory).
var startAgentCmd = []string{"bash", "-c", agentExecPrelude +
	`cd "${WORKSPACE_DIR:-/nonexistent}" 2>/dev/null || cd /workspace 2>/dev/null || cd /home/agent; exec opencode web`}

// ContainerExit reports whether a container has exited, with its exit code
// and the tail of its output (the entrypoint's error).
func (m *Manager) ContainerExit(id string) (bool, int, string) {
	out, err := exec.Command("docker", "inspect", "--format", "{{.State.Status}} {{.State.ExitCode}}", id).CombinedOutput()
	if err != nil {
		return false, 0, ""
	}
	f := strings.Fields(string(out))
	if len(f) != 2 || (f[0] != "exited" && f[0] != "dead") {
		return false, 0, ""
	}
	code, _ := strconv.Atoi(f[1])
	logs, _ := exec.Command("docker", "logs", "--tail", "20", id).CombinedOutput()
	return true, code, string(logs)
}

// ensureToolbox fills the toolbox volume from the sandbox image (which
// carries /opt/agentorbit) the first time a runner image needs it.
// `make toolbox` refreshes it after an image rebuild.
func (m *Manager) ensureToolbox() error {
	if m.toolboxVol == "" {
		return errors.New("runner images need TOOLBOX_VOLUME")
	}
	m.toolboxMu.Lock()
	defer m.toolboxMu.Unlock()
	run := m.toolboxDocker
	if run == nil {
		run = func(args ...string) ([]byte, error) { return exec.Command("docker", args...).CombinedOutput() }
	}
	out, err := run("image", "inspect", "--format", "{{.Id}}", m.image)
	if err != nil {
		return fmt.Errorf("inspect sandbox image %s: %s: %w", m.image, strings.TrimSpace(string(out)), err)
	}
	id := strings.TrimSpace(string(out))
	if id != "" && id == m.toolboxImageID {
		return nil // checked against this image already
	}
	out, err = run("run", "--rm", "--user", "0", "-v", m.toolboxVol+":/out", "--entrypoint", "sh", m.image,
		"-c", toolboxFillScript, "toolbox-fill", id)
	if err != nil {
		return fmt.Errorf("fill toolbox volume %s: %s: %w", m.toolboxVol, strings.TrimSpace(string(out)), err)
	}
	if strings.Contains(string(out), "TOOLBOX_FILLED") {
		log.Printf("toolbox: volume %s refilled from %s (%s)", m.toolboxVol, m.image, shortImageID(id))
	}
	m.toolboxImageID = id
	return nil
}

func shortImageID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// toolboxFillScript brings the toolbox volume at /out up to date with the
// sandbox image's /opt/agentorbit. $1 is the image id; the volume records
// the image it was filled from in /out/.image-id, so a rebuilt sandbox
// image refills it (and an unchanged one prints TOOLBOX_FRESH and leaves it).
//
// Running sandboxes mount the volume read-only, so the refill never leaves a
// path missing or half-written: the new tree is copied to /out/.next (same
// volume), then each file is renamed over its old copy (atomic; a running
// process keeps the old inode), files the image no longer has are removed,
// and .image-id is written last, so an interrupted refill is redone.
const toolboxFillScript = `set -e
id="$1"; src=` + ToolboxMount + `
if [ -n "$id" ] && [ "$(cat /out/.image-id 2>/dev/null)" = "$id" ] && [ -x /out/entrypoint.sh ] && [ -x /out/bin/opencode ]; then
  echo TOOLBOX_FRESH; exit 0
fi
rm -rf /out/.next; mkdir -p /out/.next; cp -a "$src/." /out/.next/
cd /out/.next
find . -mindepth 1 -type d | while IFS= read -r d; do mkdir -p "/out/$d"; done
find . ! -type d | while IFS= read -r f; do mv -f "$f" "/out/$f"; done
cd /out
find . -path ./.next -prune -o ! -type d ! -name .image-id -print | while IFS= read -r f; do
  [ -e "$src/$f" ] || [ -L "$src/$f" ] || rm -f "$f"
done
rm -rf /out/.next
printf '%s' "$id" > /out/.image-id.tmp && mv -f /out/.image-id.tmp /out/.image-id
echo TOOLBOX_FILLED
`

// pullWithAuth pulls image with a stored registry credential.
func (m *Manager) pullWithAuth(image, secret string) error {
	if m.registryAuth == nil {
		return fmt.Errorf("registry credential %q: no credential source", secret)
	}
	user, pw, err := m.registryAuth(secret)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "agentorbit-docker-config-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), dockerConfigJSON(user, pw, registryHost(image)), 0600); err != nil {
		return err
	}
	if out, err := exec.Command("docker", "--config", dir, "pull", "-q", image).CombinedOutput(); err != nil {
		return fmt.Errorf("pull %s: %s: %w", image, strings.TrimSpace(string(out)), err)
	}
	return nil
}

// setupEnvScript writes the OpenCode config inside a freshly created sandbox.
// Both runtimes run it (followed by agentOverrideScript) inside the container.
const setupEnvScript = `
set -e
mkdir -p /home/agent/.config/opencode /home/agent/output /home/agent/.local/state /home/agent/.local/share

SKILLS_PATH="/home/agent/.templates/${TEMPLATE_ID:-explorer}"

# A private temp file: a fixed /tmp path may belong to root (the toolbox
# entrypoint runs as root in the same container) while this runs as uid 1000.
BASE_CONFIG="$(mktemp /tmp/opencode-base.XXXXXX)"
trap 'rm -f "$BASE_CONFIG"' EXIT
cat > "$BASE_CONFIG" << CONFIG
{
  "\$schema": "https://opencode.ai/config.json",
  "model": "OPENROUTER_MODEL_PLACEHOLDER",
  "permission": {
    "edit": "allow",
    "write": "allow",
    "bash": { "*": "allow" },
    "read": { "*": "deny", "/home/agent/**": "allow", "/workspace/**": "allow" },
    "glob": { "*": "deny", "/home/agent/**": "allow", "/workspace/**": "allow" },
    "grep": { "*": "deny", "/home/agent/**": "allow", "/workspace/**": "allow" },
    "external_directory": { "*": "deny", "/home/agent/**": "allow", "/workspace/**": "allow" },
    "webfetch": "allow",
    "websearch": "allow"
  },
  "provider": {
    "openrouter": {
      "options": {
        "apiKey": "OPENROUTER_API_KEY_PLACEHOLDER",
        "baseURL": "OPENROUTER_BASE_URL_PLACEHOLDER",
        "maxTokens": 3000
      }
    }
  },
  "skills": {
    "paths": ["${SKILLS_PATH}"]
  }
}
CONFIG

TEMPLATE_OVERRIDE="${SKILLS_PATH}/opencode.json"
if [ -f "$TEMPLATE_OVERRIDE" ] && [ "$(stat -c%s "$TEMPLATE_OVERRIDE" 2>/dev/null || stat -f%z "$TEMPLATE_OVERRIDE" 2>/dev/null)" -gt 2 ]; then
  jq -s ".[0] * .[1]" "$BASE_CONFIG" "$TEMPLATE_OVERRIDE" > /home/agent/.config/opencode/opencode.json
else
  cp "$BASE_CONFIG" /home/agent/.config/opencode/opencode.json
fi

if [ -n "$LLM_PROXY_BASE_URL" ]; then
  sed -i "s|OPENROUTER_BASE_URL_PLACEHOLDER|${LLM_PROXY_BASE_URL}|g" /home/agent/.config/opencode/opencode.json
else
  sed -i "s|OPENROUTER_BASE_URL_PLACEHOLDER|${OPENROUTER_BASE_URL:-https://openrouter.ai/api/v1}|g" /home/agent/.config/opencode/opencode.json
fi
sed -i "s|OPENROUTER_API_KEY_PLACEHOLDER|${LLM_PROXY_TOKEN:-${OPENROUTER_API_KEY:-sk-placeholder}}|g" /home/agent/.config/opencode/opencode.json
sed -i "s|OPENROUTER_MODEL_PLACEHOLDER|${OPENROUTER_MODEL:-openrouter/anthropic/claude-haiku-4.5}|g" /home/agent/.config/opencode/opencode.json
set +e
` + workspaceScript + `
set -e
`
