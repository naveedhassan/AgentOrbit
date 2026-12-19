package internal

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DockerTransport is the small seam between RemoteDocker and the network: it
// sends one HTTP request to the remote Docker daemon. The real implementations
// (docker_transport.go) dial over SSH or TLS; tests supply a fake. Credentials
// live only inside a transport, never in RemoteDocker.
type DockerTransport interface {
	Do(req *http.Request) (*http.Response, error)
	// BaseURL is the scheme and authority requests are built against.
	BaseURL() string
}

// RemoteDockerDeps are the orchestrator-wide settings a remote runtime needs.
type RemoteDockerDeps struct {
	Image        string
	Limits       SandboxLimits
	LLMBaseURL   string // upstream model base URL (OPENROUTER_BASE_URL)
	DataRoot     string
	TemplatesDir string // copied into /home/agent/.templates on each new sandbox
	// FactoryTemplatesDir holds compiled factory templates (fv-*); a new
	// sandbox gets its own template's directory from here.
	FactoryTemplatesDir string
	IdentitySecret      []byte
	Tunnel              Tunnel
	AgentConfigFor      func(execID string) AgentConfig
	LookupSandbox       func(container string) (*Sandbox, error)
	// WorkspaceFor says which repo a sandbox clones into /workspace.
	WorkspaceFor func(execID string) WorkspaceSpec
	// SpecFor is a template's runner (nil = default sandbox); MaxLimits caps
	// its size; runner images get ToolboxVolume, filled on the host from the
	// sandbox image at first use; RegistryAuth pulls private images.
	SpecFor       func(templateID string) *SandboxSpec
	MaxLimits     SandboxLimits
	ToolboxVolume string
	RegistryAuth  RegistryAuth
}

// RemoteDocker implements ContainerRuntime over the Docker Engine API of a
// remote daemon. It never shells out and never touches the local Docker.
type RemoteDocker struct {
	host *Host
	tr   DockerTransport
	deps RemoteDockerDeps

	mu    sync.Mutex
	addrs map[string]string // container -> agent address

	toolboxMu      sync.Mutex
	toolboxImageID string // the sandbox image the volume was last checked against
}

func NewRemoteDocker(h *Host, tr DockerTransport, deps RemoteDockerDeps) *RemoteDocker {
	if deps.Tunnel == nil {
		deps.Tunnel = OptionsTunnel{}
	}
	if deps.Limits == (SandboxLimits{}) {
		deps.Limits = DefaultSandboxLimits
	}
	cp := *h
	return &RemoteDocker{host: &cp, tr: tr, deps: deps, addrs: map[string]string{}}
}

const agentPort = "4096/tcp"

// api sends a request and returns the status and (fully read) body.
func (d *RemoteDocker) api(ctx context.Context, method, p string, q url.Values, body io.Reader, ctype string) (int, []byte, error) {
	resp, err := d.do(ctx, method, p, q, body, ctype)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	return resp.StatusCode, b, err
}

func (d *RemoteDocker) do(ctx context.Context, method, p string, q url.Values, body io.Reader, ctype string) (*http.Response, error) {
	u := strings.TrimRight(d.tr.BaseURL(), "/") + p
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	return d.tr.Do(req)
}

func (d *RemoteDocker) jsonCall(ctx context.Context, method, p string, q url.Values, in any, okStatus ...int) ([]byte, int, error) {
	var rd io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, 0, err
		}
		rd = bytes.NewReader(b)
	}
	st, b, err := d.api(ctx, method, p, q, rd, "application/json")
	if err != nil {
		return nil, st, err
	}
	for _, ok := range okStatus {
		if st == ok {
			return b, st, nil
		}
	}
	return b, st, fmt.Errorf("docker %s %s: status %d: %s", method, p, st, dockerMessage(b))
}

func dockerMessage(b []byte) string {
	var m struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &m) == nil && m.Message != "" {
		return m.Message
	}
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// Ping checks the daemon answers.
func (d *RemoteDocker) Ping(ctx context.Context) error {
	st, _, err := d.api(ctx, "GET", "/_ping", nil, nil, "")
	if err != nil {
		return err
	}
	if st != 200 {
		return fmt.Errorf("docker ping: status %d", st)
	}
	return nil
}

func parseMemory(s string) int64 {
	s = strings.ToLower(strings.TrimSpace(s))
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "g"):
		mult, s = 1<<30, strings.TrimSuffix(s, "g")
	case strings.HasSuffix(s, "m"):
		mult, s = 1<<20, strings.TrimSuffix(s, "m")
	case strings.HasSuffix(s, "k"):
		mult, s = 1<<10, strings.TrimSuffix(s, "k")
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return int64(n * float64(mult))
}

// identityToken is the token this host's sandbox `name` presents to the proxies.
func (d *RemoteDocker) identityToken(name string) string {
	return MakeIdentityToken(d.deps.IdentitySecret, d.host.ID, name)
}

func (d *RemoteDocker) createContainer(ctx context.Context, name, sandboxPassword, execID, templateID string, suspended bool) (string, string, error) {
	if len(d.deps.IdentitySecret) == 0 {
		return "", "", errors.New("remote hosts need CREDENTIAL_MASTER_KEY (sandbox identity tokens)")
	}
	if d.host.Options.BindIP == "" {
		return "", "", fmt.Errorf("host %s: %s", d.host.Name, errBindIPRequired)
	}
	ep, err := d.deps.Tunnel.Endpoint(ctx, d.host)
	if err != nil {
		return "", "", err
	}
	if d.ContainerExists(name) {
		d.ForceRemoveContainer(name)
	}
	token := d.identityToken(name)
	env := []string{
		"OPENROUTER_BASE_URL=" + d.deps.LLMBaseURL,
		"OPENCODE_SERVER_PASSWORD=" + sandboxPassword,
		"LLM_PROXY_TOKEN=" + LLMProxyToken(sandboxPassword),
		"TEMPLATE_ID=" + templateID,
		"SANDBOX_IDENTITY_TOKEN=" + token,
		"SANDBOX_IDENTITY_HEADER=" + IdentityTokenHeader,
		"LLM_PROXY_BASE_URL=" + ep.OrchestratorURL + "/llm-proxy/openrouter",
		"ORCHESTRATOR_BASE_URL=" + ep.OrchestratorURL,
	}
	if d.deps.AgentConfigFor != nil && execID != "" {
		env = append(env, agentOverrideEnv(d.deps.AgentConfigFor(execID))...)
	}
	if d.deps.WorkspaceFor != nil && execID != "" {
		env = append(env, d.deps.WorkspaceFor(execID).env(ep.OrchestratorURL)...)
	}
	if ep.EgressProxyURL != "" {
		// The token rides in the proxy URL's password so the egress proxy can
		// identify the sandbox from Proxy-Authorization.
		pu, err := url.Parse(ep.EgressProxyURL)
		if err != nil {
			return "", "", fmt.Errorf("egress proxy url: %w", err)
		}
		pu.User = url.UserPassword("sandbox", token)
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			env = append(env, k+"="+pu.String())
		}
		// The orchestrator (LLM, MCP and git proxies) is reached directly.
		noProxy := "localhost,127.0.0.1"
		if ou, err := url.Parse(ep.OrchestratorURL); err == nil && ou.Hostname() != "" {
			noProxy += "," + ou.Hostname()
		}
		env = append(env, "NO_PROXY="+noProxy, "no_proxy="+noProxy)
	}
	image := d.deps.Image
	if d.host.Options.Image != "" {
		image = d.host.Options.Image
	}
	var spec *SandboxSpec
	if d.deps.SpecFor != nil {
		spec = d.deps.SpecFor(templateID)
	}
	run := resolveSandbox(spec, image, d.deps.Limits, d.deps.MaxLimits, execID != "")
	env = append(env, run.Env...)
	if run.Toolbox {
		if err := d.ensureToolbox(ctx, image); err != nil {
			return "", "", err
		}
	}
	if run.Image != image || run.RegistrySecret != "" {
		if err := d.ensureImage(ctx, run.Image, run.RegistrySecret); err != nil {
			return "", "", err
		}
	}
	hostCfg := map[string]any{
		"PidsLimit":     run.Limits.PidsLimit,
		"RestartPolicy": map[string]any{"Name": "no"},
		"PortBindings":  map[string]any{agentPort: []map[string]string{{"HostIp": d.host.Options.BindIP, "HostPort": ""}}},
	}
	if execID != "" {
		// A named volume per execution on this host: it outlives the
		// container, and resumes are placed on the same host.
		key := execID
		if d.deps.WorkspaceFor != nil {
			key = d.deps.WorkspaceFor(execID).keyFor(execID)
		}
		hostCfg["Mounts"] = []map[string]any{{"Type": "volume", "Source": WorkspaceVolumeName(key), "Target": WorkspaceMount}}
	}
	if run.Toolbox {
		mounts, _ := hostCfg["Mounts"].([]map[string]any)
		hostCfg["Mounts"] = append(mounts, map[string]any{"Type": "volume", "Source": d.toolboxVolume(), "Target": ToolboxMount, "ReadOnly": true})
	}
	if m := parseMemory(run.Limits.Memory); m > 0 {
		hostCfg["Memory"] = m
	}
	if c, err := strconv.ParseFloat(run.Limits.CPUs, 64); err == nil && c > 0 {
		hostCfg["NanoCpus"] = int64(c * 1e9)
	}
	body := map[string]any{
		"Image":        run.Image,
		"Env":          env,
		"Labels":       map[string]string{"agentorbit.exec": execID, "agentorbit.host": d.host.ID},
		"ExposedPorts": map[string]any{agentPort: map[string]any{}},
		"HostConfig":   hostCfg,
	}
	if run.Toolbox {
		body["User"] = "0"
		body["Entrypoint"] = []string{toolboxEntrypoint}
	}
	if suspended {
		body["Cmd"] = []string{"sleep", "infinity"}
	}
	out, _, err := d.jsonCall(ctx, "POST", "/containers/create", url.Values{"name": {name}}, body, 201)
	if err != nil {
		return "", "", fmt.Errorf("create container: %w", err)
	}
	var created struct{ Id string }
	json.Unmarshal(out, &created)
	if created.Id == "" {
		return "", "", errors.New("create container: no id returned")
	}
	if _, _, err := d.jsonCall(ctx, "POST", "/containers/"+created.Id+"/start", nil, nil, 204, 304); err != nil {
		d.ForceRemoveContainer(created.Id)
		return "", "", fmt.Errorf("start container: %w", err)
	}
	if d.deps.TemplatesDir != "" {
		if err := d.CopyIn(ctx, created.Id, d.deps.TemplatesDir+"/.", "/home/agent/.templates"); err != nil {
			d.ForceRemoveContainer(created.Id)
			return "", "", fmt.Errorf("copy templates: %w", err)
		}
	}
	if d.deps.FactoryTemplatesDir != "" && isFactoryTemplate(templateID) {
		src := filepath.Join(d.deps.FactoryTemplatesDir, templateID)
		if err := d.CopyIn(ctx, created.Id, src+"/.", "/home/agent/.templates/"+templateID); err != nil {
			d.ForceRemoveContainer(created.Id)
			return "", "", fmt.Errorf("copy factory template: %w", err)
		}
	}
	addr, aerr := d.resolveAddr(ctx, created.Id)
	if aerr == nil {
		d.mu.Lock()
		d.addrs[name], d.addrs[created.Id] = addr, addr
		d.mu.Unlock()
	}
	return created.Id, "", nil
}

func (d *RemoteDocker) CreateContainer(name, pw, execID, templateID string, _ []string) (string, string, error) {
	return d.createContainer(context.Background(), name, pw, execID, templateID, false)
}

// SelfStarting reports whether templateID runs a runner image (see ContainerRuntime).
func (d *RemoteDocker) SelfStarting(execID, templateID string) bool {
	image := d.deps.Image
	if d.host.Options.Image != "" {
		image = d.host.Options.Image
	}
	var spec *SandboxSpec
	if d.deps.SpecFor != nil {
		spec = d.deps.SpecFor(templateID)
	}
	return resolveSandbox(spec, image, d.deps.Limits, d.deps.MaxLimits, execID != "").Toolbox
}

func (d *RemoteDocker) CreateContainerSuspended(name, pw, execID, templateID string, _ []string) (string, string, error) {
	return d.createContainer(context.Background(), name, pw, execID, templateID, true)
}

type inspectInfo struct {
	State struct {
		Running bool
		Paused  bool
	}
	NetworkSettings struct {
		Ports map[string][]struct{ HostIp, HostPort string }
	}
}

func (d *RemoteDocker) inspect(ctx context.Context, id string) (*inspectInfo, error) {
	b, st, err := d.jsonCall(ctx, "GET", "/containers/"+url.PathEscape(id)+"/json", nil, nil, 200, 404)
	if err != nil {
		return nil, err
	}
	if st == 404 {
		return nil, nil
	}
	var info inspectInfo
	if err := json.Unmarshal(b, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

func (d *RemoteDocker) resolveAddr(ctx context.Context, id string) (string, error) {
	info, err := d.inspect(ctx, id)
	if err != nil {
		return "", err
	}
	if info == nil {
		return "", fmt.Errorf("container %s not found on host %s", id, d.host.Name)
	}
	binds := info.NetworkSettings.Ports[agentPort]
	if len(binds) == 0 || binds[0].HostPort == "" {
		return "", fmt.Errorf("container %s publishes no agent port", id)
	}
	u, _ := url.Parse(d.host.Endpoint)
	host := ""
	if u != nil {
		host = u.Hostname()
	}
	if host == "" {
		return "", errors.New("host endpoint has no hostname")
	}
	return host + ":" + binds[0].HostPort, nil
}

// AgentAddr is the host's address and the published port of the agent.
func (d *RemoteDocker) AgentAddr(id string) (string, error) {
	d.mu.Lock()
	a, ok := d.addrs[id]
	d.mu.Unlock()
	if ok {
		return a, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	a, err := d.resolveAddr(ctx, id)
	if err != nil {
		return "", err
	}
	d.mu.Lock()
	d.addrs[id] = a
	d.mu.Unlock()
	return a, nil
}

func (d *RemoteDocker) forget(id string) {
	d.mu.Lock()
	delete(d.addrs, id)
	d.mu.Unlock()
}

func (d *RemoteDocker) StopContainer(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// Output files are written to the host's disk, not a shared volume: bring
	// them home before the container goes away (best effort).
	d.collectOutput(ctx, id)
	_, _, err := d.jsonCall(ctx, "POST", "/containers/"+url.PathEscape(id)+"/stop", url.Values{"t": {"10"}}, nil, 204, 304, 404)
	d.forget(id)
	d.jsonCall(ctx, "DELETE", "/containers/"+url.PathEscape(id), url.Values{"force": {"1"}}, nil, 204, 404)
	if err != nil {
		return fmt.Errorf("docker stop: %w", err)
	}
	return nil
}

func (d *RemoteDocker) collectOutput(ctx context.Context, name string) {
	if d.deps.DataRoot == "" {
		return
	}
	execID := ""
	for _, p := range []string{"sb-", "sc-"} {
		if strings.HasPrefix(name, p) {
			execID = strings.TrimPrefix(name, p)
		}
	}
	if execID == "" || strings.ContainsAny(execID, `/\.`) {
		return
	}
	dst := filepath.Join(d.deps.DataRoot, "artifacts", execID)
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return
	}
	if err := d.CopyOut(ctx, name, "/home/agent/output/.", dst); err != nil {
		log.Printf("remote docker %s: collect output of %s: %v", d.host.Name, name, err)
	}
}

func (d *RemoteDocker) ForceRemoveContainer(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d.forget(id)
	_, _, err := d.jsonCall(ctx, "DELETE", "/containers/"+url.PathEscape(id), url.Values{"force": {"1"}}, nil, 204, 404)
	if err != nil {
		return fmt.Errorf("docker rm: %w", err)
	}
	return nil
}

func (d *RemoteDocker) toolboxVolume() string {
	if d.deps.ToolboxVolume != "" {
		return d.deps.ToolboxVolume
	}
	return "agentorbit_toolbox"
}

// ensureToolbox brings the host's toolbox volume up to date with its sandbox
// image: filled when empty, refilled when the image was rebuilt (the volume
// records the image id it was filled from). It runs once per image id.
func (d *RemoteDocker) ensureToolbox(ctx context.Context, sandboxImage string) error {
	vol := d.toolboxVolume()
	d.toolboxMu.Lock()
	defer d.toolboxMu.Unlock()
	// An unknown id (image not inspectable) always runs the fill, which then
	// refills; creating the fill container reports a missing image.
	var img struct{ Id string }
	if ib, st, err := d.jsonCall(ctx, "GET", "/images/"+sandboxImage+"/json", nil, nil, 200, 404); err != nil {
		return fmt.Errorf("inspect sandbox image: %w", err)
	} else if st == 200 {
		json.Unmarshal(ib, &img)
	}
	if img.Id != "" && img.Id == d.toolboxImageID {
		return nil
	}
	body := map[string]any{
		"Image": sandboxImage, "User": "0", "Entrypoint": []string{"sh", "-c"}, "Cmd": []string{toolboxFillScript, "toolbox-fill", img.Id},
		"HostConfig": map[string]any{"Mounts": []map[string]any{{"Type": "volume", "Source": vol, "Target": "/out"}}},
	}
	out, _, err := d.jsonCall(ctx, "POST", "/containers/create", url.Values{"name": {"agentorbit-toolbox-fill"}}, body, 201)
	if err != nil {
		return fmt.Errorf("fill toolbox: %w", err)
	}
	var created struct{ Id string }
	json.Unmarshal(out, &created)
	defer d.jsonCall(context.Background(), "DELETE", "/containers/"+url.PathEscape(created.Id), url.Values{"force": {"1"}}, nil, 204, 404)
	if _, _, err := d.jsonCall(ctx, "POST", "/containers/"+created.Id+"/start", nil, nil, 204, 304); err != nil {
		return fmt.Errorf("fill toolbox: %w", err)
	}
	wb, _, err := d.jsonCall(ctx, "POST", "/containers/"+created.Id+"/wait", nil, nil, 200)
	if err != nil {
		return fmt.Errorf("fill toolbox: %w", err)
	}
	var w struct{ StatusCode int }
	json.Unmarshal(wb, &w)
	if w.StatusCode != 0 {
		return fmt.Errorf("fill toolbox volume %s: exit %d", vol, w.StatusCode)
	}
	d.toolboxImageID = img.Id
	return nil
}

// ensureImage pulls image on the host when it is missing, or always when it
// needs registry credentials (so a changed tag is picked up).
func (d *RemoteDocker) ensureImage(ctx context.Context, image, secret string) error {
	if secret == "" {
		if _, st, err := d.jsonCall(ctx, "GET", "/images/"+image+"/json", nil, nil, 200, 404); err == nil && st == 200 {
			return nil
		}
	}
	u := strings.TrimRight(d.tr.BaseURL(), "/") + "/images/create?" + url.Values{"fromImage": {image}}.Encode()
	req, err := http.NewRequestWithContext(ctx, "POST", u, nil)
	if err != nil {
		return err
	}
	if secret != "" {
		if d.deps.RegistryAuth == nil {
			return fmt.Errorf("registry credential %q: no credential source", secret)
		}
		user, pw, err := d.deps.RegistryAuth(secret)
		if err != nil {
			return err
		}
		req.Header.Set("X-Registry-Auth", registryAuthHeader(user, pw, registryHost(image)))
	}
	resp, err := d.tr.Do(req)
	if err != nil {
		return fmt.Errorf("pull %s: %w", image, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != 200 {
		return fmt.Errorf("pull %s: status %d: %s", image, resp.StatusCode, dockerMessage(b))
	}
	// Errors arrive in the progress stream.
	dec := json.NewDecoder(bytes.NewReader(b))
	for {
		var m struct{ Error string }
		if dec.Decode(&m) != nil {
			break
		}
		if m.Error != "" {
			return fmt.Errorf("pull %s: %s", image, m.Error)
		}
	}
	return nil
}

// ContainerExit reports whether a container has exited, its code and output tail.
func (d *RemoteDocker) ContainerExit(id string) (bool, int, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	b, st, err := d.jsonCall(ctx, "GET", "/containers/"+url.PathEscape(id)+"/json", nil, nil, 200, 404)
	if err != nil || st != 200 {
		return false, 0, ""
	}
	var info struct {
		State struct {
			Status   string
			ExitCode int
		}
	}
	json.Unmarshal(b, &info)
	if info.State.Status != "exited" && info.State.Status != "dead" {
		return false, 0, ""
	}
	_, logs, _ := d.api(ctx, "GET", "/containers/"+url.PathEscape(id)+"/logs", url.Values{"stdout": {"1"}, "stderr": {"1"}, "tail": {"20"}}, nil, "")
	return true, info.State.ExitCode, string(demux(logs))
}

// RemoveWorkspace deletes a workspace volume (by key) on this host.
func (d *RemoteDocker) RemoveWorkspace(key string) error {
	execID := key
	if execID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, _, err := d.jsonCall(ctx, "DELETE", "/volumes/"+url.PathEscape(WorkspaceVolumeName(execID)), url.Values{"force": {"1"}}, nil, 204, 404); err != nil {
		return fmt.Errorf("docker volume rm: %w", err)
	}
	return nil
}

func (d *RemoteDocker) IsRunning(id string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	info, err := d.inspect(ctx, id)
	return err == nil && info != nil && info.State.Running
}

func (d *RemoteDocker) ContainerExists(id string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	info, err := d.inspect(ctx, id)
	return err == nil && info != nil
}

func (d *RemoteDocker) PauseContainer(id string) error {
	_, _, err := d.jsonCall(context.Background(), "POST", "/containers/"+url.PathEscape(id)+"/pause", nil, nil, 204)
	return err
}

func (d *RemoteDocker) UnpauseContainer(id string) error {
	_, _, err := d.jsonCall(context.Background(), "POST", "/containers/"+url.PathEscape(id)+"/unpause", nil, nil, 204)
	return err
}

// ---- exec ----

// demux splits Docker's multiplexed (non-TTY) stream into its payload.
func demux(b []byte) []byte {
	var out bytes.Buffer
	for len(b) >= 8 {
		n := int(binary.BigEndian.Uint32(b[4:8]))
		b = b[8:]
		if n > len(b) {
			n = len(b)
		}
		out.Write(b[:n])
		b = b[n:]
	}
	return out.Bytes()
}

func (d *RemoteDocker) execRun(ctx context.Context, id string, cmd []string, user string, detach bool) ([]byte, error) {
	spec := map[string]any{"Cmd": cmd, "AttachStdout": !detach, "AttachStderr": !detach}
	if user != "" {
		spec["User"] = user
	}
	out, _, err := d.jsonCall(ctx, "POST", "/containers/"+url.PathEscape(id)+"/exec", nil, spec, 201)
	if err != nil {
		return nil, err
	}
	var created struct{ Id string }
	json.Unmarshal(out, &created)
	if created.Id == "" {
		return nil, errors.New("exec: no id returned")
	}
	if detach {
		_, _, err := d.jsonCall(ctx, "POST", "/exec/"+created.Id+"/start", nil, map[string]any{"Detach": true}, 200)
		return nil, err
	}
	st, raw, err := d.api(ctx, "POST", "/exec/"+created.Id+"/start", nil,
		strings.NewReader(`{"Detach":false,"Tty":false}`), "application/json")
	if err != nil {
		return nil, err
	}
	if st != 200 {
		return nil, fmt.Errorf("exec start: status %d: %s", st, dockerMessage(raw))
	}
	output := demux(raw)
	ib, _, err := d.jsonCall(ctx, "GET", "/exec/"+created.Id+"/json", nil, nil, 200)
	if err != nil {
		return output, err
	}
	var res struct{ ExitCode int }
	json.Unmarshal(ib, &res)
	if res.ExitCode != 0 {
		return output, fmt.Errorf("exit status %d", res.ExitCode)
	}
	return output, nil
}

// Exec runs cmd in the container. Stdin is delivered by writing it to a
// temporary file in the container and redirecting it, since the Engine API's
// attach would need a hijacked connection.
func (d *RemoteDocker) Exec(ctx context.Context, id string, cmd []string, opts ExecOpts) ([]byte, error) {
	if opts.Stdin != nil {
		data, err := io.ReadAll(io.LimitReader(opts.Stdin, 16<<20))
		if err != nil {
			return nil, err
		}
		var rnd [8]byte
		rand.Read(rnd[:])
		name := ".ao-stdin-" + hex.EncodeToString(rnd[:])
		if err := d.putFile(ctx, id, "/tmp", name, data, 0o600); err != nil {
			return nil, err
		}
		cmd = append([]string{"sh", "-c", `F="$1"; shift; "$@" < "$F"; rc=$?; rm -f "$F"; exit $rc`, "sh", "/tmp/" + name}, cmd...)
	}
	return d.execRun(ctx, id, cmd, opts.User, false)
}

// SetupEnvironment writes the OpenCode config in the container.
func (d *RemoteDocker) SetupEnvironment(ctx context.Context, name string, cfg AgentConfig) error {
	cmd := []string{"env"}
	cmd = append(cmd, agentOverrideEnv(cfg)...)
	cmd = append(cmd, "bash", "-c", agentExecPrelude+setupEnvScript+agentOverrideScript)
	if out, err := d.execRun(ctx, name, cmd, AgentUID, false); err != nil {
		return fmt.Errorf("setup container env: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

// StartAgent launches the OpenCode web server detached.
func (d *RemoteDocker) StartAgent(ctx context.Context, name string) error {
	if _, err := d.execRun(ctx, name, startAgentCmd, AgentUID, true); err != nil {
		return fmt.Errorf("start opencode: %w", err)
	}
	return nil
}

func (d *RemoteDocker) PreserveSession(ctx context.Context, ex *Execution, name, dataRoot string) error {
	return preserveSession(ctx, d, ex, name, dataRoot)
}

func (d *RemoteDocker) RestoreSession(ctx context.Context, ex *Execution, name, dataRoot string) error {
	return restoreSession(ctx, d, ex, name, dataRoot)
}

// ---- copy (Engine archive API) ----

func (d *RemoteDocker) putTar(ctx context.Context, id, dir string, tarData io.Reader) error {
	st, b, err := d.api(ctx, "PUT", "/containers/"+url.PathEscape(id)+"/archive", url.Values{"path": {dir}}, tarData, "application/x-tar")
	if err != nil {
		return err
	}
	if st != 200 {
		return fmt.Errorf("docker cp in: status %d: %s", st, dockerMessage(b))
	}
	return nil
}

func (d *RemoteDocker) putFile(ctx context.Context, id, dir, name string, data []byte, mode int64) error {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	tw.Write(data)
	tw.Close()
	return d.putTar(ctx, id, dir, &buf)
}

// tarDir writes the regular files and directories under root into tw, naming
// them prefix/rel (symlinks and special files are skipped).
func tarDir(tw *tar.Writer, root, prefix string) error {
	return filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		name := path.Join(prefix, filepath.ToSlash(rel))
		if rel == "." {
			if prefix == "" || prefix == "." {
				return nil
			}
			name = prefix
		}
		switch {
		case info.IsDir():
			return tw.WriteHeader(&tar.Header{Name: name + "/", Mode: int64(info.Mode().Perm()), Typeflag: tar.TypeDir})
		case info.Mode().IsRegular():
			if err := tw.WriteHeader(&tar.Header{Name: name, Mode: int64(info.Mode().Perm()), Size: info.Size(), Typeflag: tar.TypeReg}); err != nil {
				return err
			}
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = io.Copy(tw, f)
			return err
		}
		return nil
	})
}

// CopyIn copies hostSrc into the container. "dir/." copies the directory's
// contents into ctrDst (a directory); a file or directory without the suffix is
// written at the path ctrDst.
func (d *RemoteDocker) CopyIn(ctx context.Context, id, hostSrc, ctrDst string) error {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	dstDir := path.Clean(ctrDst)
	if strings.HasSuffix(hostSrc, "/.") {
		if err := tarDir(tw, strings.TrimSuffix(hostSrc, "/."), ""); err != nil {
			return fmt.Errorf("docker cp in: %w", err)
		}
	} else {
		if strings.HasSuffix(ctrDst, "/") {
			dstDir = path.Clean(ctrDst)
			if err := tarDir(tw, hostSrc, filepath.Base(hostSrc)); err != nil {
				return fmt.Errorf("docker cp in: %w", err)
			}
		} else {
			dstDir = path.Dir(ctrDst)
			if err := tarDir(tw, hostSrc, path.Base(ctrDst)); err != nil {
				return fmt.Errorf("docker cp in: %w", err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	// The daemon refuses an archive path that does not exist yet.
	if dstDir != "/" {
		d.execRun(ctx, id, []string{"mkdir", "-p", dstDir}, "0", false)
	}
	return d.putTar(ctx, id, dstDir, &buf)
}

// safeJoin joins an archive entry name under root, refusing escapes.
func safeJoin(root, name string) (string, bool) {
	clean := path.Clean("/" + filepath.ToSlash(name))
	if clean == "/" {
		return root, true
	}
	p := filepath.Join(root, filepath.FromSlash(clean[1:]))
	if p != root && !strings.HasPrefix(p, root+string(os.PathSeparator)) {
		return "", false
	}
	return p, true
}

func hasDotDot(name string) bool {
	for _, c := range strings.Split(filepath.ToSlash(name), "/") {
		if c == ".." {
			return true
		}
	}
	return false
}

// extractTar unpacks only regular files and directories (a sandbox controls
// the archive, so links and device nodes are dropped and names cannot escape
// dst). stripFirst removes the leading path component.
func extractTar(r io.Reader, dst string, stripFirst bool) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		raw := h.Name
		if strings.HasPrefix(raw, "/") || hasDotDot(raw) {
			continue
		}
		name := strings.TrimPrefix(raw, "./")
		// A daemon rebases "dir/." archives onto "./"; one that names the
		// directory itself ("output/x") has that first component removed.
		if stripFirst && !strings.HasPrefix(raw, "./") && raw != "." {
			if i := strings.Index(name, "/"); i >= 0 {
				name = name[i+1:]
			} else {
				name = ""
			}
		}
		if strings.HasPrefix(path.Clean("/"+name), "/..") || strings.Contains(name, "../") || name == ".." {
			continue
		}
		target, ok := safeJoin(dst, name)
		if !ok {
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			os.MkdirAll(target, 0o755)
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(h.Mode&0o777)|0o600)
			if err != nil {
				return err
			}
			_, cerr := io.Copy(f, io.LimitReader(tr, 1<<30))
			f.Close()
			if cerr != nil {
				return cerr
			}
		}
	}
}

// CopyOut copies a container path to the host. "dir/." copies the directory's
// contents into hostDst; otherwise hostDst is the destination directory that
// receives the named entry.
func (d *RemoteDocker) CopyOut(ctx context.Context, id, ctrSrc, hostDst string) error {
	resp, err := d.do(ctx, "GET", "/containers/"+url.PathEscape(id)+"/archive", url.Values{"path": {ctrSrc}}, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("docker cp out: status %d: %s", resp.StatusCode, dockerMessage(b))
	}
	strip := strings.HasSuffix(ctrSrc, "/.")
	return extractTar(resp.Body, hostDst, strip)
}

// ---- identity ----

// Identify verifies a sandbox identity token. The source address of a request
// from a remote host (or its tunnel) is not an identity, so an empty token never
// identifies anything here.
func (d *RemoteDocker) Identify(_, token string) (SandboxRef, bool) {
	if token == "" || len(d.deps.IdentitySecret) == 0 || d.deps.LookupSandbox == nil {
		return SandboxRef{}, false
	}
	name, ok := ParseIdentityToken(d.deps.IdentitySecret, d.host.ID, token)
	if !ok {
		return SandboxRef{}, false
	}
	sb, err := d.deps.LookupSandbox(name)
	if err != nil || sb == nil {
		return SandboxRef{}, false
	}
	return SandboxRef{ID: sb.ID, ContainerID: sb.ContainerID, TemplateID: sb.TemplateID}, true
}

// ---- build and list ----

func (d *RemoteDocker) BuildImage(tag, dir string) error {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tarDir(tw, dir, ""); err != nil {
		return fmt.Errorf("docker build: %w", err)
	}
	tw.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	st, b, err := d.api(ctx, "POST", "/build", url.Values{"t": {tag}, "rm": {"1"}}, &buf, "application/x-tar")
	if err != nil {
		return err
	}
	if st != 200 {
		return fmt.Errorf("docker build: status %d: %s", st, dockerMessage(b))
	}
	for _, line := range bytes.Split(b, []byte("\n")) {
		var m struct{ Error string }
		if json.Unmarshal(line, &m) == nil && m.Error != "" {
			return fmt.Errorf("docker build: %s", m.Error)
		}
	}
	return nil
}

func (d *RemoteDocker) ListContainers(prefixes ...string) ([]DockerContainer, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	b, _, err := d.jsonCall(ctx, "GET", "/containers/json", url.Values{"all": {"1"}}, nil, 200)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Names []string
		State string
	}
	if err := json.Unmarshal(b, &rows); err != nil {
		return nil, err
	}
	var out []DockerContainer
	for _, r := range rows {
		if len(r.Names) == 0 {
			continue
		}
		name := strings.TrimPrefix(r.Names[0], "/")
		match := false
		for _, p := range prefixes {
			match = match || strings.HasPrefix(name, p)
		}
		if !match {
			continue
		}
		status := "exited"
		switch r.State {
		case "running":
			status = "running"
		case "paused":
			status = "paused"
		}
		out = append(out, DockerContainer{Name: name, Status: status})
	}
	return out, nil
}

var (
	_ ContainerRuntime = (*RemoteDocker)(nil)
	_ Pinger           = (*RemoteDocker)(nil)
)
