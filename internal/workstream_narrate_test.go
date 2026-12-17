package internal

import (
	"fmt"
	"strings"
	"testing"
	"time"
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

func TestCleanNarrationDropsLeadingReasoningOnly(t *testing.T) {
	cases := []struct {
		name, in string
		final    bool
		want     string
	}{
		{"plain text is kept", "Creating the tasks now.", true, "Creating the tasks now."},
		{"reasoning then answer", "The user wants me to count. I should just answer.\n\n#902 is merged.", true, "#902 is merged."},
		{"two reasoning paragraphs", "The user asked X.\n\nThe user's also said Y.\n\nDone: both.", true, "Done: both."},
		{"only reasoning, final keeps it", "The user answered \"yes\". My assignment says to quote it.", true, "The user answered \"yes\". My assignment says to quote it."},
		{"only reasoning, draft waits", "The user wants me to count.", false, ""},
		{"reasoning in the middle stays", "Plan.\n\nThe user wants two files.", true, "Plan.\n\nThe user wants two files."},
		{"first person narration stays", "Let me start by creating the tasks.", true, "Let me start by creating the tasks."},
		{"a word that merely starts with the", "Theusers table is empty.", true, "Theusers table is empty."},
	}
	for _, c := range cases {
		if got := cleanNarration(c.in, c.final); got != c.want {
			t.Errorf("%s: cleanNarration(%q, %v) = %q, want %q", c.name, c.in, c.final, got, c.want)
		}
	}
}

func deltaEv(msg, part, delta string) (string, string) {
	return "message.part.delta", fmt.Sprintf(`{"messageID":%q,"partID":%q,"field":"text","delta":%q}`, msg, part, delta)
}

// drafts drains the draft changes seen so far.
func drafts(ch chan WorkstreamChange) []string {
	var out []string
	for {
		select {
		case c := <-ch:
			if c.Kind == "draft" {
				out = append(out, c.Text)
			}
		default:
			return out
		}
	}
}

func TestLeadTextStreamsAsDraftsThenIsReplacedByTheMessage(t *testing.T) {
	old := draftInterval
	draftInterval = 0
	defer func() { draftInterval = old }()

	w := newWSEnv(t)
	ws, _ := w.newWorkstream(t, "10.0.0.2")
	ch := w.ws.Subscribe(ws.ID)
	hook := w.ws.leadNarrator(ws.LeadExecutionID)

	hook(msgUpdated("m1", "assistant"))
	hook("message.part.updated", `{"part":{"id":"r1","messageID":"m1","type":"reasoning","text":""}}`)
	hook(deltaEv("m1", "r1", "thinking hard")) // a reasoning part is never streamed
	hook("message.part.updated", `{"part":{"id":"p1","messageID":"m1","type":"text","text":""}}`)
	hook(deltaEv("m1", "p1", "Creating "))
	hook(deltaEv("m1", "p1", "the "))
	hook(deltaEv("m1", "p1", "tasks."))
	got := drafts(ch)
	want := []string{"Creating", "Creating the", "Creating the tasks."}
	// A trailing space is trimmed by cleanNarration, so compare trimmed.
	if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("drafts = %q, want %q", got, want)
	}

	hook(textPart("p1", "m1", "Creating the tasks.", 9)) // finished
	if rows := feedMessages(t, w, ws.ID); len(rows) != 1 || rows[0] != "Creating the tasks." {
		t.Fatalf("feed = %q", rows)
	}
	var cleared bool
	for {
		select {
		case c := <-ch:
			if c.Kind == "draft" && c.Text == "" {
				cleared = true
			}
			continue
		default:
		}
		break
	}
	if !cleared {
		t.Error("the draft was not cleared when the message was written")
	}
}

func TestStreamingHidesReasoningUntilTheAnswerStarts(t *testing.T) {
	old := draftInterval
	draftInterval = 0
	defer func() { draftInterval = old }()

	w := newWSEnv(t)
	ws, _ := w.newWorkstream(t, "10.0.0.2")
	ch := w.ws.Subscribe(ws.ID)
	hook := w.ws.leadNarrator(ws.LeadExecutionID)
	hook(msgUpdated("m1", "assistant"))
	hook("message.part.updated", `{"part":{"id":"p1","messageID":"m1","type":"text","text":""}}`)
	hook(deltaEv("m1", "p1", "The user wants me to count."))
	if got := drafts(ch); len(got) != 0 {
		t.Fatalf("reasoning was streamed: %q", got)
	}
	hook(deltaEv("m1", "p1", "\n\n#902 is merged."))
	if got := drafts(ch); len(got) != 1 || got[0] != "#902 is merged." {
		t.Fatalf("drafts = %q", got)
	}
	hook(textPart("p1", "m1", "The user wants me to count.\n\n#902 is merged.", 9))
	if rows := feedMessages(t, w, ws.ID); len(rows) != 1 || rows[0] != "#902 is merged." {
		t.Fatalf("feed = %q, want the reasoning dropped", rows)
	}
}

func TestDraftsAreThrottledWithATrailingSend(t *testing.T) {
	old := draftInterval
	draftInterval = 60 * time.Millisecond
	defer func() { draftInterval = old }()

	w := newWSEnv(t)
	ws, _ := w.newWorkstream(t, "10.0.0.2")
	ch := w.ws.Subscribe(ws.ID)
	hook := w.ws.leadNarrator(ws.LeadExecutionID)
	hook(msgUpdated("m1", "assistant"))
	hook("message.part.updated", `{"part":{"id":"p1","messageID":"m1","type":"text","text":""}}`)
	for _, d := range []string{"a", "b", "c", "d"} {
		hook(deltaEv("m1", "p1", d))
	}
	if got := drafts(ch); len(got) != 1 || got[0] != "a" {
		t.Fatalf("burst sent %q, want only the first immediately", got)
	}
	time.Sleep(200 * time.Millisecond)
	if got := drafts(ch); len(got) != 1 || got[0] != "abcd" {
		t.Fatalf("trailing draft = %q, want the whole text once", got)
	}
}

func TestDraftChangesAreNotSequencedOrReplayed(t *testing.T) {
	w := newWSEnv(t)
	ws, _ := w.newWorkstream(t, "10.0.0.2")
	w.ws.publish(ws.ID, WorkstreamChange{Kind: "tasks"})
	before := w.ws.seq[ws.ID]
	ch := w.ws.Subscribe(ws.ID)
	w.ws.publishDraft(ws.ID, "p1", "hello")
	c := <-ch
	if c.Kind != "draft" || c.Text != "hello" || c.Seq != 0 {
		t.Errorf("draft = %+v", c)
	}
	if w.ws.seq[ws.ID] != before {
		t.Error("a draft must not take a sequence number")
	}
	if missed, _ := w.ws.ChangesSince(ws.ID, 0); len(missed) != int(before) {
		t.Errorf("the replay buffer holds %d changes, want %d (no drafts)", len(missed), before)
	}
}

func TestClosingMessageWithALeadInIsNotWrittenAgain(t *testing.T) {
	w := newWSEnv(t)
	ws, _ := w.newWorkstream(t, "10.0.0.2")
	hook := w.ws.leadNarrator(ws.LeadExecutionID)
	body := "The sky is blue because sunlight scatters off air molecules."
	hook(msgUpdated("m1", "assistant"))
	hook(textPart("p1", "m1", body, 9))
	w.ws.recordLeadText(ws.ID, ws.LeadExecutionID, "Let me do both.\n"+body, true)
	if rows := feedMessages(t, w, ws.ID); len(rows) != 1 {
		t.Fatalf("feed = %q, want the message once", rows)
	}
}
