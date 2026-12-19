package internal

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// This file is the runtime-agnostic host layer: a registry of hosts, a
// scheduler that picks one, and a ContainerRuntime that routes every call to
// the runtime of the host an execution was placed on. Nothing here knows about
// Docker; RemoteDocker (remote_docker.go) is one implementation a RuntimeFactory
// may return, and a Kubernetes runtime would be another.

// ErrInvalidHost marks a host definition that fails validation.
var ErrInvalidHost = errors.New("invalid host")

var (
	// ErrNoCapacity means every matching host is full (or the global limit is
	// reached): the execution waits in the queue.
	ErrNoCapacity = errors.New("no host has free capacity")
	// ErrNoMatchingHost means no active host carries the requested labels.
	ErrNoMatchingHost = errors.New("no active host matches the requested labels")
)

const settingGlobalLimit = "global_limit"

var labelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,62}$`)

func validateHostLabels(m map[string]string) error {
	if len(m) > 20 {
		return errors.New("at most 20 labels")
	}
	for k, v := range m {
		if !labelRe.MatchString(k) {
			return fmt.Errorf("label key %q is not valid", k)
		}
		if v != "" && !labelRe.MatchString(v) {
			return fmt.Errorf("label value %q is not valid", v)
		}
	}
	return nil
}

func hostURLField(name, raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return fmt.Errorf("%w: %s must be an absolute http(s) URL without credentials", ErrInvalidHost, name)
	}
	return nil
}

// ValidateHost checks a host definition. It refuses endpoints that embed a
// password and options that look like URLs but are not.
// errBindIPRequired explains why a remote host must pin its agent port.
const errBindIPRequired = "set options.bind_ip to a private or VPN address of that machine; the agent port carries the agent password in plain HTTP. " +
	"(options.allow_workstreams is off by default: a remote host has no shared folder, so enabling it means workstream agents there work without one)"

func ValidateHost(h *Host) error {
	h.Name = strings.TrimSpace(h.Name)
	if h.Name == "" || len(h.Name) > 64 {
		return fmt.Errorf("%w: name must be 1 to 64 characters", ErrInvalidHost)
	}
	switch h.Status {
	case HostActive, HostDraining, HostDisabled, HostOffline:
	default:
		return fmt.Errorf("%w: status must be active, draining or disabled", ErrInvalidHost)
	}
	if h.Capacity < 0 {
		return fmt.Errorf("%w: capacity must not be negative", ErrInvalidHost)
	}
	if err := validateHostLabels(h.Labels); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidHost, err)
	}
	for name, v := range map[string]string{"options.proxy_url": h.Options.ProxyURL, "options.egress_proxy_url": h.Options.EgressProxyURL} {
		if err := hostURLField(name, v); err != nil {
			return err
		}
	}
	if h.Options.BindIP != "" && net.ParseIP(h.Options.BindIP) == nil {
		return fmt.Errorf("%w: options.bind_ip must be an IP address", ErrInvalidHost)
	}
	switch h.Kind {
	case HostKindLocal:
		return nil
	case HostKindDockerSSH, HostKindDockerTLS:
		if h.Capacity < 1 {
			return fmt.Errorf("%w: a remote host needs a capacity of at least 1", ErrInvalidHost)
		}
		if h.Options.BindIP == "" {
			return fmt.Errorf("%w: %s", ErrInvalidHost, errBindIPRequired)
		}
		u, err := url.Parse(h.Endpoint)
		want := map[string][]string{HostKindDockerSSH: {"ssh"}, HostKindDockerTLS: {"tcp", "https"}}[h.Kind]
		ok := false
		for _, s := range want {
			ok = ok || (err == nil && u.Scheme == s)
		}
		if !ok || u.Hostname() == "" {
			return fmt.Errorf("%w: endpoint for %s must look like %s://host[:port]", ErrInvalidHost, h.Kind, want[0])
		}
		if u.User != nil {
			if _, hasPw := u.User.Password(); hasPw {
				return fmt.Errorf("%w: the endpoint must not contain a password; send credentials as the credential field", ErrInvalidHost)
			}
			if h.Kind == HostKindDockerTLS {
				return fmt.Errorf("%w: a TLS endpoint takes no user", ErrInvalidHost)
			}
		}
		if h.Kind == HostKindDockerSSH && (u.User == nil || u.User.Username() == "") {
			return fmt.Errorf("%w: an ssh endpoint needs a user (ssh://user@host)", ErrInvalidHost)
		}
		if p := u.Port(); p != "" {
			if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
				return fmt.Errorf("%w: bad port", ErrInvalidHost)
			}
		}
		return nil
	}
	return fmt.Errorf("%w: kind must be docker-ssh or docker-tls", ErrInvalidHost)
}

// ---- identity tokens ----

// HostIdentitySecret derives the key sandbox identity tokens are signed with
// from the credential master key, so it needs no storage and survives restarts.
func HostIdentitySecret(masterKey []byte) []byte {
	mac := hmac.New(sha256.New, masterKey)
	mac.Write([]byte("agentorbit/host-identity/v1"))
	return mac.Sum(nil)
}

// IdentityTokenHeader carries a sandbox identity token on proxy requests from
// sandboxes whose source address says nothing (remote hosts, tunnels).
const IdentityTokenHeader = "X-Sandbox-Token"

// MakeIdentityToken issues the token for a container on a host. It is passed to
// the sandbox as an environment variable at creation, never baked into an image.
func MakeIdentityToken(secret []byte, hostID, container string) string {
	return "ao1." + container + "." + identityMAC(secret, hostID, container)
}

func identityMAC(secret []byte, hostID, container string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(hostID))
	mac.Write([]byte{0})
	mac.Write([]byte(container))
	return hex.EncodeToString(mac.Sum(nil))
}

// ParseIdentityToken verifies a token for a host and returns its container name.
func ParseIdentityToken(secret []byte, hostID, token string) (container string, ok bool) {
	if !strings.HasPrefix(token, "ao1.") {
		return "", false
	}
	rest := token[len("ao1."):]
	i := strings.LastIndex(rest, ".")
	if i <= 0 {
		return "", false
	}
	container, sig := rest[:i], rest[i+1:]
	want := identityMAC(secret, hostID, container)
	if !hmac.Equal([]byte(sig), []byte(want)) {
		return "", false
	}
	return container, true
}

// ---- tunnel ----

// TunnelEndpoint is how sandboxes on a host reach the orchestrator's proxies.
type TunnelEndpoint struct {
	OrchestratorURL string // base URL of the orchestrator (llm-proxy, git-proxy, mcp-proxy)
	EgressProxyURL  string // forward proxy for outbound web access; may be empty
}

// Tunnel provides the return path for proxy traffic from a remote host: the
// sandbox's requests must reach the orchestrator, which cannot be dialed from
// outside the orchestrator's Docker network. Requests arriving through a tunnel
// carry the sandbox identity token instead of a meaningful source IP.
type Tunnel interface {
	Endpoint(ctx context.Context, h *Host) (TunnelEndpoint, error)
	Close(hostID string) error
}

// ErrTunnelUnavailable is returned by tunnel kinds that are placeholders.
var ErrTunnelUnavailable = errors.New("tunnel not available")

// OptionsTunnel is the working implementation: the operator makes the
// orchestrator reachable from the host (VPN, WireGuard, a reverse proxy, a
// published port) and records that URL in the host's options.proxy_url.
type OptionsTunnel struct{}

func (OptionsTunnel) Endpoint(_ context.Context, h *Host) (TunnelEndpoint, error) {
	if h.Options.ProxyURL == "" {
		return TunnelEndpoint{}, fmt.Errorf("host %q has no options.proxy_url: sandboxes there could not reach the orchestrator", h.Name)
	}
	return TunnelEndpoint{OrchestratorURL: strings.TrimRight(h.Options.ProxyURL, "/"), EgressProxyURL: h.Options.EgressProxyURL}, nil
}
func (OptionsTunnel) Close(string) error { return nil }

// SSHReverseTunnel is a documented placeholder. The intended design is an SSH
// reverse forward (ssh -R) from the host to the orchestrator's listener, with
// the remote end bound where sandbox containers can reach it (GatewayPorts and
// the docker bridge gateway). It needs a real sshd to test, so it is not built:
// Endpoint always returns ErrTunnelUnavailable. Use OptionsTunnel meanwhile.
type SSHReverseTunnel struct{}

func (SSHReverseTunnel) Endpoint(context.Context, *Host) (TunnelEndpoint, error) {
	return TunnelEndpoint{}, fmt.Errorf("%w: SSH reverse tunnel is not implemented; set options.proxy_url on the host", ErrTunnelUnavailable)
}
func (SSHReverseTunnel) Close(string) error { return nil }

// ---- registry ----

// RuntimeFactory builds the ContainerRuntime for a non-local host.
type RuntimeFactory func(h *Host) (ContainerRuntime, error)

// HostRegistry maps host ids to their runtimes, building them lazily.
type HostRegistry struct {
	store   *Store
	local   ContainerRuntime
	factory RuntimeFactory
	mu      sync.Mutex
	rts     map[string]ContainerRuntime
}

func NewHostRegistry(store *Store, local ContainerRuntime, factory RuntimeFactory) *HostRegistry {
	return &HostRegistry{store: store, local: local, factory: factory, rts: map[string]ContainerRuntime{}}
}

// Runtime returns the runtime of a host ("" and "local" are the local daemon).
func (r *HostRegistry) Runtime(hostID string) (ContainerRuntime, error) {
	if hostID == "" || hostID == LocalHostID {
		return r.local, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if rt, ok := r.rts[hostID]; ok {
		return rt, nil
	}
	h, err := r.store.GetHost(hostID)
	if err != nil {
		return nil, err
	}
	if h == nil {
		return nil, ErrHostNotFound
	}
	if r.factory == nil {
		return nil, fmt.Errorf("host %q: no runtime factory configured", h.Name)
	}
	rt, err := r.factory(h)
	if err != nil {
		return nil, fmt.Errorf("host %q: %w", h.Name, err)
	}
	r.rts[hostID] = rt
	return rt, nil
}

// Invalidate drops a cached runtime (after the host or its credential changed).
func (r *HostRegistry) Invalidate(hostID string) {
	r.mu.Lock()
	delete(r.rts, hostID)
	r.mu.Unlock()
}

// loaded returns the runtimes built so far, other than the local one.
func (r *HostRegistry) loaded() map[string]ContainerRuntime {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]ContainerRuntime, len(r.rts))
	for k, v := range r.rts {
		out[k] = v
	}
	return out
}

// Pinger is implemented by runtimes that can check their host is reachable.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Ping checks that a host answers.
func (r *HostRegistry) Ping(ctx context.Context, hostID string) error {
	rt, err := r.Runtime(hostID)
	if err != nil {
		return err
	}
	if p, ok := rt.(Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

// CheckOnce pings every remote host: an unreachable active host goes offline
// (no new placements), a recovered offline host goes back to active.
func (r *HostRegistry) CheckOnce(ctx context.Context) {
	hosts, err := r.store.ListHosts()
	if err != nil {
		return
	}
	for _, h := range hosts {
		if h.Kind == HostKindLocal || h.Status == HostDisabled || h.Status == HostDraining {
			continue
		}
		pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := r.Ping(pctx, h.ID)
		cancel()
		switch {
		case err != nil && h.Status == HostActive:
			log.Printf("hosts: %s unreachable, marking offline: %v", h.Name, err)
			r.store.SetHostStatus(h.ID, HostOffline)
		case err == nil && h.Status == HostOffline:
			log.Printf("hosts: %s reachable again", h.Name)
			r.store.SetHostStatus(h.ID, HostActive)
		}
	}
}

// RunHealth runs CheckOnce every interval until ctx ends.
func (r *HostRegistry) RunHealth(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.CheckOnce(ctx)
		}
	}
}

// ---- scheduler ----

// HostScheduler chooses the host for an execution by labels and free capacity
// and persists the choice in executions.host_id.
type HostScheduler struct {
	store *Store
	mu    sync.Mutex
}

func NewHostScheduler(store *Store) *HostScheduler { return &HostScheduler{store: store} }

// GlobalLimit is the cap on sandboxes across all hosts (0 = unlimited).
func (s *HostScheduler) GlobalLimit() int {
	n, _ := strconv.Atoi(s.store.HostSetting(settingGlobalLimit))
	if n < 0 {
		return 0
	}
	return n
}

func labelsMatch(have, want map[string]string) bool {
	for k, v := range want {
		hv, ok := have[k]
		if !ok || (v != "" && hv != v) {
			return false
		}
	}
	return true
}

// Choose picks a host without recording anything. localOnly pins the choice to
// the local daemon (pooled templates live there).
func (s *HostScheduler) Choose(want map[string]string, localOnly bool) (string, error) {
	return s.choose(want, localOnly, false)
}

// choose is Choose; workstream marks an execution that belongs to a workstream.
// Those need /home/agent/shared, which only the local daemon mounts, so they
// skip a remote host unless its options.allow_workstreams is set.
func (s *HostScheduler) choose(want map[string]string, localOnly, workstream bool) (string, error) {
	hosts, err := s.store.ListHosts()
	if err != nil {
		return "", err
	}
	load, err := s.store.HostLoad()
	if err != nil {
		return "", err
	}
	if lim := s.GlobalLimit(); lim > 0 {
		total := 0
		for _, n := range load {
			total += n
		}
		if total >= lim {
			return "", fmt.Errorf("%w: global limit of %d reached", ErrNoCapacity, lim)
		}
	}
	type cand struct {
		id   string
		free int
	}
	var cands []cand
	matched := false
	for _, h := range hosts {
		if h.Status != HostActive || (localOnly && h.ID != LocalHostID) || !labelsMatch(h.Labels, want) {
			continue
		}
		matched = true
		if workstream && h.ID != LocalHostID && !h.Options.AllowWorkstreams {
			continue // counts as full: the execution queues as it does for a full local host
		}
		free := math.MaxInt32
		if h.Capacity > 0 {
			free = h.Capacity - load[h.ID]
			if free <= 0 {
				continue
			}
		}
		cands = append(cands, cand{h.ID, free})
	}
	if len(cands) == 0 {
		if !matched {
			return "", ErrNoMatchingHost
		}
		return "", ErrNoCapacity
	}
	// Most free slots first; the hosts list is local-first so ties go local.
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].free > cands[j].free })
	return cands[0].id, nil
}

// Place chooses a host and records it as the execution's host.
func (s *HostScheduler) Place(execID string, want map[string]string, localOnly bool) (string, error) {
	return s.place(execID, want, localOnly, false)
}

func (s *HostScheduler) place(execID string, want map[string]string, localOnly, workstream bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := s.choose(want, localOnly, workstream)
	if err != nil {
		return "", err
	}
	if err := s.store.SetExecutionHost(execID, id); err != nil {
		return "", err
	}
	return id, nil
}

// Ensure makes sure a queued execution has a usable host. It keeps an existing
// active or draining assignment (the execution's sandbox, session or retry
// belongs there), releases one whose host is gone or unusable, and otherwise
// places it. ok is false when the execution must keep waiting.
func (s *HostScheduler) Ensure(execID string, want map[string]string, localOnly bool) (hostID string, ok bool, err error) {
	return s.EnsureFor(execID, want, localOnly, false)
}

// EnsureFor is Ensure for an execution that may belong to a workstream.
func (s *HostScheduler) EnsureFor(execID string, want map[string]string, localOnly, workstream bool) (hostID string, ok bool, err error) {
	if cur := s.store.ExecutionHost(execID); cur != "" {
		h, herr := s.store.GetHost(cur)
		if herr == nil && h != nil && (h.Status == HostActive || h.Status == HostDraining) {
			return cur, true, nil
		}
		if err := s.store.ClearExecutionHost(execID); err != nil {
			return "", false, err
		}
	}
	if workstream && !localOnly {
		// A task's workers share one working tree, which lives on the host
		// its earlier workers ran on: keep the task there while it can run.
		if key := s.store.WorkspaceKey(execID); key != execID {
			if prev := s.store.WorkspaceHost(key); prev != "" {
				ok, full, err := s.placeOn(execID, prev, want)
				if err != nil || ok {
					return prev, ok, err
				}
				if full {
					return "", false, nil // wait for a slot there rather than lose the tree
				}
			}
		}
	}
	id, err := s.place(execID, want, localOnly, workstream)
	if err != nil {
		if errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrNoMatchingHost) {
			return "", false, nil
		}
		return "", false, err
	}
	return id, true, nil
}

// WaitReason explains why an unplaced execution is still queued.
func (s *HostScheduler) WaitReason(want map[string]string, localOnly bool) string {
	return s.WaitReasonFor(want, localOnly, false)
}

// WaitReasonFor is WaitReason for an execution that may belong to a workstream.
func (s *HostScheduler) WaitReasonFor(want map[string]string, localOnly, workstream bool) string {
	_, err := s.choose(want, localOnly, workstream)
	switch {
	case err == nil:
		return "waiting for its turn"
	case errors.Is(err, ErrNoMatchingHost):
		return "no active host has the requested labels"
	default:
		return err.Error()
	}
}

// ---- router ----

// HostRouter is the ContainerRuntime the orchestrator uses once hosts exist.
// Every call goes to the runtime of the host the container's execution was
// placed on (executions.host_id), so recovery, resume, exec and copy reach the
// right machine after a restart. Unplaced containers (pools, sandbox sessions,
// executions from before hosts existed) are local.
type HostRouter struct {
	reg   *HostRegistry
	store *Store
	mu    sync.RWMutex
	names map[string]string // container name -> host id
}

func NewHostRouter(reg *HostRegistry, store *Store) *HostRouter {
	return &HostRouter{reg: reg, store: store, names: map[string]string{}}
}

// hostFor resolves a container name to its host id.
func (r *HostRouter) hostFor(name string) string {
	r.mu.RLock()
	id, ok := r.names[name]
	r.mu.RUnlock()
	if ok {
		return id
	}
	for _, p := range []string{"sb-", "sc-"} {
		if strings.HasPrefix(name, p) {
			if h := r.store.ExecutionHost(strings.TrimPrefix(name, p)); h != "" {
				return h
			}
		}
	}
	return LocalHostID
}

func (r *HostRouter) rt(name string) (ContainerRuntime, error) {
	return r.reg.Runtime(r.hostFor(name))
}

func (r *HostRouter) remember(name, hostID string) {
	r.mu.Lock()
	r.names[name] = hostID
	r.mu.Unlock()
}

func (r *HostRouter) createOn(name, execID string, f func(rt ContainerRuntime) (string, string, error)) (string, string, error) {
	hostID := LocalHostID
	if execID != "" {
		if h := r.store.ExecutionHost(execID); h != "" {
			hostID = h
		}
	}
	rt, err := r.reg.Runtime(hostID)
	if err != nil {
		return "", "", err
	}
	id, ip, err := f(rt)
	if err != nil {
		return "", "", err
	}
	r.remember(name, hostID)
	return id, ip, nil
}

func (r *HostRouter) CreateContainer(name, pw, execID, tmpl string, ds []string) (string, string, error) {
	return r.createOn(name, execID, func(rt ContainerRuntime) (string, string, error) {
		return rt.CreateContainer(name, pw, execID, tmpl, ds)
	})
}

// SelfStarting asks the runtime of the host the execution runs on.
func (r *HostRouter) SelfStarting(execID, tmpl string) bool {
	hostID := LocalHostID
	if h := r.store.ExecutionHost(execID); h != "" {
		hostID = h
	}
	rt, err := r.reg.Runtime(hostID)
	return err == nil && rt.SelfStarting(execID, tmpl)
}

func (r *HostRouter) CreateContainerSuspended(name, pw, execID, tmpl string, ds []string) (string, string, error) {
	return r.createOn(name, execID, func(rt ContainerRuntime) (string, string, error) {
		return rt.CreateContainerSuspended(name, pw, execID, tmpl, ds)
	})
}

func (r *HostRouter) ContainerExit(id string) (bool, int, string) {
	rt, err := r.rt(id)
	if err != nil {
		return false, 0, ""
	}
	return rt.ContainerExit(id)
}

// RemoveWorkspace removes a working tree (by key) on the host its latest
// execution ran on.
func (r *HostRouter) RemoveWorkspace(key string) error {
	hostID := LocalHostID
	if h := r.store.WorkspaceHost(key); h != "" {
		hostID = h
	}
	rt, err := r.reg.Runtime(hostID)
	if err != nil {
		return err
	}
	return rt.RemoveWorkspace(key)
}

func (r *HostRouter) StopContainer(id string) error {
	rt, err := r.rt(id)
	if err != nil {
		return err
	}
	return rt.StopContainer(id)
}

func (r *HostRouter) ForceRemoveContainer(id string) error {
	rt, err := r.rt(id)
	if err != nil {
		return err
	}
	return rt.ForceRemoveContainer(id)
}

func (r *HostRouter) IsRunning(id string) bool {
	rt, err := r.rt(id)
	return err == nil && rt.IsRunning(id)
}

func (r *HostRouter) ContainerExists(id string) bool {
	rt, err := r.rt(id)
	return err == nil && rt.ContainerExists(id)
}

func (r *HostRouter) SetupEnvironment(ctx context.Context, name string, cfg AgentConfig) error {
	rt, err := r.rt(name)
	if err != nil {
		return err
	}
	return rt.SetupEnvironment(ctx, name, cfg)
}

func (r *HostRouter) StartAgent(ctx context.Context, name string) error {
	rt, err := r.rt(name)
	if err != nil {
		return err
	}
	return rt.StartAgent(ctx, name)
}

func (r *HostRouter) PreserveSession(ctx context.Context, ex *Execution, name, dataRoot string) error {
	rt, err := r.rt(name)
	if err != nil {
		return err
	}
	return rt.PreserveSession(ctx, ex, name, dataRoot)
}

func (r *HostRouter) RestoreSession(ctx context.Context, ex *Execution, name, dataRoot string) error {
	rt, err := r.rt(name)
	if err != nil {
		return err
	}
	return rt.RestoreSession(ctx, ex, name, dataRoot)
}

func (r *HostRouter) AgentAddr(id string) (string, error) {
	rt, err := r.rt(id)
	if err != nil {
		return "", err
	}
	return rt.AgentAddr(id)
}

func (r *HostRouter) Exec(ctx context.Context, id string, cmd []string, opts ExecOpts) ([]byte, error) {
	rt, err := r.rt(id)
	if err != nil {
		return nil, err
	}
	return rt.Exec(ctx, id, cmd, opts)
}

func (r *HostRouter) CopyIn(ctx context.Context, id, src, dst string) error {
	rt, err := r.rt(id)
	if err != nil {
		return err
	}
	return rt.CopyIn(ctx, id, src, dst)
}

func (r *HostRouter) CopyOut(ctx context.Context, id, src, dst string) error {
	rt, err := r.rt(id)
	if err != nil {
		return err
	}
	return rt.CopyOut(ctx, id, src, dst)
}

// Identify resolves a proxy request to its sandbox. Without a token the source
// address is the identity and only the local daemon can answer; with a token
// every remote runtime is asked to verify it (and the local one is never
// consulted, so a token cannot be replaced by guessing an address).
func (r *HostRouter) Identify(remoteAddr, token string) (SandboxRef, bool) {
	if token == "" {
		local, err := r.reg.Runtime(LocalHostID)
		if err != nil {
			return SandboxRef{}, false
		}
		return local.Identify(remoteAddr, "")
	}
	hosts, err := r.store.ListHosts()
	if err != nil {
		return SandboxRef{}, false
	}
	for _, h := range hosts {
		if h.Kind == HostKindLocal {
			continue
		}
		rt, err := r.reg.Runtime(h.ID)
		if err != nil {
			continue
		}
		if ref, ok := rt.Identify(remoteAddr, token); ok {
			return ref, true
		}
	}
	return SandboxRef{}, false
}

func (r *HostRouter) PauseContainer(id string) error {
	rt, err := r.rt(id)
	if err != nil {
		return err
	}
	return rt.PauseContainer(id)
}

func (r *HostRouter) UnpauseContainer(id string) error {
	rt, err := r.rt(id)
	if err != nil {
		return err
	}
	return rt.UnpauseContainer(id)
}

// BuildImage builds on the local daemon and then, best effort, on every remote
// host already in use (a remote host that fails to build is logged only).
func (r *HostRouter) BuildImage(tag, dir string) error {
	local, err := r.reg.Runtime(LocalHostID)
	if err != nil {
		return err
	}
	if err := local.BuildImage(tag, dir); err != nil {
		return err
	}
	for id, rt := range r.reg.loaded() {
		if err := rt.BuildImage(tag, dir); err != nil {
			log.Printf("hosts: build %s on host %s: %v", tag, id, err)
		}
	}
	return nil
}

// ListContainers merges the local daemon and every remote host in use.
func (r *HostRouter) ListContainers(prefixes ...string) ([]DockerContainer, error) {
	local, err := r.reg.Runtime(LocalHostID)
	if err != nil {
		return nil, err
	}
	out, err := local.ListContainers(prefixes...)
	if err != nil {
		return nil, err
	}
	for id, rt := range r.reg.loaded() {
		cs, err := rt.ListContainers(prefixes...)
		if err != nil {
			log.Printf("hosts: list containers on %s: %v", id, err)
			continue
		}
		for _, c := range cs {
			c.Host = id
			out = append(out, c)
		}
	}
	return out, nil
}

var _ ContainerRuntime = (*HostRouter)(nil)

// placeOn assigns execID to hostID when that host is active, matches the
// labels, may run workstream agents and has a free slot (ok). full says the
// host could take it but has no free slot now; neither means the host is
// unusable and the execution goes elsewhere.
func (s *HostScheduler) placeOn(execID, hostID string, want map[string]string) (ok, full bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, err := s.store.GetHost(hostID)
	if err != nil || h == nil || h.Status != HostActive || !labelsMatch(h.Labels, want) {
		return false, false, nil
	}
	if h.ID != LocalHostID && !h.Options.AllowWorkstreams {
		return false, false, nil
	}
	if h.Capacity > 0 {
		load, err := s.store.HostLoad()
		if err != nil {
			return false, false, err
		}
		if load[h.ID] >= h.Capacity {
			return false, true, nil
		}
	}
	if err := s.store.SetExecutionHost(execID, hostID); err != nil {
		return false, false, err
	}
	return true, false, nil
}
