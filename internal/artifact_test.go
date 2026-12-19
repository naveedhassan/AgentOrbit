package internal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeArtifact(t *testing.T, dataDir, execID, name string) string {
	t.Helper()
	dir := filepath.Join(dataDir, "artifacts", execID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestArtifactCollectRecoveryUsesExecutionDir(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateCollecting)
	sb := e.newSandbox(t, ex, "10.9.0.1")
	e.setState(t, ex, StateCollecting, map[string]any{"sandbox_id": sb.ID})
	ex.SandboxID = sb.ID
	p := writeArtifact(t, e.dataDir, ex.ID, "out.txt")

	e.o.recoverCollecting(context.Background(), ex)

	got := e.get(t, ex.ID)
	if len(got.Artifacts) != 1 || got.Artifacts[0] != p {
		t.Errorf("artifacts = %v, want [%s]", got.Artifacts, p)
	}
}

func TestArtifactGCRemovesExpiredExecutionDir(t *testing.T) {
	e := newTestEnv(t)
	old := e.newExec(t, "auto", StateCompleted)
	fresh := e.newExec(t, "auto", StateCompleted)
	running := e.newExec(t, "auto", StateExecuting)
	for _, ex := range []*Execution{old, fresh, running} {
		writeArtifact(t, e.dataDir, ex.ID, "a.txt")
	}
	ts := func(d time.Duration) string { return e.clock.Now().Add(-d).Format(timeFormat) }
	e.store.db.Exec(`UPDATE executions SET updated_at = ? WHERE id = ?`, ts(48*time.Hour), old.ID)
	e.store.db.Exec(`UPDATE executions SET updated_at = ? WHERE id = ?`, ts(48*time.Hour), running.ID)
	e.store.db.Exec(`UPDATE executions SET updated_at = ? WHERE id = ?`, ts(time.Minute), fresh.ID)
	e.cfg.ArtifactRetentionDefault = "24h"
	e.cfg.SessionRetention = "720h"

	processArtifactGC(e.store, e.cfg, e.tmpls)

	exists := func(id string) bool {
		_, err := os.Stat(filepath.Join(e.dataDir, "artifacts", id))
		return err == nil
	}
	if exists(old.ID) {
		t.Error("expired execution artifacts should be removed")
	}
	if !exists(fresh.ID) {
		t.Error("fresh execution artifacts must stay")
	}
	if !exists(running.ID) {
		t.Error("artifacts of a non-terminal execution must stay")
	}
}

func TestArtifactHandlersResolveSandboxToExecutionDir(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateExecuting)
	sb := e.newSandbox(t, ex, "10.9.0.1")
	owner := newTestAccount(t, e.store, "artifact-owner", "tok-art", false)
	e.setState(t, ex, StateExecuting, map[string]any{"sandbox_id": sb.ID, "user_id": owner.ID})
	writeArtifact(t, e.dataDir, ex.ID, "report.txt")
	e.cfg.ArtifactMaxDownloadSize = 1 << 20
	s := &Server{store: e.store, cfg: e.cfg}
	withUser := func(r *http.Request) *http.Request {
		return r.WithContext(context.WithValue(r.Context(), userCtxKey, owner))
	}

	rec := httptest.NewRecorder()
	s.handleArtifactList(rec, withUser(httptest.NewRequest("GET", "/api/sandbox/"+sb.ID+"/artifacts", nil)), sb.ID)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "report.txt") {
		t.Errorf("list = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	s.handleArtifactDownload(rec, withUser(httptest.NewRequest("GET", "/x", nil)), sb.ID, "report.txt")
	if rec.Code != http.StatusOK || rec.Body.String() != "data" {
		t.Errorf("download = %d %q", rec.Code, rec.Body.String())
	}
}

// Regression: the session GC used to run an UPDATE while its SELECT cursor was
// still open. With the store's single connection that deadlocked the whole
// orchestrator (every later query blocked) as soon as one stale session existed.
func TestSessionGCDoesNotDeadlockOnStaleSession(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateCompleted)
	dir := filepath.Join(e.dataDir, "sessions", ex.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := e.clock.Now().Add(-48 * time.Hour).Format(timeFormat)
	e.store.db.Exec(`UPDATE executions SET session_path = ?, updated_at = ? WHERE id = ?`, dir, old, ex.ID)
	e.cfg.SessionRetention = "24h"

	done := make(chan struct{})
	go func() { cleanupSessionDirectories(e.store, e.cfg); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanupSessionDirectories deadlocked")
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("stale session dir should be removed")
	}
	var path string
	e.store.db.QueryRow(`SELECT session_path FROM executions WHERE id = ?`, ex.ID).Scan(&path)
	if path != "" {
		t.Errorf("session_path = %q, want cleared", path)
	}
}

func TestSessionGCRemovesWorkspaces(t *testing.T) {
	e := newTestEnv(t)
	e.cfg.SessionRetention = "24h"
	old := e.clock.Now().Add(-48 * time.Hour).Format(timeFormat)
	mkWS := func(id string) string {
		dir := localWorkspaceDir(e.dataDir, id)
		if err := os.MkdirAll(filepath.Join(dir, "r"), 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	// An expired session takes its working tree with it.
	withSession := e.newExec(t, "auto", StateCompleted)
	sess := filepath.Join(e.dataDir, "sessions", withSession.ID)
	os.MkdirAll(sess, 0o755)
	e.store.db.Exec(`UPDATE executions SET session_path = ?, updated_at = ? WHERE id = ?`, sess, old, withSession.ID)
	ws1 := mkWS(withSession.ID)
	// An ended execution without a session, past retention, and an orphan.
	ended := e.newExec(t, "auto", StateFailed)
	e.store.db.Exec(`UPDATE executions SET updated_at = ? WHERE id = ?`, old, ended.ID)
	ws2 := mkWS(ended.ID)
	orphan := mkWS("gone-exec")
	// Kept: a running execution's tree, and a recent one's (it may resume).
	running := e.newExec(t, "auto", StateExecuting)
	e.store.db.Exec(`UPDATE executions SET updated_at = ? WHERE id = ?`, old, running.ID)
	keep1 := mkWS(running.ID)
	recent := e.newExec(t, "auto", StateCompleted)
	keep2 := mkWS(recent.ID)

	var removed []string
	cleanupSessionDirectories(e.store, e.cfg, func(id string) error {
		removed = append(removed, id)
		return removeLocalWorkspace(e.dataDir, id)
	})

	for _, d := range []string{ws1, ws2, orphan} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("%s should be removed", d)
		}
	}
	for _, d := range []string{keep1, keep2} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("%s should be kept: %v", d, err)
		}
	}
	if len(removed) != 3 {
		t.Errorf("runtime remover called for %v", removed)
	}
}

func TestWorkstreamDeleteRemovesWorkspaces(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	worker, _ := w.addWorkerSandbox(t, ws, lead, "10.0.0.3")
	w.setState(t, worker, StateCompleted, nil)
	w.setState(t, w.get(t, ws.LeadExecutionID), StateCompleted, nil)
	if err := w.ws.Delete(&User{ID: "admin", IsAdmin: true}, ws.ID); err != nil {
		t.Fatal(err)
	}
	// The lead's tree is its own; the worker's is its task's.
	calls := strings.Join(w.rt.callList(), " ")
	for _, key := range []string{ws.LeadExecutionID, TaskWorkspaceKey(ws.ID, "TASK-1")} {
		if !strings.Contains(calls, "rmworkspace:"+key) {
			t.Errorf("workspace %s not removed: %s", key, calls)
		}
	}
	if strings.Contains(calls, "rmworkspace:"+worker.ID) {
		t.Errorf("a task worker's own id was used as a workspace key: %s", calls)
	}
}

// A task's working tree is shared by its workers: it outlives each of them
// and goes only when nothing uses it, the task is closed past retention, and
// no worker keeps an idle container on it.
func TestSessionGCKeepsTaskWorkspaceWhileTheTaskNeedsIt(t *testing.T) {
	e := newTestEnv(t)
	e.cfg.SessionRetention = "24h"
	old := e.clock.Now().Add(-48 * time.Hour).Format(timeFormat)
	w := NewWorkstreamManager(e.store, e.cfg)
	ws, err := w.CreateWorkstream("", "ws", "", "")
	if err != nil {
		t.Fatal(err)
	}
	task, err := e.store.CreateTask(ws.ID, "a task", "")
	if err != nil {
		t.Fatal(err)
	}
	key := TaskWorkspaceKey(ws.ID, task.ID)
	dir := localWorkspaceDir(e.dataDir, key)
	os.MkdirAll(filepath.Join(dir, "draft"), 0o755)
	worker := func(state ExecutionState) *Execution {
		ex := e.newExec(t, "auto", state)
		e.store.SetExecutionWorkstream(ex.ID, ws.ID, RoleWorker, task.ID)
		e.store.db.Exec(`UPDATE executions SET updated_at = ? WHERE id = ?`, old, ex.ID)
		return ex
	}
	draft := worker(StateCompleted)
	if got := e.store.WorkspaceKey(draft.ID); got != key {
		t.Fatalf("worker key = %q, want %q", got, key)
	}
	gc := func() bool {
		cleanupSessionDirectories(e.store, e.cfg)
		_, err := os.Stat(dir)
		return err == nil
	}
	// The draft worker is long over, but the task is still open (review next).
	if !gc() {
		t.Fatal("removed while the task is open")
	}
	// Closed recently: kept for retention.
	e.store.db.Exec(`UPDATE tasks SET status = 'done', updated_at = ? WHERE id = ?`, e.clock.Now().Format(timeFormat), task.ID)
	if !gc() {
		t.Fatal("removed within retention of the task closing")
	}
	// Closed long ago, but a later worker of the task is still running.
	e.store.db.Exec(`UPDATE tasks SET updated_at = ? WHERE id = ?`, old, task.ID)
	review := worker(StateExecuting)
	if !gc() {
		t.Fatal("removed while a worker of the task runs")
	}
	// It ended, but keeps an idle container on the tree.
	e.store.db.Exec(`UPDATE executions SET state = 'completed' WHERE id = ?`, review.ID)
	sb := &Sandbox{ID: "sb-idle", ContainerID: "c", Status: "running", Password: "pw", TemplateID: "auto"}
	if err := e.store.CreateSandbox(sb); err != nil {
		t.Fatal(err)
	}
	e.store.db.Exec(`UPDATE executions SET sandbox_id = ? WHERE id = ?`, sb.ID, review.ID)
	e.store.db.Exec(`UPDATE sandboxes SET idle_until = ? WHERE id = ?`, e.clock.Now().Add(time.Hour).Format(timeFormat), sb.ID)
	if !gc() {
		t.Fatal("removed while a kept idle container mounts it")
	}
	e.store.db.Exec(`UPDATE sandboxes SET idle_until = '' WHERE id = ?`, sb.ID)
	// Nothing uses it any more.
	if gc() {
		t.Fatal("not removed once the task is closed past retention and unused")
	}
}

// A task tree on a remote host (a volume, not under DataRoot) is removed
// through the runtime once the task has closed past retention.
func TestSessionGCRemovesRemoteTaskWorkspace(t *testing.T) {
	e := newTestEnv(t)
	e.cfg.SessionRetention = "24h"
	old := e.clock.Now().Add(-48 * time.Hour).Format(timeFormat)
	w := NewWorkstreamManager(e.store, e.cfg)
	ws, _ := w.CreateWorkstream("", "ws", "", "")
	task, _ := e.store.CreateTask(ws.ID, "a task", "")
	ex := e.newExec(t, "auto", StateCompleted)
	e.store.SetExecutionWorkstream(ex.ID, ws.ID, RoleWorker, task.ID)
	e.store.db.Exec(`UPDATE executions SET host_id = 'b', updated_at = ? WHERE id = ?`, old, ex.ID)
	var removed []string
	rm := func(key string) error { removed = append(removed, key); return nil }

	cleanupSessionDirectories(e.store, e.cfg, rm)
	if len(removed) != 0 {
		t.Fatalf("removed %v while the task is open", removed)
	}
	e.store.db.Exec(`UPDATE tasks SET status = 'done', updated_at = ? WHERE id = ?`, old, task.ID)
	cleanupSessionDirectories(e.store, e.cfg, rm)
	if want := TaskWorkspaceKey(ws.ID, task.ID); len(removed) != 1 || removed[0] != want {
		t.Fatalf("removed %v, want [%s]", removed, want)
	}
	if h := e.store.WorkspaceHost(removed[0]); h != "b" {
		t.Errorf("workspace host = %q, want b", h)
	}
}
