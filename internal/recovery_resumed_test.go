package internal

import (
	"context"
	"testing"
)

// The orchestrator restarts while an answered or woken turn is running. That
// turn's driver is gone; recovery must redo the turn from the preserved
// session with the same message, not requeue the whole execution (which
// would make a lead repeat its entire assignment).
func TestRecoverLostResumedTurnRedoesItFromThePreservedSession(t *testing.T) {
	for _, role := range []string{RoleLead, RoleWorker} {
		t.Run(role, func(t *testing.T) {
			w := newWSEnv(t)
			user := newTestAccount(t, w.store, "alice", "tok-a", false)
			ws, err := w.ws.CreateWorkstream(user.ID, "Ship it", "", "goal")
			if err != nil {
				t.Fatal(err)
			}
			ex := w.get(t, ws.LeadExecutionID)
			if role == RoleWorker {
				w.ws.CreateTask(ws.ID, "one", "")
				ex, err = w.ws.StartWorker(ws.ID, "TASK-1", "brief", "")
				if err != nil {
					t.Fatal(err)
				}
			}
			sb := &Sandbox{ID: "scbox001", Subdomain: "scx-" + ex.ID[:8], ContainerID: "sc-" + ex.ID, ContainerIP: "10.0.0.9",
				TemplateID: role, Password: "pw", Status: "running", LastActive: w.clock.Now(), CreatedAt: w.clock.Now()}
			if err := w.store.CreateSandbox(sb); err != nil {
				t.Fatal(err)
			}
			w.setState(t, ex, StateExecuting, map[string]any{
				"sandbox_id": sb.ID, "session_id": "continue-lost", "session_path": "/backup/" + role,
				"resume_message": "1 update(s) from your workstream",
				"chat_log":       string(chatLogJSON(t, ChatMessage{Role: "user", Content: "t"}, ChatMessage{Role: "assistant", Content: "earlier"})),
			})
			w.rt.setLive("sc-" + ex.ID)
			w.agent.asyncFn = func(ctx context.Context) error { return nil }
			w.agent.idleOnSub = true
			w.agent.messages = []SessionMessagesResponse{userMsg("q"), assistantReply("redone")}

			if err := w.o.RecoverOnStartup(context.Background()); err != nil {
				t.Fatal(err)
			}

			got := waitForState(t, w.testEnv, ex.ID, StateCompleted)
			if got.Attempt != 1 {
				t.Errorf("attempt = %d: recovery restarted the execution", got.Attempt)
			}
			w.agent.mu.Lock()
			calls := w.agent.asyncCalls
			w.agent.mu.Unlock()
			if calls != 1 {
				t.Errorf("PromptAsync calls = %d, want 1 (the redone turn)", calls)
			}
			removed := false
			for _, name := range w.rt.removedList() {
				if name == "sc-"+ex.ID {
					removed = true
				}
			}
			if !removed {
				t.Errorf("the dead turn's container was not cleared: removed %v", w.rt.removedList())
			}
			if m := w.store.ResumeMessage(ex.ID); m != "" {
				t.Errorf("resume message %q left behind after the turn finished", m)
			}
		})
	}
}

// An execution that is executing without a recorded resume turn is a first
// run and is still requeued (unchanged behavior).
func TestRecoverExecutingWithoutResumeMessageStillRequeues(t *testing.T) {
	w := newWSEnv(t)
	user := newTestAccount(t, w.store, "alice", "tok-a", false)
	ws, _ := w.ws.CreateWorkstream(user.ID, "Ship it", "", "goal")
	ex := w.get(t, ws.LeadExecutionID)
	w.setState(t, ex, StateExecuting, nil)
	if err := w.o.RecoverOnStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := w.get(t, ex.ID).State; got != StateQueued {
		t.Errorf("state = %s, want queued", got)
	}
}

func TestFinishedAssistantTurnNeedsTheLastMessageToBeADoneReply(t *testing.T) {
	done := func(m SessionMessagesResponse) SessionMessagesResponse {
		m.Info.Time = &MessageTime{Created: 1, Completed: 2}
		return m
	}
	running := func(m SessionMessagesResponse) SessionMessagesResponse {
		m.Info.Time = &MessageTime{Created: 1}
		return m
	}
	cases := []struct {
		name string
		msgs []SessionMessagesResponse
		want bool
	}{
		{"nothing yet", nil, false},
		{"only the prompt", []SessionMessagesResponse{userMsg("q")}, false},
		{"reply still running", []SessionMessagesResponse{userMsg("q"), running(assistantReply("partial"))}, false},
		{"reply finished", []SessionMessagesResponse{userMsg("q"), done(assistantReply("ok"))}, true},
		// The resume prompt is the last message until the agent answers it;
		// the earlier finished reply belongs to the turn before.
		{"resume prompt not answered yet", []SessionMessagesResponse{userMsg("q"), done(assistantReply("old")), userMsg("resume")}, false},
		{"reply without timing info counts as finished", []SessionMessagesResponse{userMsg("q"), assistantReply("ok")}, true},
	}
	for _, tc := range cases {
		_, ok, err := finishedAssistantTurn(tc.msgs)
		if err != nil || ok != tc.want {
			t.Errorf("%s: ok=%v err=%v, want ok=%v", tc.name, ok, err, tc.want)
		}
	}
	errMsg := done(assistantReply(""))
	errMsg.Info.Error = []byte(`{"name":"APIError","data":{"message":"boom","statusCode":401}}`)
	if _, _, err := finishedAssistantTurn([]SessionMessagesResponse{userMsg("q"), errMsg}); err == nil {
		t.Error("a reply that ended in a model error was not reported")
	}
}
