package internal

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// idleTmpl registers a template that keeps its container for minutes after a
// turn (as a compiled factory worker does).
func idleTmpl(e *testEnv, id string, minutes int) {
	e.tmpls.templates[id] = &AgentTemplate{
		ID: id, Name: id, IdleTimeoutMinutes: intPtr(minutes),
		ConfidenceThresholds: &ConfidenceConfig{BypassReview: true},
	}
}

// keptExec is a completed execution on an idle template whose sb- container
// is kept until now+left (left < 0: already expired).
func keptExec(t *testing.T, e *testEnv, left time.Duration) (*Execution, *Sandbox) {
	t.Helper()
	idleTmpl(e, "idle", 10)
	ex := e.newExec(t, "idle", StateCompleted)
	ex.SessionID = "ses-old"
	ex.ChatLog = chatLogJSON(t,
		ChatMessage{Role: "user", Content: "original task"},
		ChatMessage{Role: "assistant", Content: "all done"})
	sb := e.newSandbox(t, ex, "10.0.0.5")
	ex.SandboxID = sb.ID
	ex.SessionPath = "/backup/path"
	if err := e.store.UpdateExecution(ex); err != nil {
		t.Fatal(err)
	}
	if err := e.store.UpdateSessionPath(ex.ID, ex.SessionPath); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetSandboxIdleUntil(sb.ID, e.clock.Now().Add(left)); err != nil {
		t.Fatal(err)
	}
	e.rt.setLive("sb-" + ex.ID)
	return ex, sb
}

func idleUntil(t *testing.T, e *testEnv, sandboxID string) time.Time {
	t.Helper()
	sb, err := e.store.GetSandbox(sandboxID)
	if err != nil || sb == nil {
		t.Fatalf("sandbox %s: %v", sandboxID, err)
	}
	return sb.IdleUntil
}

func TestIdleTimeoutFor(t *testing.T) {
	cfg := &Config{}
	if d := IdleTimeoutFor(cfg, &AgentTemplate{}); d != 0 {
		t.Errorf("template without idle timeout = %v, want 0 (removed at once, as before)", d)
	}
	if d := IdleTimeoutFor(cfg, nil); d != 0 {
		t.Errorf("nil template = %v", d)
	}
	if d := IdleTimeoutFor(cfg, &AgentTemplate{IdleTimeoutMinutes: intPtr(10)}); d != 10*time.Minute {
		t.Errorf("10 minutes = %v", d)
	}
	if d := IdleTimeoutFor(cfg, &AgentTemplate{IdleTimeoutMinutes: intPtr(0)}); d != 0 {
		t.Errorf("0 minutes = %v", d)
	}
	// MAX_IDLE_TIMEOUT caps it; negative turns it off.
	if d := IdleTimeoutFor(&Config{MaxIdleTimeout: 5 * time.Minute}, &AgentTemplate{IdleTimeoutMinutes: intPtr(30)}); d != 5*time.Minute {
		t.Errorf("capped = %v, want 5m", d)
	}
	if d := IdleTimeoutFor(&Config{MaxIdleTimeout: -1}, &AgentTemplate{IdleTimeoutMinutes: intPtr(30)}); d != 0 {
		t.Errorf("disabled = %v, want 0", d)
	}
	// Without an operator cap, the schema bound applies.
	if d := IdleTimeoutFor(cfg, &AgentTemplate{IdleTimeoutMinutes: intPtr(500)}); d != 240*time.Minute {
		t.Errorf("schema bound = %v", d)
	}
}

func TestCompiledFactoryTemplatesCarryTimers(t *testing.T) {
	w := newWSEnv(t)
	tmpl := w.tmpls.Get(w.workerTmpl)
	if tmpl == nil || tmpl.IdleTimeoutMinutes == nil || *tmpl.IdleTimeoutMinutes != 10 {
		t.Fatalf("compiled worker idle timeout = %+v", tmpl)
	}
	if d := IdleTimeoutFor(w.cfg, tmpl); d != 10*time.Minute {
		t.Errorf("IdleTimeoutFor = %v", d)
	}
	// The legacy templates keep today's behaviour.
	if d := IdleTimeoutFor(w.cfg, w.tmpls.Get(RoleWorker)); d != 0 {
		t.Errorf("legacy worker idle = %v", d)
	}
}

func TestCompletedRunKeepsContainerIdle(t *testing.T) {
	e := newTestEnv(t)
	idleTmpl(e, "idle", 10)
	e.agent.messages = []SessionMessagesResponse{userMsg("x"), assistantReply("done")}
	ex := e.newExec(t, "idle", StateQueued)

	e.o.provisionSem <- struct{}{}
	e.o.provisionAndExecute(context.Background(), ex)

	got := e.get(t, ex.ID)
	if got.State != StateCompleted {
		t.Fatalf("state = %s", got.State)
	}
	if len(e.rt.stoppedList()) != 0 {
		t.Fatalf("container stopped: %v", e.rt.stoppedList())
	}
	if !strings.Contains(strings.Join(e.rt.callList(), ","), "preserve:sb-"+ex.ID) {
		t.Errorf("session not preserved: %v", e.rt.callList())
	}
	if got.SandboxID == "" {
		t.Fatal("sandbox link dropped")
	}
	if want := e.clock.Now().Add(10 * time.Minute); !idleUntil(t, e, got.SandboxID).Equal(want) {
		t.Errorf("idle_until = %v, want %v", idleUntil(t, e, got.SandboxID), want)
	}
}

func TestCompletedRunWithoutIdleTimeoutRemovesContainer(t *testing.T) {
	e := newTestEnv(t)
	e.agent.messages = []SessionMessagesResponse{userMsg("x"), assistantReply("done")}
	ex := e.newExec(t, "auto", StateQueued)
	e.o.provisionSem <- struct{}{}
	e.o.provisionAndExecute(context.Background(), ex)
	if got := e.rt.stoppedList(); len(got) != 1 || got[0] != "sb-"+ex.ID {
		t.Fatalf("stopped = %v", got)
	}
}

func TestPooledExecutionIsNeverKeptIdle(t *testing.T) {
	e := newTestEnv(t)
	idleTmpl(e, "idle", 10)
	ex := e.newExec(t, "idle", StateCompleted)
	ex.PoolPS = &PoolSandbox{}
	if d := e.o.idleFor(ex); d != 0 {
		t.Errorf("pooled idle = %v", d)
	}
	e.tmpls.templates["idle"].Strategy = "pool"
	ex.PoolPS = nil
	if d := e.o.idleFor(ex); d != 0 {
		t.Errorf("pool-strategy idle = %v", d)
	}
}

func TestResumePrefersIdleLiveContainerOverRestore(t *testing.T) {
	e := newTestEnv(t)
	ex, sb := keptExec(t, e, 5*time.Minute)
	e.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("answer")}

	tgt, err := e.o.resumeExecution(context.Background(), ex, "follow up?")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if tgt.Addr != "sb-"+ex.ID+":4096" || tgt.SessionID != "ses-old" || tgt.Password != sb.Password {
		t.Fatalf("target = %+v", tgt)
	}
	waitFor(t, "preserve after the turn", func() bool {
		return strings.Contains(strings.Join(e.rt.callList(), ","), "preserve:sb-"+ex.ID)
	})
	if len(e.rt.suspended) != 0 {
		t.Fatalf("restore container created: %v", e.rt.suspended)
	}
	sent := e.agent.sentPrompts()
	if len(sent) != 1 || sent[0] != "follow up?" {
		t.Fatalf("prompts = %v, want the raw message into the existing session", sent)
	}
	// Kept again for another idle period, not stopped.
	waitFor(t, "kept again", func() bool { return !idleUntil(t, e, sb.ID).IsZero() })
	if len(e.rt.stoppedList()) != 0 {
		t.Fatalf("stopped = %v", e.rt.stoppedList())
	}
}

func TestResumeExpiredIdleContainerFallsBackToRestore(t *testing.T) {
	e := newTestEnv(t)
	ex, _ := keptExec(t, e, -time.Minute)
	e.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("answer")}

	tgt, err := e.o.resumeExecution(context.Background(), ex, "late")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	name := "sc-" + ex.ID
	if tgt.Addr != name+":4096" {
		t.Fatalf("addr = %q, want the restore container", tgt.Addr)
	}
	if len(e.rt.suspended) != 1 || e.rt.suspended[0] != name {
		t.Fatalf("suspended = %v", e.rt.suspended)
	}
	// The restore container is kept idle afterwards, and the execution
	// points at it so the next resume finds it.
	waitFor(t, "execution points at the kept sc- container", func() bool {
		got := e.get(t, ex.ID)
		if got.SandboxID == "" {
			return false
		}
		sb, _ := e.store.GetSandbox(got.SandboxID)
		return sb != nil && sb.ContainerID == name && !sb.IdleUntil.IsZero()
	})
	for _, s := range e.rt.stoppedList() {
		if s == name {
			t.Fatalf("restore container stopped: %v", e.rt.stoppedList())
		}
	}

	// The next resume within the window reuses sc- and its session.
	got := e.get(t, ex.ID)
	tgt2, err := e.o.resumeExecution(context.Background(), got, "again")
	if err != nil {
		t.Fatalf("second resume: %v", err)
	}
	if tgt2.Addr != name+":4096" || tgt2.SessionID != tgt.SessionID {
		t.Fatalf("second target = %+v, want the kept %s session %s", tgt2, name, tgt.SessionID)
	}
	if len(e.rt.suspended) != 1 {
		t.Fatalf("second resume created a container: %v", e.rt.suspended)
	}
}

func TestResumeWithoutIdleTimeoutStopsRestoreContainer(t *testing.T) {
	e := newTestEnv(t)
	ex := completedExec(t, e, "/backup/path", true)
	e.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("answer")}
	if _, err := e.o.resumeExecution(context.Background(), ex, "q"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "stop", func() bool { return len(e.rt.stoppedList()) == 1 })
	if got := e.get(t, ex.ID); got.SandboxID != "" {
		t.Errorf("sandbox_id = %q, want none", got.SandboxID)
	}
}

func TestGCRemovesContainersPastIdleUntil(t *testing.T) {
	e := newTestEnv(t)
	expired, expiredSB := keptExec(t, e, -time.Second)
	fresh := e.newExec(t, "idle", StateCompleted)
	freshSB := e.newSandbox(t, fresh, "10.0.0.6")
	if err := e.store.SetSandboxIdleUntil(freshSB.ID, e.clock.Now().Add(9*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// An old last_active must not let the 30 minute sweep take a kept container.
	if _, err := e.store.db.Exec(`UPDATE sandboxes SET last_active = ? WHERE id = ?`,
		e.clock.Now().Add(-2*time.Hour).Format(timeFormat), freshSB.ID); err != nil {
		t.Fatal(err)
	}
	e.rt.setLive("sb-" + fresh.ID)

	x := NewExecutor(e.o, e.store, e.cfg, e.tmpls)
	x.lastGC = e.clock.Now() // the 30 minute sweep is not due; the idle sweep runs on its own
	x.tick(context.Background())

	if got := e.rt.stoppedList(); len(got) != 1 || got[0] != "sb-"+expired.ID {
		t.Fatalf("stopped = %v, want only the expired container", got)
	}
	if sb, _ := e.store.GetSandbox(expiredSB.ID); sb != nil {
		t.Errorf("expired sandbox row kept: %+v", sb)
	}
	if got := e.get(t, expired.ID); got.SandboxID != "" {
		t.Errorf("execution still points at the removed sandbox")
	}
	if sb, _ := e.store.GetSandbox(freshSB.ID); sb == nil || sb.Status != "running" {
		t.Errorf("kept sandbox touched: %+v", sb)
	}
}

func TestHostLoadCountsIdleKeptContainers(t *testing.T) {
	e := newTestEnv(t)
	idleTmpl(e, "idle", 10)
	kept := e.newExec(t, "idle", StateCompleted)
	sb := e.newSandbox(t, kept, "10.0.0.7")
	kept.SandboxID = sb.ID
	if err := e.store.UpdateExecution(kept); err != nil {
		t.Fatal(err)
	}
	e.store.SetExecutionHost(kept.ID, "h1")
	gone := e.newExec(t, "idle", StateCompleted)
	e.store.SetExecutionHost(gone.ID, "h1")

	if load, _ := e.store.HostLoad(); load["h1"] != 0 {
		t.Fatalf("load before keep = %v", load)
	}
	e.store.SetSandboxIdleUntil(sb.ID, time.Now().UTC().Add(5*time.Minute))
	if load, _ := e.store.HostLoad(); load["h1"] != 1 {
		t.Fatalf("load with a kept container = %v, want 1", load)
	}
	e.store.SetSandboxIdleUntil(sb.ID, time.Now().UTC().Add(-time.Minute))
	if load, _ := e.store.HostLoad(); load["h1"] != 0 {
		t.Fatalf("load after expiry = %v", load)
	}
}

// Kept containers past idle_until are removed within idleSweepInterval
// (10s), not only when the GCInterval sweep comes round.
func TestIdleExpirySweepRunsEveryTenSeconds(t *testing.T) {
	e := newTestEnv(t)
	x := newTestExecutor(e) // lastGC = now: the GCInterval sweep is not due for a minute
	x.processIdleExpiry(context.Background())
	ex, _ := keptExec(t, e, 5*time.Second)
	e.clock.Advance(6 * time.Second)
	x.tick(context.Background()) // < 10s since the last idle sweep
	if got := e.rt.stoppedList(); len(got) != 0 {
		t.Fatalf("swept early: %v", got)
	}
	e.clock.Advance(5 * time.Second)
	x.tick(context.Background())
	if got := e.rt.stoppedList(); len(got) != 1 || got[0] != "sb-"+ex.ID {
		t.Fatalf("stopped = %v, want the expired kept container within 10s", got)
	}
	if x.lastGC != e.clock.Now().Add(-11*time.Second) {
		t.Errorf("the GCInterval sweep ran early (lastGC moved)")
	}
}

// A kept container whose OpenCode does not answer the status probe is not
// sent the prompt: the turn is restored into a fresh sc- container.
func TestResumeUnresponsiveKeptContainerFallsBackToRestore(t *testing.T) {
	e := newTestEnv(t)
	ex, sb := keptExec(t, e, 5*time.Minute)
	e.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("answer")}
	e.agent.busyFn = func(addr string) (bool, error) {
		if strings.HasPrefix(addr, "sb-") {
			return false, errors.New("context deadline exceeded (Client.Timeout exceeded while awaiting headers)")
		}
		return false, nil
	}
	tgt, err := e.o.resumeExecution(context.Background(), ex, "follow up?")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if tgt.Addr != "sc-"+ex.ID+":4096" {
		t.Fatalf("addr = %q, want the restore container", tgt.Addr)
	}
	if got := e.rt.stoppedList(); len(got) == 0 || got[0] != "sb-"+ex.ID {
		t.Errorf("the unresponsive kept container was not stopped: %v", got)
	}
	if s, _ := e.store.GetSandbox(sb.ID); s != nil {
		t.Errorf("its sandbox row was kept: %+v", s)
	}
	for _, p := range e.agent.sentPrompts() {
		if strings.Contains(p, "sb-") {
			t.Errorf("prompt sent into the kept container")
		}
	}
}

// A kept container that passes the probe but then does not take the prompt
// (prompt_async timing out, as seen live): the turn moves to a fresh sc-
// container and completes there instead of failing.
func TestResumeKeptContainerPromptFailureRedoesTurnInRestore(t *testing.T) {
	e := newTestEnv(t)
	ex, _ := keptExec(t, e, 5*time.Minute)
	e.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("answer")}
	e.agent.addrErr = func(addr string) error {
		if strings.HasPrefix(addr, "sb-") {
			return errors.New("prompt async: context deadline exceeded (Client.Timeout exceeded while awaiting headers)")
		}
		return nil
	}
	if _, err := e.o.resumeExecution(context.Background(), ex, "follow up?"); err != nil {
		t.Fatalf("resume: %v", err)
	}
	waitFor(t, "the turn redone in sc-", func() bool {
		return strings.Contains(strings.Join(e.rt.callList(), ","), "preserve:sc-"+ex.ID)
	})
	if len(e.rt.suspended) != 1 || e.rt.suspended[0] != "sc-"+ex.ID {
		t.Fatalf("suspended = %v", e.rt.suspended)
	}
	sent := e.agent.sentPrompts()
	if len(sent) != 1 || !strings.Contains(sent[0], "follow up?") {
		t.Fatalf("prompts = %v", sent)
	}
}

// The probe waits for a session that is still finishing its last turn.
func TestKeptReadyWaitsForBusySession(t *testing.T) {
	e := newTestEnv(t)
	calls := 0
	e.agent.busyFn = func(string) (bool, error) { calls++; return calls < 3, nil }
	done := make(chan error, 1)
	go func() { done <- e.o.keptReady(turnContainer{addr: "sb-x:4096", sessionID: "s", oc: e.agent}) }()
	for i := 0; i < 50; i++ {
		select {
		case err := <-done:
			if err != nil || calls != 3 {
				t.Fatalf("keptReady = %v after %d probes", err, calls)
			}
			return
		default:
			e.clock.Advance(time.Second)
			time.Sleep(5 * time.Millisecond)
		}
	}
	t.Fatal("keptReady did not return")
}
