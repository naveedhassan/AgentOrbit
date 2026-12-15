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
