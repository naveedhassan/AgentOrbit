package internal

import (
	"net/http"
	"testing"
	"time"
)

func TestSettingsDefaultsAndMigration(t *testing.T) {
	w := newWSEnv(t)
	ws, err := w.ws.CreateWorkstream("", "T", "", "g")
	if err != nil {
		t.Fatal(err)
	}
	got, err := w.store.GetSettings(ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Autonomy != AutonomyLow || got.WorkerCap != DefaultWorkerCap {
		t.Errorf("defaults = %+v", got)
	}
	// Re-running the migration is a no-op (columns already exist).
	if err := w.store.migrateWorkstreams(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.store.GetSettings("nope"); err != ErrWorkstreamNotFound {
		t.Errorf("missing workstream err = %v", err)
	}
}

func TestSettingsPatchMergeKeepsUnknownKeys(t *testing.T) {
	w := newWSEnv(t)
	ws, _ := w.ws.CreateWorkstream("", "T", "", "g")
	if err := w.store.PatchSettings(ws.ID, map[string]any{"future_key": map[string]any{"a": 1}, "autonomy": "high"}); err != nil {
		t.Fatal(err)
	}
	if err := w.store.PatchSettings(ws.ID, map[string]any{"worker_cap": 2}); err != nil {
		t.Fatal(err)
	}
	got, _ := w.store.GetSettings(ws.ID)
	if got.Autonomy != AutonomyHigh || got.WorkerCap != 2 {
		t.Errorf("merged = %+v", got)
	}
	m, _ := w.store.rawSettings(ws.ID)
	if _, ok := m["future_key"]; !ok {
		t.Errorf("unknown key dropped: %v", m)
	}
	if err := w.store.PatchSettings(ws.ID, map[string]any{"future_key": nil}); err != nil {
		t.Fatal(err)
	}
	if m, _ := w.store.rawSettings(ws.ID); m["future_key"] != nil {
		t.Errorf("null did not delete: %v", m)
	}
	// invalid values are rejected and leave settings untouched
	for _, bad := range []map[string]any{{"autonomy": "reckless"}, {"worker_cap": 0}, {"worker_cap": "x"}} {
		if err := w.store.PatchSettings(ws.ID, bad); err == nil {
			t.Errorf("patch %v accepted", bad)
		}
	}
	if got, _ := w.store.GetSettings(ws.ID); got.Autonomy != AutonomyHigh || got.WorkerCap != 2 {
		t.Errorf("settings changed by rejected patch: %+v", got)
	}
}

func TestWorkstreamPatchAndStateRoutes(t *testing.T) {
	s, e, _ := newAuthServer(t)
	ws := createWS(t, s, "tok-a")
	path := "/api/workstreams/" + ws.ID

	if c := do(s, "PATCH", path, "tok-b", `{"title":"x"}`).Code; c != http.StatusNotFound {
		t.Errorf("other user PATCH = %d, want 404", c)
	}
	if c := do(s, "POST", path+"/state", "tok-b", `{"state":"paused"}`).Code; c != http.StatusNotFound {
		t.Errorf("other user state = %d, want 404", c)
	}
	if c := do(s, "PATCH", path, "", `{"title":"x"}`).Code; c != http.StatusUnauthorized {
		t.Errorf("anonymous PATCH = %d, want 401", c)
	}
	w := do(s, "PATCH", path, "tok-a", `{"title":"Renamed","pinned":true,"settings":{"autonomy":"medium"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH = %d %s", w.Code, w.Body)
	}
	got, _ := e.store.GetWorkstream(ws.ID)
	if got.Title != "Renamed" || !got.Pinned {
		t.Errorf("workstream = %+v", got)
	}
	if st, _ := e.store.GetSettings(ws.ID); st.Autonomy != AutonomyMedium {
		t.Errorf("settings = %+v", st)
	}
	for _, body := range []string{`{"title":"  "}`, `{"settings":{"autonomy":"x"}}`, `nope`} {
		if c := do(s, "PATCH", path, "tok-a", body).Code; c != http.StatusBadRequest {
			t.Errorf("PATCH %s = %d, want 400", body, c)
		}
	}
	// a rejected request leaves the title alone
	if got, _ := e.store.GetWorkstream(ws.ID); got.Title != "Renamed" {
		t.Errorf("title = %q", got.Title)
	}

	for _, st := range []string{"paused", "active", "archived"} {
		if c := do(s, "POST", path+"/state", "tok-a", `{"state":"`+st+`"}`).Code; c != http.StatusOK {
			t.Fatalf("state %s = %d", st, c)
		}
		if got, _ := e.store.GetWorkstream(ws.ID); got.State != st {
			t.Errorf("state = %q, want %q", got.State, st)
		}
	}
	for _, st := range []string{"completed", "bogus", ""} {
		if c := do(s, "POST", path+"/state", "tok-a", `{"state":"`+st+`"}`).Code; c != http.StatusBadRequest {
			t.Errorf("state %q = %d, want 400", st, c)
		}
	}
}

func TestWorkstreamWakeParkedWhilePausedAndResumed(t *testing.T) {
	w := newWakeEnv(t)
	if err := w.ws.SetState(w.wsID, WorkstreamPaused); err != nil {
		t.Fatal(err)
	}
	w.report(t, "done", "TASK-1", "built")
	w.clock.release()
	time.Sleep(50 * time.Millisecond)
	if got := w.resumer.messages(); len(got) != 0 {
		t.Fatalf("paused workstream woke its lead: %v", got)
	}
	if pending, _ := w.store.UndeliveredEvents(w.wsID); len(pending) != 1 {
		t.Fatalf("pending = %d, want 1 kept for resume", len(pending))
	}
	if err := w.ws.SetState(w.wsID, WorkstreamActive); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "resume after unpause", func() bool { return len(w.resumer.messages()) == 1 })
}

// The scheduler enforces the worker_cap column, so a cap set through settings
// (the settings panel, a starter) must reach it.
func TestSettingsWorkerCapReachesTheSchedulerColumn(t *testing.T) {
	w := newWSEnv(t)
	ws, err := w.ws.CreateWorkstream("", "T", "", "g")
	if err != nil {
		t.Fatal(err)
	}
	column := func() int {
		var n int
		if err := w.store.db.QueryRow(`SELECT worker_cap FROM workstreams WHERE id = ?`, ws.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if column() != DefaultWorkerCap {
		t.Fatalf("starting column = %d", column())
	}
	if err := w.store.PatchSettings(ws.ID, map[string]any{"worker_cap": 2}); err != nil {
		t.Fatal(err)
	}
	if column() != 2 {
		t.Errorf("column after patch = %d, want 2", column())
	}
	// An unrelated patch leaves the column alone.
	if err := w.store.PatchSettings(ws.ID, map[string]any{"autonomy": "medium"}); err != nil || column() != 2 {
		t.Errorf("unrelated patch changed the column to %d (err %v)", column(), err)
	}
	// An invalid cap is rejected before anything is written.
	if err := w.store.PatchSettings(ws.ID, map[string]any{"worker_cap": 0}); err == nil || column() != 2 {
		t.Errorf("invalid cap: err %v, column %d", err, column())
	}
	// Removing the key falls back to the default in both places.
	if err := w.store.PatchSettings(ws.ID, map[string]any{"worker_cap": nil}); err != nil || column() != DefaultWorkerCap {
		t.Errorf("deleted cap: err %v, column %d", err, column())
	}
}

func TestPatchSettingsNotificationsKeepSecret(t *testing.T) {
	w := newWSEnv(t)
	ws, _ := w.newWorkstream(t, "10.0.0.2")
	secretOf := func() (string, bool) {
		raw, _ := w.store.rawSettings(ws.ID)
		n, _ := raw["notifications"].(map[string]any)
		_, hasSet := n["webhook_secret_set"]
		s, _ := n["webhook_secret"].(string)
		return s, hasSet
	}
	patch := func(n map[string]any) {
		t.Helper()
		if err := w.store.PatchSettings(ws.ID, map[string]any{"notifications": n}); err != nil {
			t.Fatal(err)
		}
	}
	patch(map[string]any{"channels": []string{"in_app", "webhook"}, "webhook_url": "https://example.com/h", "webhook_secret": "s3cret"})
	patch(map[string]any{"level": "questions"})
	if sec, _ := secretOf(); sec != "s3cret" {
		t.Fatalf("level change wiped the secret: %q", sec)
	}
	st, _ := w.store.GetSettings(ws.ID)
	if st.Notifications.Level != "questions" || st.Notifications.WebhookURL != "https://example.com/h" {
		t.Fatalf("merge lost fields: %+v", st.Notifications)
	}
	// An empty secret and the view-only flag (as a masked API view round trip sends) change nothing.
	patch(map[string]any{"webhook_secret": "", "webhook_secret_set": true})
	if sec, set := secretOf(); sec != "s3cret" || set {
		t.Fatalf("secret %q, webhook_secret_set stored = %v", sec, set)
	}
	patch(map[string]any{"webhook_secret": "rotated"})
	if sec, _ := secretOf(); sec != "rotated" {
		t.Fatalf("rotate: %q", sec)
	}
	patch(map[string]any{"webhook_secret": nil})
	if sec, _ := secretOf(); sec != "" {
		t.Fatalf("null did not clear: %q", sec)
	}
	// A whole-object null still removes the notifications block.
	if err := w.store.PatchSettings(ws.ID, map[string]any{"notifications": nil}); err != nil {
		t.Fatal(err)
	}
	if raw, _ := w.store.rawSettings(ws.ID); raw["notifications"] != nil {
		t.Errorf("notifications not deleted: %v", raw["notifications"])
	}
}
