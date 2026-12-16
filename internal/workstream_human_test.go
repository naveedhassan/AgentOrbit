package internal

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func (w *wakeEnv) say(t *testing.T, text string) {
	t.Helper()
	if err := w.ws.SendMessage(w.wsID, "u1", text); err != nil {
		t.Fatal(err)
	}
}

func TestHumanMessageWakesLeadAfterOneSecond(t *testing.T) {
	w := newWakeEnv(t)
	w.say(t, "please add dark mode")
	if got := w.resumer.messages(); len(got) != 0 {
		t.Fatalf("resumed before the debounce: %v", got)
	}
	w.clock.release()
	waitFor(t, "resume", func() bool { return len(w.resumer.messages()) == 1 })
	if waits := w.clock.Waits(); len(waits) != 1 || waits[0] != HumanWakeDebounce {
		t.Errorf("waits = %v, want [1s]", waits)
	}
	if msg := w.resumer.messages()[0]; !strings.Contains(msg, "The user wrote: please add dark mode") {
		t.Errorf("message = %s", msg)
	}
	rows := activityRows(t, w.store, w.wsID)
	var human int
	for _, r := range rows {
		if r.Kind == ActivityHumanMessage {
			human++
		}
	}
	if human != 1 || len(rows) != 1 {
		t.Errorf("activity rows = %+v", rows)
	}
}

func TestHumanMessageWhileBusyDeliversAfterTurn(t *testing.T) {
	w := newWakeEnv(t)
	w.clock.release()
	w.report(t, "done", "TASK-1", "first")
	waitFor(t, "first resume", func() bool { return len(w.resumer.messages()) == 1 })
	w.say(t, "also fix the footer")
	time.Sleep(30 * time.Millisecond)
	if n := len(w.resumer.messages()); n != 1 {
		t.Fatalf("resumed while the lead was busy (%d)", n)
	}
	w.ws.onResumeDone(w.lead.ID)
	waitFor(t, "second resume", func() bool { return len(w.resumer.messages()) == 2 })
	if msg := w.resumer.messages()[1]; !strings.Contains(msg, "also fix the footer") {
		t.Errorf("message = %s", msg)
	}
}

func TestHumanMessagesBatchAndListFirst(t *testing.T) {
	w := newWakeEnv(t)
	w.report(t, "done", "TASK-1", "built")
	w.say(t, "one")
	w.say(t, "two")
	w.clock.release()
	waitFor(t, "one resume", func() bool { return len(w.resumer.messages()) == 1 })
	msg := w.resumer.messages()[0]
	i1, i2, it := strings.Index(msg, "The user wrote: one"), strings.Index(msg, "The user wrote: two"), strings.Index(msg, "TASK-1 done")
	if i1 < 0 || i2 < i1 || it < i2 {
		t.Errorf("order wrong:\n%s", msg)
	}
	time.Sleep(20 * time.Millisecond)
	if n := len(w.resumer.messages()); n != 1 {
		t.Errorf("resumes = %d, want 1", n)
	}
}

func TestHumanMessageRestartRecoveryRedelivers(t *testing.T) {
	w := newWakeEnv(t)
	w.clock.release()
	w.resumer.err = http.ErrServerClosed // first delivery fails: stays queued
	w.say(t, "survive a restart")
	waitFor(t, "failed attempt", func() bool {
		w.ws.wakeMu.Lock()
		defer w.ws.wakeMu.Unlock()
		return !w.ws.leadBusy[w.wsID] && !w.ws.scheduled[w.wsID]
	})
	if pending, _ := w.store.UndeliveredEvents(w.wsID); len(pending) != 1 {
		t.Fatalf("pending = %d, want 1", len(pending))
	}
	w.resumer.mu.Lock()
	w.resumer.err = nil
	w.resumer.mu.Unlock()
	w.ws.RecoverWakes()
	waitFor(t, "recovered", func() bool { return len(w.resumer.messages()) == 1 })
	if !strings.Contains(w.resumer.messages()[0], "survive a restart") {
		t.Errorf("message = %v", w.resumer.messages())
	}
}

func TestHumanMessageRouteOwnerAndValidation(t *testing.T) {
	s, e, _ := newAuthServer(t)
	ws := createWS(t, s, "tok-a")
	path := "/api/workstreams/" + ws.ID + "/messages"
	if c := do(s, "POST", path, "tok-b", `{"text":"hi"}`).Code; c != http.StatusNotFound {
		t.Errorf("other user = %d, want 404", c)
	}
	if c := do(s, "POST", path, "", `{"text":"hi"}`).Code; c != http.StatusUnauthorized {
		t.Errorf("anonymous = %d, want 401", c)
	}
	if c := do(s, "POST", path, "tok-a", `{"text":"  "}`).Code; c != http.StatusBadRequest {
		t.Errorf("empty = %d, want 400", c)
	}
	if c := do(s, "POST", path, "tok-a", `{"text":"hello lead","queue":true}`).Code; c != http.StatusAccepted {
		t.Fatalf("POST = %d", c)
	}
	pending, _ := e.store.UndeliveredEvents(ws.ID)
	if len(pending) != 1 || pending[0].Kind != EventHumanMessage || !strings.Contains(pending[0].Payload, "hello lead") {
		t.Errorf("pending = %+v", pending)
	}
}
