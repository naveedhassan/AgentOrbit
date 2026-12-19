package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// ---- fakeClock ----

// fakeClock is a manually advanced Clock. After() fires immediately and
// records the requested duration so tests never really sleep.
type fakeClock struct {
	mu    sync.Mutex
	t     time.Time
	waits []time.Duration
}

func newFakeClock() *fakeClock {
	// Start at the real current time (truncated to seconds, the store's
	// timestamp resolution) because a few store queries still use now().
	return &fakeClock{t: time.Now().UTC().Truncate(time.Second)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	c.waits = append(c.waits, d)
	t := c.t
	c.mu.Unlock()
	ch := make(chan time.Time, 1)
	ch <- t
	return ch
}

func (c *fakeClock) Waits() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.waits...)
}

// ---- fakeRuntime ----

type fakeRuntime struct {
	mu sync.Mutex
	// selfStarting makes every template a runner image (SelfStarting).
	selfStarting bool
	createErr    error
	created      []string
	suspended    []string
	stopped      []string
	removed      []string
	running      map[string]bool
	exists       map[string]bool
	nextIP       int

	// seam calls, recorded as "<op>:<container>"
	calls       []string
	setupErr    error
	setupCfgs   []AgentConfig
	startErr    error
	restoreErr  error
	preserveErr error

	// seams added in phase 16
	execs      []string          // "<container>:<cmd joined>"
	execStdin  map[string]string // container -> last stdin
	copies     []string          // "in|out:<container>:<src>-><dst>"
	identities map[string]SandboxRef
	tokens     map[string]SandboxRef // identity token -> sandbox
	identified []string
	listed     []DockerContainer

	// execFn, when set, answers Exec; ops is the ordered log of exec and
	// stop calls ("exec:<container>", "stop:<container>").
	execFn func(id string, cmd []string) ([]byte, error)
	ops    []string
	// exits: containers that exited, with code and output
	exits map[string]fakeExit
}

type fakeExit struct {
	code int
	logs string
}

func newFakeRuntime() *fakeRuntime {
	return &fakeRuntime{running: map[string]bool{}, exists: map[string]bool{}}
}

func (r *fakeRuntime) create(name string, suspended bool) (string, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.createErr != nil {
		return "", "", r.createErr
	}
	if suspended {
		r.suspended = append(r.suspended, name)
	} else {
		r.created = append(r.created, name)
	}
	r.exists[name] = true
	r.running[name] = !suspended
	r.nextIP++
	return "ctr-" + name + "-id", fmt.Sprintf("10.9.0.%d", r.nextIP), nil
}

func (r *fakeRuntime) CreateContainer(name, pw, execID, tmpl string, ds []string) (string, string, error) {
	return r.create(name, false)
}

func (r *fakeRuntime) SelfStarting(execID, tmpl string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.selfStarting
}

func (r *fakeRuntime) CreateContainerSuspended(name, pw, execID, tmpl string, ds []string) (string, string, error) {
	return r.create(name, true)
}

func (r *fakeRuntime) StopContainer(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = append(r.stopped, id)
	r.ops = append(r.ops, "stop:"+id)
	r.running[id] = false
	r.exists[id] = false
	return nil
}

func (r *fakeRuntime) ForceRemoveContainer(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removed = append(r.removed, id)
	r.running[id] = false
	r.exists[id] = false
	return nil
}

func (r *fakeRuntime) IsRunning(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running[id]
}

func (r *fakeRuntime) ContainerExists(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.exists[id]
}

func (r *fakeRuntime) record(op, name string) {
	r.mu.Lock()
	r.calls = append(r.calls, op+":"+name)
	r.mu.Unlock()
}

func (r *fakeRuntime) SetupEnvironment(ctx context.Context, name string, cfg AgentConfig) error {
	r.record("setup", name)
	r.mu.Lock()
	r.setupCfgs = append(r.setupCfgs, cfg)
	r.mu.Unlock()
	return r.setupErr
}

func (r *fakeRuntime) StartAgent(ctx context.Context, name string) error {
	r.record("start", name)
	if r.startErr == nil {
		// A suspended container runs its entrypoint (sleep) all along; once
		// the agent starts it is plainly running.
		r.mu.Lock()
		if r.exists[name] {
			r.running[name] = true
		}
		r.mu.Unlock()
	}
	return r.startErr
}

func (r *fakeRuntime) PreserveSession(ctx context.Context, ex *Execution, name, dataRoot string) error {
	r.record("preserve", name)
	if r.preserveErr != nil {
		return r.preserveErr
	}
	ex.SessionPath = sessionBackupPath(dataRoot, ex.ID)
	return nil
}

func (r *fakeRuntime) RestoreSession(ctx context.Context, ex *Execution, name, dataRoot string) error {
	r.record("restore", name)
	return r.restoreErr
}

func (r *fakeRuntime) AgentAddr(id string) (string, error) { return id + ":4096", nil }

func (r *fakeRuntime) Exec(ctx context.Context, id string, cmd []string, opts ExecOpts) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.execs = append(r.execs, id+":"+strings.Join(cmd, " "))
	r.ops = append(r.ops, "exec:"+id)
	if opts.Stdin != nil {
		b, _ := io.ReadAll(opts.Stdin)
		if r.execStdin == nil {
			r.execStdin = map[string]string{}
		}
		r.execStdin[id] = string(b)
	}
	if r.execFn != nil {
		return r.execFn(id, cmd)
	}
	return nil, nil
}

func (r *fakeRuntime) CopyIn(ctx context.Context, id, src, dst string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.copies = append(r.copies, "in:"+id+":"+src+"->"+dst)
	return nil
}

func (r *fakeRuntime) CopyOut(ctx context.Context, id, src, dst string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.copies = append(r.copies, "out:"+id+":"+src+"->"+dst)
	return nil
}

// Identify keys identities by the host part of the remote address.
func (r *fakeRuntime) Identify(remoteAddr, token string) (SandboxRef, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.identified = append(r.identified, remoteAddr)
	if token != "" {
		ref, ok := r.tokens[token]
		return ref, ok
	}
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	ref, ok := r.identities[host]
	return ref, ok
}

func (r *fakeRuntime) ContainerExit(id string) (bool, int, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.exits[id]; ok {
		return true, e.code, e.logs
	}
	return false, 0, ""
}

func (r *fakeRuntime) RemoveWorkspace(execID string) error {
	r.record("rmworkspace", execID)
	return nil
}
func (r *fakeRuntime) PauseContainer(id string) error   { r.record("pause", id); return nil }
func (r *fakeRuntime) UnpauseContainer(id string) error { r.record("unpause", id); return nil }
func (r *fakeRuntime) BuildImage(tag, dir string) error { r.record("build", tag); return nil }
func (r *fakeRuntime) ListContainers(prefixes ...string) ([]DockerContainer, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]DockerContainer(nil), r.listed...), nil
}

func (r *fakeRuntime) callList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

func (r *fakeRuntime) setLive(name string) {
	r.mu.Lock()
	r.running[name] = true
	r.exists[name] = true
	r.mu.Unlock()
}

func (r *fakeRuntime) stoppedList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.stopped...)
}

func (r *fakeRuntime) removedList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.removed...)
}

// ---- fakeAgent ----

type sentMessage struct {
	Addr, SessionID, Prompt string
}

// fakeAgent is a scriptable AgentClient shared by every client the factory hands out.
type fakeAgent struct {
	mu sync.Mutex

	readyErr error
	// onReady, when set, is called by WaitForReady with the address waited on.
	onReady    func(addr string)
	sessionErr error
	sendFn     func(ctx context.Context, prompt string) (json.RawMessage, error)
	messages   []SessionMessagesResponse
	messagesFn func() ([]SessionMessagesResponse, error)
	gate       *PermissionEvent // emitted once from SubscribeEvents, if set
	// PromptAsync: nil asyncFn means "unsupported"; asyncFn runs on accept.
	asyncFn    func(ctx context.Context) error
	asyncErr   error
	asyncCalls int
	idleOnSub  bool // SubscribeEvents sends session.idle once and an activity event
	// events are passed to the event hook by SubscribeEvents ({type, props}).
	events   [][2]string
	activity int // activity hook calls made by SubscribeEvents

	passwords []string // passwords the factory was called with
	sent      []sentMessage
	permResp  []string
	aborted   []sentMessage // AbortSession calls (Prompt unused)
	// busyFn answers SessionBusy (nil: idle); addrErr fails SendMessage and
	// PromptAsync for the addresses it returns an error for.
	busyFn   func(addr string) (bool, error)
	addrErr  func(addr string) error
	abortErr error
	sessions int
}

func (a *fakeAgent) factory() AgentClientFactory {
	return func(password string) AgentClient {
		a.mu.Lock()
		a.passwords = append(a.passwords, password)
		a.mu.Unlock()
		return a
	}
}

func (a *fakeAgent) WaitForReady(ctx context.Context, addr string, timeout time.Duration) error {
	if a.onReady != nil {
		a.onReady(addr)
	}
	return a.readyErr
}

func (a *fakeAgent) CreateSession(ctx context.Context, addr, title string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sessionErr != nil {
		return "", a.sessionErr
	}
	a.sessions++
	return fmt.Sprintf("ses-%d", a.sessions), nil
}

func (a *fakeAgent) SessionBusy(ctx context.Context, addr, sessionID string) (bool, error) {
	a.mu.Lock()
	fn := a.busyFn
	a.mu.Unlock()
	if fn != nil {
		return fn(addr)
	}
	return false, nil
}

func (a *fakeAgent) SendMessage(ctx context.Context, addr, sessionID, prompt string) (json.RawMessage, error) {
	a.mu.Lock()
	if a.addrErr != nil {
		if err := a.addrErr(addr); err != nil {
			a.mu.Unlock()
			return nil, err
		}
	}
	a.sent = append(a.sent, sentMessage{addr, sessionID, prompt})
	fn := a.sendFn
	a.mu.Unlock()
	if fn != nil {
		return fn(ctx, prompt)
	}
	return json.RawMessage(`{"ok":true}`), nil
}

func (a *fakeAgent) PromptAsync(ctx context.Context, addr, sessionID, prompt string) error {
	a.mu.Lock()
	a.asyncCalls++
	fn := a.asyncFn
	err := a.asyncErr
	if err == nil && a.addrErr != nil {
		err = a.addrErr(addr)
	}
	if err == nil && fn != nil {
		a.sent = append(a.sent, sentMessage{addr, sessionID, prompt}) // only an accepted prompt reaches the agent
	}
	a.mu.Unlock()
	if err != nil {
		return err
	}
	if fn != nil {
		return fn(ctx)
	}
	return ErrPromptAsyncUnsupported
}

func (a *fakeAgent) GetMessages(ctx context.Context, addr, sessionID string) ([]SessionMessagesResponse, error) {
	a.mu.Lock()
	fn := a.messagesFn
	msgs := a.messages
	a.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return msgs, nil
}

func (a *fakeAgent) SubscribeEvents(ctx context.Context, addr string, gateCh chan<- *PermissionEvent, idleCh chan<- struct{}) error {
	a.mu.Lock()
	g := a.gate
	a.gate = nil
	a.mu.Unlock()
	if g != nil {
		gateCh <- g
	}
	if hook := activityHookFrom(ctx); hook != nil {
		hook()
		a.mu.Lock()
		a.activity++
		a.mu.Unlock()
	}
	a.mu.Lock()
	idle := a.idleOnSub
	evs := a.events
	a.mu.Unlock()
	if hook := eventHookFrom(ctx); hook != nil {
		for _, ev := range evs {
			hook(ev[0], ev[1])
		}
	}
	if idle {
		select {
		case idleCh <- struct{}{}:
		default:
		}
	}
	<-ctx.Done()
	return ctx.Err()
}

func (a *fakeAgent) WaitForAssistantReply(ctx context.Context, addr, sessionID string, timeout time.Duration) ([]SessionMessagesResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.messages, nil
}

func (a *fakeAgent) RespondPermission(ctx context.Context, addr, sessionID, permissionID, response string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.permResp = append(a.permResp, permissionID+":"+response)
	return nil
}

func (a *fakeAgent) AbortSession(ctx context.Context, addr, sessionID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.aborted = append(a.aborted, sentMessage{Addr: addr, SessionID: sessionID})
	return a.abortErr
}

func (a *fakeAgent) abortList() []sentMessage {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]sentMessage(nil), a.aborted...)
}

func (a *fakeAgent) sentPrompts() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, m := range a.sent {
		out = append(out, m.Prompt)
	}
	return out
}

func assistantReply(text string) SessionMessagesResponse {
	return SessionMessagesResponse{
		Info:  MessageInfo{ID: "msg-" + uuid.New().String()[:6], Role: "assistant"},
		Parts: []MessagePart{{Type: "text", Text: text}},
	}
}

func userMsg(text string) SessionMessagesResponse {
	return SessionMessagesResponse{
		Info:  MessageInfo{ID: "msg-" + uuid.New().String()[:6], Role: "user"},
		Parts: []MessagePart{{Type: "text", Text: text}},
	}
}

// ---- harness ----

type testEnv struct {
	o       *Orchestrator
	store   *Store
	rt      *fakeRuntime
	agent   *fakeAgent
	clock   *fakeClock
	broker  *SSEBroker
	cfg     *Config
	tmpls   *TemplateRegistry
	dataDir string
}

// newTestEnv builds an Orchestrator wired to fakes and a temp SQLite store.
// Nothing here needs Docker or network.
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	store := newTestStore(t)
	rt := newFakeRuntime()
	agent := &fakeAgent{}
	clock := newFakeClock()
	broker := NewSSEBroker()

	cfg := &Config{
		GitHubRepoAllowlist:     []string{"o/*"},
		Scheme:                  "http",
		BaseDomain:              "example.com",
		ExternalPort:            "8080",
		DataRoot:                dir,
		ExecutionTimeout:        15 * time.Minute,
		IdleTimeout:             30 * time.Minute,
		GCInterval:              60 * time.Second,
		MaxConcurrentProvisions: 5,
		MaxAttempts:             3,
		InitialBackoff:          5 * time.Second,
		MaxBackoff:              5 * time.Minute,
		BackoffMultiplier:       3.0,
	}

	tmpls := NewTemplateRegistry()
	// bypass_review so a clean run is delivered without the confidence gate.
	tmpls.templates["auto"] = &AgentTemplate{
		ID:                   "auto",
		Name:                 "Auto",
		ConfidenceThresholds: &ConfidenceConfig{BypassReview: true},
	}
	// no thresholds: output without _confidence routes to ReviewFlagged.
	tmpls.templates["gated"] = &AgentTemplate{ID: "gated", Name: "Gated"}

	o := NewOrchestrator(store, rt, nil, tmpls, cfg, broker, nil, map[string]DeliveryAdapter{}, nil)
	o.newAgent = agent.factory()
	o.clock = clock

	return &testEnv{o: o, store: store, rt: rt, agent: agent, clock: clock, broker: broker, cfg: cfg, tmpls: tmpls, dataDir: dir}
}

// newExec inserts an execution row directly in the given state.
func (e *testEnv) newExec(t *testing.T, tmpl string, state ExecutionState) *Execution {
	t.Helper()
	now := e.clock.Now()
	ex := &Execution{
		ID:            uuid.New().String(),
		EventID:       uuid.New().String(),
		TriggerType:   "api",
		TriggerSource: "test",
		TemplateID:    tmpl,
		State:         state,
		Attempt:       1,
		MaxAttempts:   3,
		Params:        json.RawMessage(`{"prompt":"do the thing"}`),
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := e.store.CreateExecution(ex); err != nil {
		t.Fatalf("create execution: %v", err)
	}
	return ex
}

// newSandbox inserts a sandbox row for the execution (container name sb-<id>).
func (e *testEnv) newSandbox(t *testing.T, ex *Execution, ip string) *Sandbox {
	t.Helper()
	sb := &Sandbox{
		ID:          uuid.New().String()[:8],
		Subdomain:   "sx-" + ex.ID[:8],
		ContainerID: "sb-" + ex.ID,
		ContainerIP: ip,
		TemplateID:  ex.TemplateID,
		Password:    "pw-" + ex.ID[:6],
		Status:      "running",
		LastActive:  e.clock.Now(),
		CreatedAt:   e.clock.Now(),
	}
	if err := e.store.CreateSandbox(sb); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	return sb
}

// setState writes a state straight to the row (bypassing transition) and
// mirrors it onto ex. Used to arrange scenarios.
func (e *testEnv) setState(t *testing.T, ex *Execution, state ExecutionState, cols map[string]any) {
	t.Helper()
	if _, err := e.store.db.Exec(`UPDATE executions SET state = ? WHERE id = ?`, state, ex.ID); err != nil {
		t.Fatalf("set state: %v", err)
	}
	for col, val := range cols {
		if _, err := e.store.db.Exec(`UPDATE executions SET `+col+` = ? WHERE id = ?`, val, ex.ID); err != nil {
			t.Fatalf("set %s: %v", col, err)
		}
	}
	ex.State = state
}

func (e *testEnv) get(t *testing.T, id string) *Execution {
	t.Helper()
	ex, err := e.store.GetExecution(id)
	if err != nil || ex == nil {
		t.Fatalf("get execution %s: %v", id, err)
	}
	return ex
}

func (e *testEnv) states(t *testing.T, id string) []ExecutionState {
	t.Helper()
	log, err := e.store.GetStateLog(id)
	if err != nil {
		t.Fatalf("state log: %v", err)
	}
	var out []ExecutionState
	for _, l := range log {
		out = append(out, l.ToState)
	}
	return out
}

func waitForState(t *testing.T, e *testEnv, id string, want ExecutionState) *Execution {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ex := e.get(t, id)
		if ex.State == want {
			return ex
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("execution %s: state = %s, want %s", id, e.get(t, id).State, want)
	return nil
}
