package internal

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const testGitToken = "ghp_real_secret_token"

func runGit(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "HOME="+t.TempDir())
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runGit(t, dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

// fakeGitHub is a fake HTTP git upstream: git http-backend serving a bare
// repo o/r.git, behind a check that the request carries the token.
type fakeGitHub struct {
	srv  *httptest.Server
	bare string
	mu   sync.Mutex
	auth []string
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	execPath := strings.TrimSpace(mustGit(t, "", "--exec-path"))
	backend := filepath.Join(execPath, "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Skip("git http-backend not available")
	}
	root := t.TempDir()
	bare := filepath.Join(root, "o", "r.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, bare, "init", "--bare")
	mustGit(t, bare, "config", "http.receivepack", "true")

	// Seed main through a scratch clone.
	seed := t.TempDir()
	mustGit(t, seed, "init")
	os.WriteFile(filepath.Join(seed, "README"), []byte("hello\n"), 0o644)
	mustGit(t, seed, "add", ".")
	mustGit(t, seed, "commit", "-m", "initial")
	mustGit(t, seed, "push", bare, "HEAD:refs/heads/main")
	mustGit(t, bare, "symbolic-ref", "HEAD", "refs/heads/main")

	f := &fakeGitHub{bare: bare}
	h := &cgi.Handler{Path: backend, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		f.mu.Lock()
		f.auth = append(f.auth, user+":"+pass)
		f.mu.Unlock()
		if !ok || pass != testGitToken {
			http.Error(w, "bad credentials", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGitHub) branches(t *testing.T) string {
	return mustGit(t, f.bare, "for-each-ref", "--format=%(refname)")
}

type gitEnv struct {
	*wsEnv
	gh    *fakeGitHub
	proxy *httptest.Server
	ws    *Workstream
	creds *memCredStore
}

// newGitEnv: a workstream for https://github.com/o/r whose worker sandbox sits
// at 127.0.0.1, a git proxy in front of the fake upstream, and the token in
// the credential store.
func newGitEnv(t *testing.T) *gitEnv {
	t.Helper()
	gh := newFakeGitHub(t)
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	_, _ = w.addWorkerSandbox(t, ws, lead, "127.0.0.1")
	creds := &memCredStore{creds: map[string]*Credential{
		GitHubCredential: {ServiceName: GitHubCredential, AuthType: "bearer", Token: []byte(testGitToken)},
	}}
	px := httptest.NewServer(NewGitProxy(w.store, creds, gh.srv.URL))
	t.Cleanup(px.Close)
	return &gitEnv{wsEnv: w, gh: gh, proxy: px, ws: ws, creds: creds}
}

func (g *gitEnv) remote() string { return g.proxy.URL + "/git-proxy/" + g.ws.ID + "/o/r" }

func TestGitProxyCloneAndPushWorkstreamBranch(t *testing.T) {
	g := newGitEnv(t)
	dir := t.TempDir()
	mustGit(t, dir, "clone", g.remote(), "work")
	work := filepath.Join(dir, "work")
	if _, err := os.Stat(filepath.Join(work, "README")); err != nil {
		t.Fatalf("clone missing README: %v", err)
	}
	cfg, _ := os.ReadFile(filepath.Join(work, ".git", "config"))
	if strings.Contains(string(cfg), testGitToken) {
		t.Fatal("token leaked into the clone's git config")
	}

	branch := TaskBranch(g.ws.ID, "TASK-1")
	mustGit(t, work, "checkout", "-b", branch)
	os.WriteFile(filepath.Join(work, "feature.txt"), []byte("work\n"), 0o644)
	mustGit(t, work, "add", ".")
	mustGit(t, work, "commit", "-m", "feature")
	mustGit(t, work, "push", "origin", branch)

	if got := g.gh.branches(t); !strings.Contains(got, "refs/heads/"+branch) {
		t.Fatalf("upstream branches = %q, want %s", got, branch)
	}
	g.gh.mu.Lock()
	defer g.gh.mu.Unlock()
	for _, a := range g.gh.auth {
		if a != "x-access-token:"+testGitToken {
			t.Fatalf("upstream saw credentials %q", a)
		}
	}
}

func TestGitProxyRejectsPushToMain(t *testing.T) {
	g := newGitEnv(t)
	dir := t.TempDir()
	mustGit(t, dir, "clone", g.remote(), "work")
	work := filepath.Join(dir, "work")
	os.WriteFile(filepath.Join(work, "evil.txt"), []byte("x\n"), 0o644)
	mustGit(t, work, "add", ".")
	mustGit(t, work, "commit", "-m", "to main")
	before := mustGit(t, g.gh.bare, "rev-parse", "main")

	if out, err := runGit(t, work, "push", "origin", "main"); err == nil {
		t.Fatalf("push to main succeeded:\n%s", out)
	}
	// Another workstream's namespace and a tag are refused too.
	if _, err := runGit(t, work, "push", "origin", "HEAD:refs/heads/ws-other/TASK-1"); err == nil {
		t.Fatal("push to another workstream's branch succeeded")
	}
	if _, err := runGit(t, work, "push", "origin", "HEAD:refs/tags/v1"); err == nil {
		t.Fatal("tag push succeeded")
	}
	if after := mustGit(t, g.gh.bare, "rev-parse", "main"); after != before {
		t.Fatalf("main moved: %s -> %s", before, after)
	}
	if got := g.gh.branches(t); strings.Contains(got, "ws-other") || strings.Contains(got, "tags") {
		t.Fatalf("unexpected refs upstream: %q", got)
	}
}

func TestGitProxyRefusesForeignSandboxAndRepo(t *testing.T) {
	g := newGitEnv(t)
	get := func(path string) int {
		resp, err := http.Get(g.proxy.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	svc := "/info/refs?service=git-upload-pack"
	if c := get("/git-proxy/" + g.ws.ID + "/o/r" + svc); c != 200 {
		t.Fatalf("own repo = %d", c)
	}
	if c := get("/git-proxy/" + g.ws.ID + "/o/other" + svc); c != 403 {
		t.Errorf("other repo = %d, want 403", c)
	}
	if c := get("/git-proxy/other-ws/o/r" + svc); c != 403 {
		t.Errorf("other workstream = %d, want 403", c)
	}
	if c := get("/git-proxy/" + g.ws.ID + "/o/r/info/refs?service=git-bogus"); c != 403 {
		t.Errorf("bogus service = %d, want 403", c)
	}
	// A request from an IP with no sandbox.
	p := NewGitProxy(g.store, g.creds, g.gh.srv.URL)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/git-proxy/"+g.ws.ID+"/o/r"+svc, nil)
	req.RemoteAddr = "203.0.113.9:1234"
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("unknown sandbox = %d, want 401", rec.Code)
	}
	// No token stored.
	delete(g.creds.creds, GitHubCredential)
	resp, err := http.Get(g.proxy.URL + "/git-proxy/" + g.ws.ID + "/o/r" + svc)
	if err != nil {
		t.Fatal(err)
	}
	msg, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(msg), "no github credential") {
		t.Errorf("no token = %d %q, want 503 naming the missing credential", resp.StatusCode, msg)
	}
}

func pktLine(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

func TestGitProxyGzipPushBody(t *testing.T) {
	g := newGitEnv(t)
	var mu sync.Mutex
	var gotBody []byte
	var gotEnc string
	capture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotBody, gotEnc = b, r.Header.Get("Content-Encoding")
		mu.Unlock()
		w.WriteHeader(200)
	}))
	defer capture.Close()
	px := httptest.NewServer(NewGitProxy(g.store, g.creds, capture.URL))
	defer px.Close()

	zero := strings.Repeat("0", 40)
	one := strings.Repeat("1", 40)
	post := func(ref string) (int, []byte) {
		plain := pktLine(zero+" "+one+" "+ref+"\x00report-status") + "0000" + "PACKDATA"
		var zb bytes.Buffer
		zw := gzip.NewWriter(&zb)
		zw.Write([]byte(plain))
		zw.Close()
		req, _ := http.NewRequestWithContext(context.Background(), "POST", px.URL+"/git-proxy/"+g.ws.ID+"/o/r/git-receive-pack", &zb)
		req.Header.Set("Content-Encoding", "gzip")
		req.Header.Set("Content-Type", "application/x-git-receive-pack-request")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		io.ReadAll(resp.Body)
		return resp.StatusCode, []byte(plain)
	}

	code, plain := post(BranchPrefix(g.ws.ID) + "TASK-1")
	if code != 200 {
		t.Fatalf("gzip push to workstream branch = %d", code)
	}
	mu.Lock()
	if !bytes.Equal(gotBody, plain) || gotEnc != "" {
		t.Errorf("upstream got enc=%q body=%q, want the decompressed request", gotEnc, gotBody)
	}
	gotBody = nil
	mu.Unlock()

	if code, _ := post("refs/heads/main"); code != 403 {
		t.Fatalf("gzip push to main = %d, want 403", code)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotBody != nil {
		t.Error("rejected gzip push reached the upstream")
	}
}

func TestGitProxyCheckPushCommands(t *testing.T) {
	zero, one := strings.Repeat("0", 40), strings.Repeat("1", 40)
	pre := BranchPrefix("w1")
	cmd := func(ref string) string { return pktLine(zero + " " + one + " " + ref + "\x00caps") }
	cases := []struct {
		name, in string
		ok       bool
	}{
		{"ok", cmd(pre+"TASK-1") + "0000PACK", true},
		{"two ok", cmd(pre+"a") + pktLine(zero+" "+one+" "+pre+"b") + "0000", true},
		{"main", cmd("refs/heads/main") + "0000", false},
		{"one bad of two", cmd(pre+"a") + pktLine(zero+" "+one+" refs/heads/main") + "0000", false},
		{"prefix only", cmd(pre) + "0000", false},
		{"traversal", cmd(pre+"../main") + "0000", false},
		{"other ws", cmd("refs/heads/ws-w2/a") + "0000", false},
		{"no commands", "0000", false},
		{"truncated", "00", false},
		{"bad length", "zzzz", false},
	}
	for _, c := range cases {
		prefix, err := checkPushCommands(strings.NewReader(c.in), "w1")
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
		if c.ok && !strings.HasPrefix(c.in, string(prefix)) {
			t.Errorf("%s: consumed %q is not a prefix", c.name, prefix)
		}
	}
}

// ---- open_pr ----

type fakeGitHubAPI struct {
	srv  *httptest.Server
	mu   sync.Mutex
	prs  []map[string]string
	auth string

	// PR state routes (phase 9): tests set these before calling.
	pulls    map[int]map[string]any         // GET /repos/o/r/pulls/N
	checks   map[string][]CheckRun          // GET /repos/o/r/commits/SHA/check-runs (paged)
	statuses map[string][]map[string]string // GET /repos/o/r/commits/SHA/status (paged)
	reviews  map[int][]map[string]any       // GET /repos/o/r/pulls/N/reviews
	merges   []string                       // "N:method"
	updates  []int                          // update-branch calls
	gql      []string                       // GraphQL node ids marked ready

	// PR page (phase 10).
	files    map[int][]PRFile         // GET .../pulls/N/files
	comments map[int][]map[string]any // GET .../issues/N/comments
	posted   []string                 // "N:EVENT:body" review posts
	ownPR    bool                     // refuse APPROVE and REQUEST_CHANGES as GitHub does for the PR's author
}

func newFakeGitHubAPI(t *testing.T) *fakeGitHubAPI {
	f := &fakeGitHubAPI{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.auth = r.Header.Get("Authorization")
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/o/r":
			json.NewEncoder(w).Encode(map[string]string{"default_branch": "trunk"})
		case r.Method == "POST" && r.URL.Path == "/repos/o/r/pulls":
			var raw map[string]any
			json.NewDecoder(r.Body).Decode(&raw)
			in := map[string]string{}
			for k, v := range raw {
				in[k] = fmt.Sprint(v)
			}
			f.prs = append(f.prs, in)
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]string{"html_url": fmt.Sprintf("https://github.com/o/r/pull/%d", len(f.prs))})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/") && strings.Count(r.URL.Path, "/") == 5 && r.Header.Get("Accept") == "application/vnd.github.diff":
			io.WriteString(w, "diff --git a/x b/x\n+hello\n")
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/files"):
			n, _ := strconv.Atoi(strings.Split(r.URL.Path, "/")[5])
			json.NewEncoder(w).Encode(f.files[n])
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/") && strings.HasSuffix(r.URL.Path, "/comments"):
			n, _ := strconv.Atoi(strings.Split(r.URL.Path, "/")[5])
			json.NewEncoder(w).Encode(f.comments[n])
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/reviews"):
			var in map[string]string
			json.NewDecoder(r.Body).Decode(&in)
			if f.ownPR && (in["event"] == "APPROVE" || in["event"] == "REQUEST_CHANGES") {
				w.WriteHeader(http.StatusUnprocessableEntity)
				verb := map[string]string{"APPROVE": "approve", "REQUEST_CHANGES": "request changes on"}[in["event"]]
				json.NewEncoder(w).Encode(map[string]any{"message": "Unprocessable Entity",
					"errors": []string{"Can not " + verb + " your own pull request"}})
				return
			}
			f.posted = append(f.posted, strings.Split(r.URL.Path, "/")[5]+":"+in["event"]+":"+in["body"])
			json.NewEncoder(w).Encode(map[string]any{"id": 1})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/") && strings.Count(r.URL.Path, "/") == 5:
			n, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/repos/o/r/pulls/"))
			if pr, ok := f.pulls[n]; ok {
				json.NewEncoder(w).Encode(pr)
				return
			}
			http.NotFound(w, r)
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/o/r/commits/") && strings.HasSuffix(r.URL.Path, "/check-runs"):
			sha := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/o/r/commits/"), "/check-runs")
			all := f.checks[sha]
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			if page < 1 {
				page = 1
			}
			lo, hi := (page-1)*100, page*100
			if lo > len(all) {
				lo = len(all)
			}
			if hi > len(all) {
				hi = len(all)
			}
			json.NewEncoder(w).Encode(map[string]any{"total_count": len(all), "check_runs": all[lo:hi]})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/o/r/commits/") && strings.HasSuffix(r.URL.Path, "/status"):
			sha := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/o/r/commits/"), "/status")
			all := f.statuses[sha]
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			if page < 1 {
				page = 1
			}
			lo, hi := (page-1)*100, page*100
			if lo > len(all) {
				lo = len(all)
			}
			if hi > len(all) {
				hi = len(all)
			}
			json.NewEncoder(w).Encode(map[string]any{"statuses": all[lo:hi]})
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/reviews"):
			n, _ := strconv.Atoi(strings.Split(r.URL.Path, "/")[5])
			json.NewEncoder(w).Encode(f.reviews[n])
		case r.Method == "PUT" && strings.HasSuffix(r.URL.Path, "/merge"):
			var in map[string]string
			json.NewDecoder(r.Body).Decode(&in)
			f.merges = append(f.merges, strings.Split(r.URL.Path, "/")[5]+":"+in["merge_method"])
			json.NewEncoder(w).Encode(map[string]any{"merged": true})
		case r.Method == "PUT" && strings.HasSuffix(r.URL.Path, "/update-branch"):
			n, _ := strconv.Atoi(strings.Split(r.URL.Path, "/")[5])
			f.updates = append(f.updates, n)
			w.WriteHeader(202)
			json.NewEncoder(w).Encode(map[string]string{"message": "Updating pull request branch."})
		case r.Method == "POST" && r.URL.Path == "/graphql":
			var in struct {
				Variables map[string]string `json:"variables"`
			}
			json.NewDecoder(r.Body).Decode(&in)
			f.gql = append(f.gql, in.Variables["id"])
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func TestOpenPRStoresURLOnWorkersTask(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	_, worker := w.addWorkerSandbox(t, ws, lead, "10.0.0.3")
	api := newFakeGitHubAPI(t)
	creds := &memCredStore{creds: map[string]*Credential{
		GitHubCredential: {ServiceName: GitHubCredential, Token: []byte(testGitToken)},
	}}
	w.mcp.SetPROpener(NewGitHubClient(creds, api.srv.URL))

	res, err := w.call(t, worker, "open_pr", `{"title":"Add feature","body":"details"}`)
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]any)
	if m["pr_url"] != "https://github.com/o/r/pull/1" {
		t.Fatalf("result = %v", m)
	}
	api.mu.Lock()
	pr := api.prs[0]
	if pr["head"] != TaskBranch(ws.ID, "TASK-1") || pr["base"] != "trunk" || pr["title"] != "Add feature" || pr["body"] != "details" {
		t.Errorf("PR request = %v", pr)
	}
	if api.auth != "Bearer "+testGitToken {
		t.Errorf("auth = %q", api.auth)
	}
	api.mu.Unlock()
	if task, _ := w.ws.GetTask(ws.ID, "TASK-1"); task.PRURL != "https://github.com/o/r/pull/1" {
		t.Errorf("task pr_url = %q", task.PRURL)
	}
	// Mirror carries it too.
	raw, _ := os.ReadFile(filepath.Join(w.ws.SharedDir(ws.ID), "tasks", "TASK-1", "task.json"))
	if !strings.Contains(string(raw), "pull/1") {
		t.Errorf("mirror missing pr_url: %s", raw)
	}

	// A second call returns the existing PR instead of opening another.
	res, err = w.call(t, worker, "open_pr", `{"title":"again"}`)
	if err != nil || res.(map[string]any)["existing"] != true {
		t.Fatalf("second call = %v, %v", res, err)
	}
	if len(api.prs) != 1 {
		t.Errorf("PRs opened = %d, want 1", len(api.prs))
	}
}

func TestOpenPRRefusals(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	_, worker := w.addWorkerSandbox(t, ws, lead, "10.0.0.3")

	if _, err := w.call(t, worker, "open_pr", `{"title":"x"}`); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Errorf("unconfigured: %v", err)
	}
	api := newFakeGitHubAPI(t)
	creds := &memCredStore{creds: map[string]*Credential{}}
	w.mcp.SetPROpener(NewGitHubClient(creds, api.srv.URL))

	if _, err := w.call(t, lead, "open_pr", `{"title":"x"}`); err == nil || !strings.Contains(err.Error(), "not available to a lead") {
		t.Errorf("lead: %v", err)
	}
	if _, err := w.call(t, worker, "open_pr", `{"task_id":"TASK-9","title":"x"}`); err == nil || !strings.Contains(err.Error(), "own task") {
		t.Errorf("other task: %v", err)
	}
	if _, err := w.call(t, worker, "open_pr", `{"title":" "}`); err == nil {
		t.Error("blank title accepted")
	}
	if _, err := w.call(t, worker, "open_pr", `{"title":"x"}`); err == nil || !strings.Contains(err.Error(), "credential") {
		t.Errorf("no token: %v", err)
	}
	if len(api.prs) != 0 {
		t.Errorf("PRs opened = %d, want 0", len(api.prs))
	}
}

func TestParseGitRepo(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/o/r":     "o/r",
		"https://github.com/o/r.git": "o/r",
		"https://github.com/o/r/":    "o/r",
		"git@github.com:o/r.git":     "o/r",
		"o/r":                        "o/r",
	} {
		got, err := ParseGitRepo(in)
		if err != nil || got.String() != want {
			t.Errorf("%q = %v, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "https://github.com/o", "https://github.com/o/r/extra"} {
		if _, err := ParseGitRepo(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

// The wip push runs wipScript in the sandbox; here it runs against a real
// clone through the proxy, as the worker's sandbox (127.0.0.1).
func TestGitProxyAcceptsWIPPushFromWipScript(t *testing.T) {
	g := newGitEnv(t)
	dir := t.TempDir()
	mustGit(t, dir, "clone", g.remote(), "r")
	work := filepath.Join(dir, "r")
	branch := TaskBranch(g.ws.ID, "TASK-1")
	mustGit(t, work, "checkout", "-b", branch)
	os.WriteFile(filepath.Join(work, "half-done.txt"), []byte("not committed\n"), 0o644)

	run := func() string {
		cmd := exec.Command("bash", "-c", wipScript, "wip", "timeout", branch+"-wip")
		cmd.Env = append(os.Environ(), "WORKSPACE_DIR="+work, "WORKSPACE_TASK=TASK-1",
			"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "HOME="+t.TempDir())
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("wip script: %v\n%s", err, out)
		}
		return string(out)
	}
	if out := run(); !strings.Contains(out, "WIP_PUSHED") {
		t.Fatalf("wip script output:\n%s", out)
	}
	if got := g.gh.branches(t); !strings.Contains(got, "refs/heads/"+branch+"-wip") {
		t.Fatalf("upstream branches = %q", got)
	}
	files := mustGit(t, g.gh.bare, "ls-tree", "--name-only", "refs/heads/"+branch+"-wip")
	if !strings.Contains(files, "half-done.txt") {
		t.Errorf("wip branch files = %q", files)
	}
	msg := mustGit(t, g.gh.bare, "log", "-1", "--format=%s", "refs/heads/"+branch+"-wip")
	if strings.TrimSpace(msg) != "wip(timeout): TASK-1" {
		t.Errorf("commit message = %q", msg)
	}
}

// Work the worker already pushed to its task branch is not unfinished.
func TestWIPScriptSkipsPushedWork(t *testing.T) {
	g := newGitEnv(t)
	dir := t.TempDir()
	mustGit(t, dir, "clone", g.remote(), "r")
	work := filepath.Join(dir, "r")
	branch := TaskBranch(g.ws.ID, "TASK-1")
	mustGit(t, work, "checkout", "-b", branch)
	os.WriteFile(filepath.Join(work, "done.txt"), []byte("done\n"), 0o644)
	mustGit(t, work, "add", ".")
	mustGit(t, work, "commit", "-m", "done")
	mustGit(t, work, "push", "origin", branch) // no -u, as workers are told

	cmd := exec.Command("bash", "-c", wipScript, "wip", "failed", branch+"-wip")
	cmd.Env = append(os.Environ(), "WORKSPACE_DIR="+work, "WORKSPACE_BRANCH="+branch,
		"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "HOME="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "WIP_CLEAN" {
		t.Fatalf("out = %q err = %v", out, err)
	}
	if got := g.gh.branches(t); strings.Contains(got, "-wip") {
		t.Errorf("a -wip branch was pushed for finished work: %q", got)
	}
}

func TestWIPScriptWithoutRepoDoesNothing(t *testing.T) {
	cmd := exec.Command("bash", "-c", wipScript, "wip", "failed", "ws-x/T-wip")
	cmd.Env = append(os.Environ(), "WORKSPACE_DIR="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "WIP_NONE" {
		t.Fatalf("out = %q err = %v", out, err)
	}
}
