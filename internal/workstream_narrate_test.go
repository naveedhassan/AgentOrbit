package internal

import (
	"fmt"
	"strings"
	"testing"
)

func msgUpdated(id, role string) (string, string) {
	return "message.updated", fmt.Sprintf(`{"info":{"id":%q,"role":%q}}`, id, role)
}

func textPart(id, msg, text string, end int) (string, string) {
	return "message.part.updated", fmt.Sprintf(`{"part":{"id":%q,"messageID":%q,"type":"text","text":%q,"time":{"start":1,"end":%d}}}`, id, msg, text, end)
}

func feedMessages(t *testing.T, w *wsEnv, wsID string) []string {
	t.Helper()
	var out []string
	for _, a := range activityRows(t, w.store, wsID) {
		if a.Kind == ActivityEvent && a.Name == "message" {
			out = append(out, a.Summary)
		}
	}
	return out
}

func TestLeadNarrationWritesEachTextPartAsItFinishes(t *testing.T) {
	w := newWSEnv(t)
	ws, _ := w.newWorkstream(t, "10.0.0.2")
	ch := w.ws.Subscribe(ws.ID)
	hook := w.ws.leadNarrator(ws.LeadExecutionID)
	if hook == nil {
		t.Fatal("a lead must be narrated")
	}

	hook(msgUpdated("m0", "user"))
	hook(textPart("p0", "m0", "the prompt, not narration", 5)) // a user part
	hook(msgUpdated("m1", "assistant"))
	hook(textPart("p1", "m1", "Let me create", 0))            // still streaming
	hook(textPart("p1", "m1", "Let me create the tasks.", 9)) // finished
	hook(textPart("p1", "m1", "Let me create the tasks.", 9)) // repeated update
	if got := feedMessages(t, w, ws.ID); len(got) != 1 || got[0] != "Let me create the tasks." {
		t.Fatalf("feed = %q, want one finished part", got)
	}
	select {
	case c := <-ch:
		if c.Kind != "activity" {
			t.Errorf("published %q", c.Kind)
		}
	default:
		t.Error("an open chat was not told to refresh")
	}

	// Two more parts: one finished late, one never finished (flushed at idle).
	hook(textPart("p2", "m1", "Starting workers.", 0))
	hook(textPart("p3", "m1", "Done for now.", 0))
	hook("message.part.updated", `{"part":{"id":"s1","messageID":"m1","type":"step-finish"}}`)
	hook("session.idle", `{}`)
	got := feedMessages(t, w, ws.ID)
	want := []string{"Let me create the tasks.", "Starting workers.", "Done for now."}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("feed = %q, want %q", got, want)
	}
}

func TestLeadNarrationLeavesWorkersAlone(t *testing.T) {
	w := newWSEnv(t)
	ws, leadSb := w.newWorkstream(t, "10.0.0.2")
	w.call(t, leadSb, "create_task", `{"title":"A"}`)
	w.call(t, leadSb, "start_worker", `{"task_id":"TASK-1","brief":"x"}`)
	task, _ := w.ws.GetTask(ws.ID, "TASK-1")
	if hook := w.ws.leadNarrator(task.OwnerExecutionID); hook != nil {
		t.Error("a worker must not be narrated into the orchestrator chat")
	}
}

func TestClosingMessageIsNotWrittenTwiceAfterLiveNarration(t *testing.T) {
	w := newWSEnv(t)
	ws, _ := w.newWorkstream(t, "10.0.0.2")
	lead := w.get(t, ws.LeadExecutionID)
	hook := w.ws.leadNarrator(lead.ID)
	hook(msgUpdated("m1", "assistant"))
	hook(textPart("p1", "m1", "All done.", 7))

	w.setState(t, lead, StateCompleted, map[string]any{
		"output": `{"parts":[{"type":"text","text":"All done."}]}`})
	w.ws.onExecutionTransition(w.get(t, lead.ID), StateCompleted)
	if got := feedMessages(t, w, ws.ID); len(got) != 1 {
		t.Fatalf("feed = %q, want the closing message once", got)
	}
}

func TestRepeatedNarrationAcrossTurnsIsNotSuppressed(t *testing.T) {
	w := newWSEnv(t)
	ws, _ := w.newWorkstream(t, "10.0.0.2")
	for turn := 0; turn < 2; turn++ {
		hook := w.ws.leadNarrator(ws.LeadExecutionID) // a new hook per turn
		hook(msgUpdated("m1", "assistant"))
		hook(textPart("p1", "m1", "Ready.", 7))
	}
	if got := feedMessages(t, w, ws.ID); len(got) != 2 {
		t.Fatalf("feed = %q, want both turns' Ready.", got)
	}
}
