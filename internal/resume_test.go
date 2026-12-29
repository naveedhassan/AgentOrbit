package internal

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func chatLogJSON(t *testing.T, msgs ...ChatMessage) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(msgs)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// waitFor polls cond for up to 5s (the resume goroutines are asynchronous).
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func completedExec(t *testing.T, e *testEnv, sessionPath string, withChat bool) *Execution {
	t.Helper()
	ex := e.newExec(t, "auto", StateCompleted)
	ex.SessionID = "ses-old"
	if sessionPath != "" {
		ex.SessionPath = sessionPath
		if err := e.store.UpdateSessionPath(ex.ID, sessionPath); err != nil {
			t.Fatal(err)
		}
	}
	if withChat {
		ex.ChatLog = chatLogJSON(t,
			ChatMessage{Role: "user", Content: "original task"},
			ChatMessage{Role: "assistant", Content: "all done"})
	}
	return ex
}

func TestResumeRestorePath(t *testing.T) {
	e := newTestEnv(t)
	ex := completedExec(t, e, "/backup/path", true)
	e.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("answer")}

	tgt, err := e.o.resumeExecution(context.Background(), ex, "follow up?")
	if err != nil {
		t.Fatalf("resumeExecution: %v", err)
	}
	if tgt.Addr != "sc-"+ex.ID+":4096" || tgt.Password == "" || tgt.SessionID == "" {
		t.Fatalf("unexpected target %+v", tgt)
	}
	name := "sc-" + ex.ID
	waitFor(t, "container stop after continuation", func() bool { return len(e.rt.stoppedList()) > 0 })

	want := []string{"restore:" + name, "setup:" + name, "start:" + name, "preserve:" + name}
	got := e.rt.callList()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	if len(e.rt.suspended) != 1 || e.rt.suspended[0] != name {
		t.Fatalf("suspended = %v", e.rt.suspended)
	}
	prompts := e.agent.sentPrompts()
	if len(prompts) != 1 || !strings.Contains(prompts[0], "New follow-up question: follow up?") {
		t.Fatalf("prompts = %v", prompts)
	}
	if got := e.get(t, ex.ID).SessionPath; got != sessionBackupPath(e.cfg.DataRoot, ex.ID) {
		t.Fatalf("session path not re-preserved: %q", got)
	}
}

func TestResumeRestoreFailureStopsContainer(t *testing.T) {
	e := newTestEnv(t)
	e.rt.restoreErr = context.DeadlineExceeded
	ex := completedExec(t, e, "/backup/path", true)

	if _, err := e.o.resumeExecution(context.Background(), ex, "hi"); err == nil || !strings.Contains(err.Error(), "restore session") {
		t.Fatalf("err = %v", err)
	}
	if got := e.rt.stoppedList(); len(got) != 1 || got[0] != "sc-"+ex.ID {
		t.Fatalf("stopped = %v", got)
	}
}

func TestResumePendingRestorePath(t *testing.T) {
	e := newTestEnv(t)
	ex := completedExec(t, e, "/backup/path", true)

	e.o.PreRestoreExecution(ex)
	name := "sc-" + ex.ID
	if got := e.rt.callList(); strings.Join(got, ",") != "restore:"+name+",setup:"+name+",start:"+name {
		t.Fatalf("pre-restore calls = %v", got)
	}
	if len(e.rt.suspended) != 1 {
		t.Fatalf("suspended = %v", e.rt.suspended)
	}

	tgt, err := e.o.resumeExecution(context.Background(), ex, "now what")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if tgt.Addr != name+":4096" {
		t.Fatalf("addr = %q", tgt.Addr)
	}
	// The pending container is reused: no second create.
	if len(e.rt.suspended) != 1 {
		t.Fatalf("pending path created another container: %v", e.rt.suspended)
	}
	waitFor(t, "preserve after pending continuation", func() bool {
		return strings.Contains(strings.Join(e.rt.callList(), ","), "preserve:"+name)
	})
	if _, ok := e.o.pendingRestores.Load(ex.ID); ok {
		t.Fatal("pending restore not consumed")
	}
}

func TestResumeExpiredPendingFallsThroughToRestore(t *testing.T) {
	e := newTestEnv(t)
	ex := completedExec(t, e, "/backup/path", true)
	e.o.PreRestoreExecution(ex)
	e.clock.Advance(11 * time.Minute)

	if _, err := e.o.resumeExecution(context.Background(), ex, "late"); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got := e.rt.stoppedList(); len(got) == 0 {
		t.Fatal("expired pending container was not stopped")
	}
	if len(e.rt.suspended) != 2 {
		t.Fatalf("want a fresh restore container, suspended = %v", e.rt.suspended)
	}
}

func TestResumeLiveContainerPath(t *testing.T) {
	e := newTestEnv(t)
	ex := completedExec(t, e, "", true)
	sb := e.newSandbox(t, ex, "10.0.0.5")
	ex.SandboxID = sb.ID
	if err := e.store.UpdateExecution(ex); err != nil {
		t.Fatal(err)
	}
	e.rt.setLive("sb-" + ex.ID)

	tgt, err := e.o.resumeExecution(context.Background(), ex, "steer")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if tgt.Addr != "sb-"+ex.ID+":4096" || tgt.SessionID != "ses-old" || tgt.Password != sb.Password {
		t.Fatalf("target = %+v", tgt)
	}
	waitFor(t, "live send", func() bool { return len(e.agent.sentPrompts()) == 1 })
	if p := e.agent.sentPrompts()[0]; p != "steer" {
		t.Fatalf("prompt = %q, want raw message", p)
	}
	if len(e.rt.suspended) != 0 || len(e.rt.callList()) != 0 {
		t.Fatalf("live path must not touch the runtime seams: %v", e.rt.callList())
	}
}

func TestResumeLiveContainerWithoutSandboxFails(t *testing.T) {
	e := newTestEnv(t)
	ex := completedExec(t, e, "", true)
	ex.SandboxID = "missing"
	e.rt.setLive("sb-" + ex.ID)
	if _, err := e.o.resumeExecution(context.Background(), ex, "x"); err == nil || !strings.Contains(err.Error(), "sandbox not found") {
		t.Fatalf("err = %v", err)
	}
}

func TestResumeReplayPath(t *testing.T) {
	e := newTestEnv(t)
	ex := completedExec(t, e, "", true)
	e.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("replayed")}

	tgt, err := e.o.resumeExecution(context.Background(), ex, "again")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	name := "sc-" + ex.ID
	if tgt.Addr != name+":4096" {
		t.Fatalf("addr = %q", tgt.Addr)
	}
	waitFor(t, "send", func() bool { return len(e.agent.sentPrompts()) == 1 })
	// Replay does not restore a session or re-preserve it.
	if got := strings.Join(e.rt.callList(), ","); got != "setup:"+name+",start:"+name {
		t.Fatalf("calls = %s", got)
	}
	if !strings.Contains(e.agent.sentPrompts()[0], "New follow-up question: again") {
		t.Fatalf("prompt = %q", e.agent.sentPrompts()[0])
	}
}

func TestResumeNoHistoryFails(t *testing.T) {
	e := newTestEnv(t)
	ex := completedExec(t, e, "", false)
	if _, err := e.o.resumeExecution(context.Background(), ex, "x"); err == nil || !strings.Contains(err.Error(), "no conversation history") {
		t.Fatalf("err = %v", err)
	}
}

func TestContinueExecutionCapAndReopen(t *testing.T) {
	e := newTestEnv(t)
	ex := completedExec(t, e, "", false) // no history: resume fails after the count is taken

	for i := 0; i < defaultContinuationCap; i++ {
		_, _, _, err := e.o.ContinueExecution(context.Background(), ex, "x", nil)
		if err == nil || strings.Contains(err.Error(), "maximum continuations") {
			t.Fatalf("attempt %d: err = %v", i, err)
		}
	}
	_, _, _, err := e.o.ContinueExecution(context.Background(), ex, "x", nil)
	if err == nil || !strings.Contains(err.Error(), "maximum continuations (10) reached") {
		t.Fatalf("err = %v", err)
	}

	// A fresh orchestrator over the same database (a restart) keeps the count.
	o2 := NewOrchestrator(e.store, e.rt, nil, e.tmpls, e.cfg, e.broker, nil, map[string]DeliveryAdapter{}, nil)
	o2.newAgent = e.agent.factory()
	o2.clock = e.clock
	if _, _, _, err := o2.ContinueExecution(context.Background(), ex, "x", nil); err == nil || !strings.Contains(err.Error(), "maximum continuations") {
		t.Fatalf("cap reset after restart: %v", err)
	}
	if n, _ := e.store.GetContinuations(ex.ID); n != defaultContinuationCap {
		t.Fatalf("continuations = %d", n)
	}
}

func TestContinuationCapPerExecutionOverride(t *testing.T) {
	e := newTestEnv(t)
	ex := completedExec(t, e, "", false)
	if err := e.store.SetContinuationCap(ex.ID, 2); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, ok, err := e.store.TryIncrementContinuation(ex.ID, defaultContinuationCap); err != nil || !ok {
			t.Fatalf("increment %d: ok=%v err=%v", i, ok, err)
		}
	}
	if n, ok, _ := e.store.TryIncrementContinuation(ex.ID, defaultContinuationCap); ok || n != 2 {
		t.Fatalf("third increment: n=%d ok=%v", n, ok)
	}
	// resumeExecution itself applies no cap.
	if _, err := e.o.resumeExecution(context.Background(), ex, "x"); err == nil || strings.Contains(err.Error(), "maximum") {
		t.Fatalf("err = %v", err)
	}
}
