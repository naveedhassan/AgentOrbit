package internal

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func newTestWorkstreams(t *testing.T) (*WorkstreamManager, *Store, *Config) {
	t.Helper()
	store := newTestStore(t)
	cfg := &Config{DataRoot: t.TempDir()}
	return NewWorkstreamManager(store, cfg), store, cfg
}

func strp(s string) *string { return &s }

// decodeData unmarshals the {"ok":true,"data":...} envelope the API uses.
func decodeData(t *testing.T, body []byte, v any) {
	t.Helper()
	var env struct {
		OK   bool            `json:"ok"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil || !env.OK {
		t.Fatalf("bad envelope %s: %v", body, err)
	}
	if err := json.Unmarshal(env.Data, v); err != nil {
		t.Fatalf("bad data %s: %v", env.Data, err)
	}
}

func TestWorkstreamCreateMakesSharedFolder(t *testing.T) {
	w, _, _ := newTestWorkstreams(t)
	u, err := w.store.CreateLocalAccount("alice", "password-alice", false)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := w.CreateWorkstream(u.ID, "Ship it", "https://github.com/o/r", "do things")
	if err != nil {
		t.Fatal(err)
	}
	if ws.State != WorkstreamActive || ws.UserID != u.ID || ws.Goal != "do things" {
		t.Fatalf("unexpected workstream %+v", ws)
	}
	if fi, err := os.Stat(filepath.Join(w.SharedDir(ws.ID), "tasks")); err != nil || !fi.IsDir() {
		t.Fatalf("shared folder not created: %v", err)
	}
	if _, err := w.CreateWorkstream(u.ID, "  ", "", ""); !errors.Is(err, ErrInvalidWorkstream) {
		t.Fatalf("blank title err = %v", err)
	}
}

func TestWorkstreamUserFiltering(t *testing.T) {
	s, e, users := newAuthServer(t)
	_ = e

	w := do(s, "POST", "/api/workstreams", "tok-a", `{"title":"A's","repo_url":"https://github.com/o/r"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	var ws Workstream
	decodeData(t, w.Body.Bytes(), &ws)
	if ws.UserID != users["a"].ID {
		t.Fatalf("owner = %q", ws.UserID)
	}

	if w := do(s, "GET", "/api/workstreams", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated list = %d", w.Code)
	}
	var listA, listB []Workstream
	decodeData(t, do(s, "GET", "/api/workstreams", "tok-a", "").Body.Bytes(), &listA)
	rb := do(s, "GET", "/api/workstreams", "tok-b", "")
	decodeData(t, rb.Body.Bytes(), &listB)
	if len(listA) != 1 || len(listB) != 0 || !strings.Contains(rb.Body.String(), `"data":[]`) {
		t.Fatalf("listA=%d listB=%d body=%s", len(listA), len(listB), rb.Body)
	}

	for _, path := range []string{"/api/workstreams/" + ws.ID, "/api/workstreams/" + ws.ID + "/tasks", "/api/workstreams/" + ws.ID + "/events"} {
		if c := do(s, "GET", path, "tok-b", "").Code; c != http.StatusNotFound {
			t.Errorf("other user GET %s = %d, want 404", path, c)
		}
		if strings.HasSuffix(path, "/events") {
			continue // owner's stream is covered by TestWorkstreamEventsStream
		}
		if c := do(s, "GET", path, "tok-a", "").Code; c != http.StatusOK {
			t.Errorf("owner GET %s = %d", path, c)
		}
	}
	if c := do(s, "GET", "/api/workstreams/nope", "tok-a", "").Code; c != http.StatusNotFound {
		t.Errorf("missing = %d", c)
	}
	// Admins do not see other users' workstreams (only system-owned ones).
	if c := do(s, "GET", "/api/workstreams/"+ws.ID, "tok-admin", "").Code; c != http.StatusNotFound {
		t.Errorf("admin GET other user's workstream = %d, want 404", c)
	}
}

func TestWorkstreamCreateValidation(t *testing.T) {
	s, _, _ := newAuthServer(t)
	if c := do(s, "POST", "/api/workstreams", "tok-a", `{"title":""}`).Code; c != http.StatusBadRequest {
		t.Errorf("empty title = %d", c)
	}
	if c := do(s, "POST", "/api/workstreams", "tok-a", `not json`).Code; c != http.StatusBadRequest {
		t.Errorf("bad json = %d", c)
	}
	if c := do(s, "DELETE", "/api/workstreams", "tok-a", "").Code; c != http.StatusMethodNotAllowed {
		t.Errorf("delete = %d", c)
	}
}

func TestWorkstreamTasksEmptyList(t *testing.T) {
	s, _, _ := newAuthServer(t)
	var ws Workstream
	decodeData(t, do(s, "POST", "/api/workstreams", "tok-a", `{"title":"x"}`).Body.Bytes(), &ws)
	r := do(s, "GET", "/api/workstreams/"+ws.ID+"/tasks", "tok-a", "")
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"data":[]`) {
		t.Fatalf("tasks = %d %q", r.Code, r.Body)
	}
}

func TestTaskIDsAreSequentialAndNeverReused(t *testing.T) {
	w, _, _ := newTestWorkstreams(t)
	ws, _ := w.CreateWorkstream("", "ws", "", "")
	other, _ := w.CreateWorkstream("", "other", "", "")

	t1, _ := w.CreateTask(ws.ID, "one", "")
	t2, _ := w.CreateTask(ws.ID, "two", "")
	o1, _ := w.CreateTask(other.ID, "o", "")
	if t1.ID != "TASK-1" || t2.ID != "TASK-2" || o1.ID != "TASK-1" {
		t.Fatalf("ids %s %s %s", t1.ID, t2.ID, o1.ID)
	}
	if err := w.DeleteTask(ws.ID, "TASK-2"); err != nil {
		t.Fatal(err)
	}
	t3, _ := w.CreateTask(ws.ID, "three", "")
	if t3.ID != "TASK-3" {
		t.Fatalf("deleted ID reused: %s", t3.ID)
	}
	if err := w.DeleteTask(ws.ID, "TASK-2"); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("delete missing = %v", err)
	}
	if _, err := w.CreateTask("missing", "x", ""); !errors.Is(err, ErrWorkstreamNotFound) {
		t.Fatalf("create in missing ws = %v", err)
	}
	if _, err := w.CreateTask(ws.ID, " ", ""); err == nil {
		t.Fatal("blank title accepted")
	}
	list, _ := w.ListTasks(ws.ID)
	if len(list) != 2 || list[0].ID != "TASK-1" || list[1].ID != "TASK-3" {
		t.Fatalf("list = %+v", list)
	}
}

func TestTaskStatusRules(t *testing.T) {
	w, _, _ := newTestWorkstreams(t)
	ws, _ := w.CreateWorkstream("", "ws", "", "")
	task, _ := w.CreateTask(ws.ID, "t", "")
	if task.Status != TaskTodo {
		t.Fatalf("initial status %s", task.Status)
	}

	set := func(s string) error {
		_, err := w.UpdateTask(ws.ID, task.ID, TaskUpdate{Status: strp(s)})
		return err
	}
	if err := set("bogus"); !errors.Is(err, ErrInvalidTaskStatus) {
		t.Errorf("bogus = %v", err)
	}
	if err := set(TaskDone); !errors.Is(err, ErrTaskTransition) {
		t.Errorf("todo->done = %v", err)
	}
	for _, s := range []string{TaskInProgress, TaskInReview, TaskInProgress, TaskInReview, TaskDone} {
		if err := set(s); err != nil {
			t.Fatalf("-> %s: %v", s, err)
		}
	}
	if err := set(TaskInProgress); !errors.Is(err, ErrTaskTransition) {
		t.Errorf("done -> in_progress = %v", err)
	}
	// Non-status edits still work on a done task.
	if got, err := w.UpdateTask(ws.ID, task.ID, TaskUpdate{Notes: strp("n"), PRURL: strp("https://x/pr/1")}); err != nil || got.Notes != "n" || got.PRURL == "" {
		t.Errorf("notes update = %+v %v", got, err)
	}
	if _, err := w.UpdateTask(ws.ID, "TASK-99", TaskUpdate{Notes: strp("x")}); !errors.Is(err, ErrTaskNotFound) {
		t.Errorf("missing task = %v", err)
	}

	c, _ := w.CreateTask(ws.ID, "c", "")
	if _, err := w.UpdateTask(ws.ID, c.ID, TaskUpdate{Status: strp(TaskCanceled)}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.UpdateTask(ws.ID, c.ID, TaskUpdate{Status: strp(TaskTodo)}); !errors.Is(err, ErrTaskTransition) {
		t.Errorf("canceled -> todo = %v", err)
	}
}

func readMirror(t *testing.T, w *WorkstreamManager, wsID, taskID string) *Task {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(w.SharedDir(wsID), "tasks", taskID, "task.json"))
	if err != nil {
		t.Fatalf("read mirror: %v", err)
	}
	var task Task
	if err := json.Unmarshal(data, &task); err != nil {
		t.Fatalf("mirror json: %v", err)
	}
	return &task
}

func TestMirrorFollowsTaskChanges(t *testing.T) {
	w, _, _ := newTestWorkstreams(t)
	ws, _ := w.CreateWorkstream("", "ws", "", "")
	task, _ := w.CreateTask(ws.ID, "first", "notes")
	if m := readMirror(t, w, ws.ID, task.ID); m.Title != "first" || m.Status != TaskTodo {
		t.Fatalf("mirror = %+v", m)
	}
	w.UpdateTask(ws.ID, task.ID, TaskUpdate{Status: strp(TaskInProgress), OwnerExecutionID: strp("exec-1")})
	if m := readMirror(t, w, ws.ID, task.ID); m.Status != TaskInProgress || m.OwnerExecutionID != "exec-1" {
		t.Fatalf("mirror after update = %+v", m)
	}
	w.DeleteTask(ws.ID, task.ID)
	if _, err := os.Stat(filepath.Join(w.SharedDir(ws.ID), "tasks", task.ID)); !os.IsNotExist(err) {
		t.Fatalf("mirror not removed: %v", err)
	}
}

func TestMirrorRepairAfterDeletingFile(t *testing.T) {
	w, _, _ := newTestWorkstreams(t)
	ws, _ := w.CreateWorkstream("", "ws", "", "")
	t1, _ := w.CreateTask(ws.ID, "one", "")
	t2, _ := w.CreateTask(ws.ID, "two", "")
	dir := w.SharedDir(ws.ID)

	// Drift: a file deleted, one corrupted by an agent, and an orphan folder.
	os.Remove(filepath.Join(dir, "tasks", t1.ID, "task.json"))
	os.WriteFile(filepath.Join(dir, "tasks", t2.ID, "task.json"), []byte("garbage"), 0644)
	os.MkdirAll(filepath.Join(dir, "tasks", "TASK-77"), 0755)
	os.WriteFile(filepath.Join(dir, "notes.md"), []byte("agent notes"), 0644)

	if err := w.RebuildMirrors(); err != nil {
		t.Fatal(err)
	}
	if m := readMirror(t, w, ws.ID, t1.ID); m.Title != "one" {
		t.Fatalf("t1 not restored: %+v", m)
	}
	if m := readMirror(t, w, ws.ID, t2.ID); m.Title != "two" {
		t.Fatalf("t2 not repaired: %+v", m)
	}
	if _, err := os.Stat(filepath.Join(dir, "tasks", "TASK-77")); !os.IsNotExist(err) {
		t.Fatal("orphan task folder not removed")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "notes.md")); string(b) != "agent notes" {
		t.Fatal("rebuild touched agent-owned files")
	}

	// A whole shared folder lost (volume wiped) is recreated too.
	os.RemoveAll(dir)
	if err := w.RebuildMirrors(); err != nil {
		t.Fatal(err)
	}
	if m := readMirror(t, w, ws.ID, t2.ID); m.Title != "two" {
		t.Fatalf("t2 after wipe: %+v", m)
	}
}

func TestWorkstreamSetState(t *testing.T) {
	w, store, _ := newTestWorkstreams(t)
	ws, _ := w.CreateWorkstream("", "ws", "", "")
	if err := w.SetState(ws.ID, WorkstreamPaused); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.GetWorkstream(ws.ID); got.State != WorkstreamPaused {
		t.Fatalf("state = %s", got.State)
	}
	if err := w.SetState(ws.ID, "weird"); !errors.Is(err, ErrInvalidWorkstream) {
		t.Fatalf("bad state = %v", err)
	}
	if err := w.SetState("missing", WorkstreamActive); !errors.Is(err, ErrWorkstreamNotFound) {
		t.Fatalf("missing = %v", err)
	}
}

func TestExecutionWorkstreamLink(t *testing.T) {
	e := newTestEnv(t)
	w := NewWorkstreamManager(e.store, e.cfg)
	ws, _ := w.CreateWorkstream("", "ws", "", "")
	ex := e.newExec(t, "auto", StateQueued)
	if got := e.store.ExecutionWorkstreamID(ex.ID); got != "" {
		t.Fatalf("unlinked = %q", got)
	}
	if err := e.store.SetExecutionWorkstream(ex.ID, ws.ID, "worker", "TASK-1"); err != nil {
		t.Fatal(err)
	}
	if got := e.store.ExecutionWorkstreamID(ex.ID); got != ws.ID {
		t.Fatalf("linked = %q", got)
	}
}

func TestManagerMountsWorkstreamFolder(t *testing.T) {
	m := testManager()
	m.SetWorkstreams("agentorbit_workstreams", func(execID string) string {
		if execID == "exec-ws" {
			return "ws-1"
		}
		return ""
	})
	in := strings.Join(m.containerRunArgs("sb", "pw", "exec-ws", "lead", nil, false), " ")
	want := "type=volume,source=agentorbit_workstreams,target=/home/agent/shared,volume-subpath=ws-1"
	if !strings.Contains(in, want) {
		t.Errorf("workstream args missing shared mount:\n%s", in)
	}
	out := strings.Join(m.containerRunArgs("sb", "pw", "exec-plain", "lead", nil, false), " ")
	if strings.Contains(out, "/home/agent/shared") {
		t.Errorf("non-workstream execution got a shared mount:\n%s", out)
	}
}

func TestWorkstreamEventsStream(t *testing.T) {
	s, _, _ := newAuthServer(t)
	var ws Workstream
	decodeData(t, do(s, "POST", "/api/workstreams", "tok-a", `{"title":"x"}`).Body.Bytes(), &ws)

	srv := httptest.NewServer(s)
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/api/workstreams/"+ws.ID+"/events", nil)
	req.Host = "localhost"
	req.AddCookie(&http.Cookie{Name: "session_token", Value: "tok-a"})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type %q", ct)
	}

	lines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	waitFor := func(substr string) {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case l, ok := <-lines:
				if !ok {
					t.Fatalf("stream closed before %q", substr)
				}
				if strings.Contains(l, substr) {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %q", substr)
			}
		}
	}
	waitFor("event: ready")
	if _, err := s.workstreams.CreateTask(ws.ID, "streamed", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(`"kind":"tasks"`)
}

func TestWorkstreamGetIncludesSettings(t *testing.T) {
	s, _, _ := newAuthServer(t)
	var ws Workstream
	decodeData(t, do(s, "POST", "/api/workstreams", "tok-a", `{"title":"x"}`).Body.Bytes(), &ws)
	do(s, "PATCH", "/api/workstreams/"+ws.ID, "tok-a", `{"settings":{"autonomy":"medium"}}`)
	var got struct {
		Title    string             `json:"title"`
		Settings WorkstreamSettings `json:"settings"`
	}
	decodeData(t, do(s, "GET", "/api/workstreams/"+ws.ID, "tok-a", "").Body.Bytes(), &got)
	if got.Title != "x" || got.Settings.Autonomy != "medium" || got.Settings.WorkerCap < 1 {
		t.Fatalf("got %+v", got)
	}
	var patched struct {
		Settings WorkstreamSettings `json:"settings"`
	}
	decodeData(t, do(s, "PATCH", "/api/workstreams/"+ws.ID, "tok-a", `{"settings":{"autonomy":"high"}}`).Body.Bytes(), &patched)
	if patched.Settings.Autonomy != "high" {
		t.Fatalf("patch response settings %+v", patched.Settings)
	}
	if rec := do(s, "GET", "/api/workstreams/"+ws.ID, "tok-b", ""); rec.Code != 404 {
		t.Fatalf("other user got %d", rec.Code)
	}
}

func TestWorkstreamChangesSince(t *testing.T) {
	s, _, _ := newAuthServer(t)
	w := s.workstreams
	for i := 0; i < changeRingSize+10; i++ {
		w.publish("ws-r", WorkstreamChange{Kind: "tasks"})
	}
	last := int64(changeRingSize + 10)
	if got, ok := w.ChangesSince("ws-r", last-3); !ok || len(got) != 3 || got[0].Seq != last-2 {
		t.Fatalf("recent: ok=%v %+v", ok, got)
	}
	if got, ok := w.ChangesSince("ws-r", last); !ok || len(got) != 0 {
		t.Fatalf("caught up: ok=%v %+v", ok, got)
	}
	if _, ok := w.ChangesSince("ws-r", 2); ok {
		t.Fatal("evicted range must report a gap")
	}
	if _, ok := w.ChangesSince("ws-r", last+100); ok {
		t.Fatal("future id (server restart) must report a gap")
	}
}

func TestWorkstreamEventsHeartbeatAndReplay(t *testing.T) {
	s, _, _ := newAuthServer(t)
	s.heartbeat = 20 * time.Millisecond
	var ws Workstream
	decodeData(t, do(s, "POST", "/api/workstreams", "tok-a", `{"title":"x"}`).Body.Bytes(), &ws)
	base := s.workstreams.seq[ws.ID] // CreateWorkstream already published
	s.workstreams.publish(ws.ID, WorkstreamChange{Kind: "tasks", ID: "T1"})
	s.workstreams.publish(ws.ID, WorkstreamChange{Kind: "activity"})

	srv := httptest.NewServer(s)
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/api/workstreams/"+ws.ID+"/events", nil)
	req.Host = "localhost"
	req.Header.Set("Last-Event-ID", strconv.FormatInt(base, 10))
	req.AddCookie(&http.Cookie{Name: "session_token", Value: "tok-a"})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	lines := make(chan string, 64)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	var seen []string
	deadline := time.After(3 * time.Second)
	for !(strings.Contains(strings.Join(seen, "\n"), ": ping") && strings.Contains(strings.Join(seen, "\n"), `"kind":"activity"`)) {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatalf("stream closed; saw %v", seen)
			}
			seen = append(seen, l)
		case <-deadline:
			t.Fatalf("timed out; saw %v", seen)
		}
	}
	all := strings.Join(seen, "\n")
	if !strings.Contains(all, fmt.Sprintf("id: %d", base+1)) || !strings.Contains(all, `"id":"T1"`) {
		t.Fatalf("missed events not replayed: %v", seen)
	}
	if strings.Count(all, `"kind":"tasks"`) != 1 {
		t.Fatalf("replayed event duplicated: %v", seen)
	}
}

// Workstream git and PR calls use the orchestrator's GitHub token, so a user
// who is not an admin may start a workstream only on an allowlisted repo.
func TestCreateWorkstreamRepoNeedsAllowlistUnlessAdmin(t *testing.T) {
	s, _, _ := newAuthServer(t) // test config allows o/*
	for _, c := range []struct {
		token, repo string
		want        int
	}{
		{"tok-a", "https://github.com/o/r", http.StatusCreated},
		{"tok-a", "git@github.com:O/Other.git", http.StatusCreated}, // owner wildcard, any case
		{"tok-a", "https://github.com/acme/secret-infra", http.StatusForbidden},
		{"tok-a", "https://github.com/not-a-repo", http.StatusBadRequest},
		{"tok-admin", "https://github.com/acme/secret-infra", http.StatusCreated},
		{"tok-admin", "https://github.com/a/b/c", http.StatusBadRequest},
		{"tok-a", "", http.StatusCreated}, // no repository: nothing to check
	} {
		w := do(s, "POST", "/api/workstreams", c.token, `{"title":"T","repo_url":"`+c.repo+`"}`)
		if w.Code != c.want {
			t.Errorf("%s on %q = %d %s, want %d", c.token, c.repo, w.Code, w.Body, c.want)
		}
	}

	s.cfg.GitHubRepoAllowlist = []string{"o/r"}
	if w := do(s, "POST", "/api/workstreams", "tok-a", `{"title":"T","repo_url":"https://github.com/o/other"}`); w.Code != http.StatusForbidden {
		t.Errorf("repo outside an exact entry = %d", w.Code)
	}
	s.cfg.GitHubRepoAllowlist = nil
	if w := do(s, "POST", "/api/workstreams", "tok-a", `{"title":"T","repo_url":"https://github.com/o/r"}`); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "GITHUB_REPO_ALLOWLIST") {
		t.Errorf("no allowlist = %d %s, want 403 naming the setting", w.Code, w.Body)
	}
}
