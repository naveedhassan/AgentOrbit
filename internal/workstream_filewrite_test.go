package internal

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func putFile(s *Server, tok, p, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("PUT", p, strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: "session_token", Value: tok})
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	return w
}

func TestWorkstreamFilesWrite(t *testing.T) {
	s, _, _ := newAuthServer(t)
	ws := createWS(t, s, "tok-a")
	dir := s.workstreams.SharedDir(ws.ID)
	os.MkdirAll(dir, 0o755)
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "victim.txt"), []byte("safe"), 0o644)
	os.Symlink(filepath.Join(outside, "victim.txt"), filepath.Join(dir, "link.txt"))
	os.Symlink(outside, filepath.Join(dir, "linkdir"))
	os.Mkdir(filepath.Join(dir, "tasks"), 0o755)
	base := "/api/workstreams/" + ws.ID + "/files/"
	ch := s.workstreams.Subscribe(ws.ID)

	// create, then conflict on a second create
	w := putFile(s, "tok-a", base+"notes/plan.md", "# v1", map[string]string{"If-None-Match": "*"})
	if w.Code != 200 {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	etag1 := w.Header().Get("ETag")
	if b, _ := os.ReadFile(filepath.Join(dir, "notes", "plan.md")); string(b) != "# v1" {
		t.Fatalf("content = %q", b)
	}
	select {
	case c := <-ch:
		if c.Kind != "files" {
			t.Errorf("change kind = %q", c.Kind)
		}
	default:
		t.Error("no files change published")
	}
	if w := putFile(s, "tok-a", base+"notes/plan.md", "x", map[string]string{"If-None-Match": "*"}); w.Code != 412 {
		t.Errorf("create over existing = %d, want 412", w.Code)
	}

	// read returns the same etag; matching If-Match succeeds, stale fails
	var fc FileContent
	decodeData(t, do(s, "GET", base+"notes/plan.md", "tok-a", "").Body.Bytes(), &fc)
	if fc.ETag != etag1 {
		t.Errorf("read etag %q != write etag %q", fc.ETag, etag1)
	}
	w = putFile(s, "tok-a", base+"notes/plan.md", "# v2", map[string]string{"If-Match": etag1})
	if w.Code != 200 {
		t.Fatalf("update = %d %s", w.Code, w.Body)
	}
	os.WriteFile(filepath.Join(dir, "notes", "plan.md"), []byte("agent edit"), 0o644)
	if w := putFile(s, "tok-a", base+"notes/plan.md", "# v3", map[string]string{"If-Match": w.Header().Get("ETag")}); w.Code != 412 {
		t.Errorf("stale etag = %d, want 412", w.Code)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "notes", "plan.md")); string(b) != "agent edit" {
		t.Errorf("conflict overwrote the file: %q", b)
	}
	if w := putFile(s, "tok-a", base+"notes/plan.md", "z", nil); w.Code != 428 {
		t.Errorf("no precondition = %d, want 428", w.Code)
	}
	if w := putFile(s, "tok-a", base+"missing.md", "z", map[string]string{"If-Match": etag1}); w.Code != 412 {
		t.Errorf("If-Match on a missing file = %d, want 412", w.Code)
	}

	// size limit
	big := strings.Repeat("x", maxFileWrite+1)
	if w := putFile(s, "tok-a", base+"big.txt", big, map[string]string{"If-None-Match": "*"}); w.Code != 413 {
		t.Errorf("oversize = %d, want 413", w.Code)
	}

	// escapes and forbidden paths
	star := map[string]string{"If-None-Match": "*"}
	for _, p := range []string{"linkdir/new.txt", "linkdir/sub/new.txt", "tasks/TASK-1.md", ".orbit-tmp-x", "notes/.orbit-tmp-y"} {
		if w := putFile(s, "tok-a", base+p, "pwn", star); w.Code < 400 {
			t.Errorf("write %q = %d, want refusal", p, w.Code)
		}
	}
	for _, p := range []string{"../../x.txt", "..%2F..%2Fx.txt", "a/../../x.txt"} {
		if w := putFile(s, "tok-a", base+p, "pwn", star); w.Code == 200 {
			t.Errorf("write %q = 200", p)
		}
	}
	// symlinked target, even with a matching etag
	if w := putFile(s, "tok-a", base+"link.txt", "pwn", map[string]string{"If-Match": `"x"`}); w.Code < 400 {
		t.Errorf("write via symlink = %d", w.Code)
	}
	if w := putFile(s, "tok-a", base+"link.txt", "pwn", star); w.Code < 400 {
		t.Errorf("create over symlink = %d", w.Code)
	}
	if b, _ := os.ReadFile(filepath.Join(outside, "victim.txt")); string(b) != "safe" {
		t.Fatalf("symlink escape modified outside file: %q", b)
	}
	if ents, _ := os.ReadDir(outside); len(ents) != 1 {
		t.Errorf("files appeared outside the shared dir: %v", ents)
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, "tasks")); len(ents) != 0 {
		t.Errorf("tasks/ was written: %v", ents)
	}
	// no temp files linger
	filepath.WalkDir(dir, func(p string, d os.DirEntry, _ error) error {
		if strings.HasPrefix(d.Name(), tmpFilePrefix) {
			t.Errorf("leftover temp file %s", p)
		}
		return nil
	})

	// owner check
	if w := putFile(s, "tok-b", base+"other.md", "x", star); w.Code != 404 {
		t.Errorf("other user write = %d, want 404", w.Code)
	}
	if _, err := os.Stat(filepath.Join(dir, "other.md")); err == nil {
		t.Error("other user wrote a file")
	}
}

func TestWorkstreamFilesComment(t *testing.T) {
	s, _, _ := newAuthServer(t)
	ws := createWS(t, s, "tok-a")
	dir := s.workstreams.SharedDir(ws.ID)
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "plan.md"), []byte("hi"), 0o644)
	os.Symlink("/etc/passwd", filepath.Join(dir, "link"))
	base := "/api/workstreams/" + ws.ID + "/files/"

	if w := do(s, "POST", base+"plan.md/comments", "tok-a", `{"text":"  tighten step 2 "}`); w.Code != http.StatusAccepted {
		t.Fatalf("comment = %d %s", w.Code, w.Body)
	}
	evs, _ := s.workstreams.store.UndeliveredEvents(ws.ID)
	var found bool
	for _, e := range evs {
		if e.Kind == EventFileComment && strings.Contains(e.Payload, "plan.md") && strings.Contains(e.Payload, "tighten step 2") {
			found = true
		}
	}
	if !found {
		t.Errorf("no file_comment event: %+v", evs)
	}
	acts, _ := s.workstreams.store.ListActivity(ws.ID, 0, 20)
	var logged bool
	for _, a := range acts {
		if a.Name == EventFileComment {
			logged = true
		}
	}
	if !logged {
		t.Error("comment not in the activity feed")
	}
	if got := summarizeEvents(evs); !strings.Contains(got, "plan.md: tighten step 2") {
		t.Errorf("summary = %q", got)
	}
	for _, c := range []struct {
		p, body string
		code    int
	}{
		{"missing.md", `{"text":"x"}`, 404}, {"link", `{"text":"x"}`, 404},
		{"plan.md", `{"text":" "}`, 400}, {"plan.md", `not json`, 400},
	} {
		if w := do(s, "POST", base+c.p+"/comments", "tok-a", c.body); w.Code != c.code {
			t.Errorf("comment %s %s = %d, want %d", c.p, c.body, w.Code, c.code)
		}
	}
	if w := do(s, "POST", base+"plan.md/comments", "tok-b", `{"text":"x"}`); w.Code != 404 {
		t.Errorf("other user comment = %d, want 404", w.Code)
	}
}

func TestWorkstreamFilesRawImage(t *testing.T) {
	s, _, _ := newAuthServer(t)
	ws := createWS(t, s, "tok-a")
	dir := s.workstreams.SharedDir(ws.ID)
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "a.png"), []byte("\x89PNG"), 0o644)
	os.WriteFile(filepath.Join(dir, "a.svg"), []byte("<svg onload=x>"), 0o644)
	os.Symlink("/etc/hosts", filepath.Join(dir, "l.png"))
	base := "/api/workstreams/" + ws.ID + "/files/"
	w := do(s, "GET", base+"a.png?raw=1", "tok-a", "")
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("png raw = %d %v", w.Code, w.Header())
	}
	for _, p := range []string{"a.svg", "l.png"} {
		if w := do(s, "GET", base+p+"?raw=1", "tok-a", ""); w.Code != 404 {
			t.Errorf("raw %s = %d, want 404", p, w.Code)
		}
	}
}

func TestWorkstreamFilesBigFileEtagAndNotEditable(t *testing.T) {
	s, _, _ := newAuthServer(t)
	ws := createWS(t, s, "tok-a")
	dir := s.workstreams.SharedDir(ws.ID)
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "big.txt"), []byte(strings.Repeat("x", maxFileView+10)), 0o644)
	base := "/api/workstreams/" + ws.ID + "/files/"
	var fc FileContent
	decodeData(t, do(s, "GET", base+"big.txt", "tok-a", "").Body.Bytes(), &fc)
	if !fc.Truncated || !strings.HasPrefix(fc.ETag, bigETagPrefix) {
		t.Fatalf("big file = truncated %v etag %q", fc.Truncated, fc.ETag)
	}
	if w := putFile(s, "tok-a", base+"big.txt", "small", map[string]string{"If-Match": fc.ETag}); w.Code != 413 {
		t.Errorf("write with a size-based etag = %d, want 413", w.Code)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "big.txt")); len(b) != maxFileView+10 {
		t.Error("big file was modified")
	}
}

func TestWorkstreamFilesWriteKeepsModeAndParentMode(t *testing.T) {
	s, _, _ := newAuthServer(t)
	ws := createWS(t, s, "tok-a")
	dir := s.workstreams.SharedDir(ws.ID)
	os.MkdirAll(dir, 0o755)
	script := filepath.Join(dir, "run.sh")
	os.WriteFile(script, []byte("#!/bin/sh\n"), 0o755)
	os.Chmod(script, 0o755)
	os.Mkdir(filepath.Join(dir, "shared"), 0o770)
	os.Chmod(filepath.Join(dir, "shared"), 0o770)
	base := "/api/workstreams/" + ws.ID + "/files/"

	var fc FileContent
	decodeData(t, do(s, "GET", base+"run.sh", "tok-a", "").Body.Bytes(), &fc)
	if w := putFile(s, "tok-a", base+"run.sh", "#!/bin/sh\necho hi\n", map[string]string{"If-Match": fc.ETag}); w.Code != 200 {
		t.Fatalf("update = %d %s", w.Code, w.Body)
	}
	if fi, _ := os.Stat(script); fi.Mode().Perm() != 0o755 {
		t.Errorf("mode after edit = %v, want 0755", fi.Mode().Perm())
	}
	// A new directory takes its parent's mode.
	if w := putFile(s, "tok-a", base+"shared/sub/new.md", "x", map[string]string{"If-None-Match": "*"}); w.Code != 200 {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "shared", "sub")); fi.Mode().Perm() != 0o770 {
		t.Errorf("new dir mode = %v, want 0770", fi.Mode().Perm())
	}
	// Ownership can only be checked as root; otherwise the write must simply not fail.
	if os.Geteuid() != 0 {
		t.Log("not root: chown preservation not asserted")
	}
}
