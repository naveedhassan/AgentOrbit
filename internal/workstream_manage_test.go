package internal

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func createWS(t *testing.T, s *Server, token string) Workstream {
	t.Helper()
	w := do(s, "POST", "/api/workstreams", token, `{"title":"T","repo_url":"https://github.com/o/r"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	var ws Workstream
	decodeData(t, w.Body.Bytes(), &ws)
	return ws
}

func TestDeleteWorkstream(t *testing.T) {
	s, e, users := newAuthServer(t)
	ws := createWS(t, s, "tok-a")
	if _, err := s.workstreams.CreateTask(ws.ID, "first", ""); err != nil {
		t.Fatal(err)
	}
	// A finished lead keeps its history; it is not deleted with the workstream.
	lead := e.newExec(t, "lead", StateCompleted)
	lead.UserID = users["a"].ID
	e.store.SetExecutionWorkstream(lead.ID, ws.ID, RoleLead, "")
	dir := s.workstreams.SharedDir(ws.ID)

	if c := do(s, "DELETE", "/api/workstreams/"+ws.ID, "tok-b", "").Code; c != http.StatusNotFound {
		t.Errorf("other user delete = %d, want 404", c)
	}
	if c := do(s, "DELETE", "/api/workstreams/"+ws.ID, "", "").Code; c != http.StatusUnauthorized {
		t.Errorf("anonymous delete = %d, want 401", c)
	}
	if c := do(s, "DELETE", "/api/workstreams/"+ws.ID, "tok-a", "").Code; c != http.StatusOK {
		t.Fatalf("owner delete = %d", c)
	}
	if c := do(s, "GET", "/api/workstreams/"+ws.ID, "tok-a", "").Code; c != http.StatusNotFound {
		t.Errorf("workstream still readable after delete: %d", c)
	}
	if tasks, _ := e.store.ListTasks(ws.ID); len(tasks) != 0 {
		t.Errorf("tasks survived the delete: %d", len(tasks))
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("shared folder survived the delete: %v", err)
	}
	if got, _ := e.store.GetExecution(lead.ID); got == nil {
		t.Errorf("the lead's execution history was deleted with the workstream")
	}
	if c := do(s, "DELETE", "/api/workstreams/"+ws.ID, "tok-a", "").Code; c != http.StatusNotFound {
		t.Errorf("second delete = %d, want 404", c)
	}
}

func TestDeleteWorkstreamRefusedWhileAgentsRun(t *testing.T) {
	s, e, users := newAuthServer(t)
	ws := createWS(t, s, "tok-a")
	worker := e.newExec(t, "worker", StateExecuting)
	worker.UserID = users["a"].ID
	e.store.SetExecutionWorkstream(worker.ID, ws.ID, RoleWorker, "TASK-1")

	w := do(s, "DELETE", "/api/workstreams/"+ws.ID, "tok-a", "")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "running") {
		t.Fatalf("delete with a running worker = %d %s, want 409 naming running agents", w.Code, w.Body)
	}
	if c := do(s, "GET", "/api/workstreams/"+ws.ID, "tok-a", "").Code; c != http.StatusOK {
		t.Errorf("a refused delete removed the workstream: %d", c)
	}
}

func TestWorkstreamFiles(t *testing.T) {
	s, _, _ := newAuthServer(t)
	ws := createWS(t, s, "tok-a")
	dir := s.workstreams.SharedDir(ws.ID)
	os.MkdirAll(filepath.Join(dir, "notes"), 0755)
	os.WriteFile(filepath.Join(dir, "notes", "plan.md"), []byte("# plan\n"), 0644)
	os.WriteFile(filepath.Join(dir, "blob.bin"), []byte{0x89, 'P', 0, 1, 2}, 0644)
	os.WriteFile(filepath.Join(dir, "big.txt"), []byte(strings.Repeat("x", maxFileView+500)), 0644)
	secret := filepath.Join(t.TempDir(), "secret.txt")
	os.WriteFile(secret, []byte("host secret"), 0644)
	os.Symlink(secret, filepath.Join(dir, "link.txt"))
	os.Symlink(filepath.Dir(secret), filepath.Join(dir, "linkdir"))

	base := "/api/workstreams/" + ws.ID + "/files"
	var list []FileEntry
	decodeData(t, do(s, "GET", base, "tok-a", "").Body.Bytes(), &list)
	got := map[string]FileEntry{}
	for _, f := range list {
		got[f.Path] = f
	}
	for _, want := range []string{"notes", "notes/plan.md", "blob.bin", "big.txt"} {
		if _, ok := got[want]; !ok {
			t.Errorf("listing lacks %q: %+v", want, list)
		}
	}
	if !got["notes"].Dir || got["notes/plan.md"].Size != 7 {
		t.Errorf("bad entry details: %+v", got)
	}
	for p := range got {
		if strings.HasPrefix(p, "link") {
			t.Errorf("listing exposes symlink %q", p)
		}
	}

	read := func(p string) (int, FileContent) {
		w := do(s, "GET", base+"/"+p, "tok-a", "")
		var fc FileContent
		if w.Code == http.StatusOK {
			decodeData(t, w.Body.Bytes(), &fc)
		}
		return w.Code, fc
	}
	if c, fc := read("notes/plan.md"); c != 200 || fc.Content != "# plan\n" || fc.Truncated || fc.Binary {
		t.Errorf("plan.md = %d %+v", c, fc)
	}
	if c, fc := read("blob.bin"); c != 200 || !fc.Binary || fc.Content != "" {
		t.Errorf("blob.bin = %d %+v", c, fc)
	}
	if c, fc := read("big.txt"); c != 200 || !fc.Truncated || len(fc.Content) != maxFileView || fc.Size != maxFileView+500 {
		t.Errorf("big.txt = %d truncated=%v len=%d size=%d", c, fc.Truncated, len(fc.Content), fc.Size)
	}
	for _, p := range []string{"link.txt", "linkdir/secret.txt", "../../etc/passwd", url.PathEscape("../x"), "notes", "missing.txt"} {
		if c, fc := read(p); c == http.StatusOK {
			t.Errorf("read %q = 200 %+v, want a refusal", p, fc)
		}
	}
	if c := do(s, "GET", base, "tok-b", "").Code; c != http.StatusNotFound {
		t.Errorf("other user list = %d, want 404", c)
	}
	if c := do(s, "GET", base+"/notes/plan.md", "tok-b", "").Code; c != http.StatusNotFound {
		t.Errorf("other user read = %d, want 404", c)
	}
}
