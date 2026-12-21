package internal

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"testing"

	"agentorbit/internal/connectors"
)

type prPageEnv struct {
	s     *Server
	api   *fakeGitHubAPI
	ws    Workstream
	conns *connectors.Store // github with a shared connection (testGitToken)
	users map[string]*User  // a (alice, owns ws), b, admin
}

// newPRPageEnv has alice's workstream (repo o/r) with TASK-1 whose PR #7 is
// open and already in the pr table.
func newPRPageEnv(t *testing.T) *prPageEnv {
	t.Helper()
	s, _, users := newAuthServer(t)
	s.workstreams.resumer = &fakeResumer{}
	s.workstreams.clock = newHoldClock()
	var ws Workstream
	decodeData(t, do(s, "POST", "/api/workstreams", "tok-a", `{"title":"feat","repo_url":"https://github.com/o/r"}`).Body.Bytes(), &ws)
	task, err := s.workstreams.CreateTask(ws.ID, "feature", "")
	if err != nil {
		t.Fatal(err)
	}
	prURL := "https://github.com/o/r/pull/7"
	if _, err := s.workstreams.UpdateTask(ws.ID, task.ID, TaskUpdate{PRURL: &prURL}); err != nil {
		t.Fatal(err)
	}
	api := newFakeGitHubAPI(t)
	api.pulls = map[int]map[string]any{7: {
		"number": 7, "node_id": "PR_node", "state": "open", "draft": false, "mergeable": true,
		"title": "Add feature", "body": "What changed", "html_url": prURL, "commits": 2,
		"user": map[string]string{"login": "worker"},
		"base": map[string]string{"ref": "main"}, "head": map[string]string{"sha": "sha1", "ref": "feat"},
	}}
	api.checks = map[string][]CheckRun{"sha1": {{Name: "ci", Status: "completed", Conclusion: "success"}}}
	api.files = map[int][]PRFile{7: {{Filename: "a.go", Status: "modified", Additions: 3, Deletions: 1, Patch: "@@ -1 +1 @@"}}}
	api.comments = map[int][]map[string]any{7: {{"user": map[string]string{"login": "carol"}, "body": "looks fine", "created_at": "2026-01-02T00:00:00Z"}}}
	api.reviews = map[int][]map[string]any{7: {{"id": 1, "state": "COMMENTED", "body": "nit", "submitted_at": "2026-01-01T00:00:00Z", "user": map[string]string{"login": "bob"}}}}
	conns := newGitHubConns(t, s.store, testGitToken)
	client := NewGitHubClient(conns, api.srv.URL)
	tr := NewPRTracker(s.workstreams, client.PRSources(), newFakeClock(), 0)
	s.SetPRPage(client.PRPageSources(), tr)
	if ok, err := tr.Refresh(context.Background(), ws.ID, GitRepo{Owner: "o", Name: "r"}, 7); err != nil || !ok {
		t.Fatalf("seed refresh: %v %v", ok, err)
	}
	return &prPageEnv{s: s, api: api, ws: ws, conns: conns, users: users}
}

func (p *prPageEnv) path(suffix string) string {
	return "/api/workstreams/" + p.ws.ID + "/prs" + suffix
}

func TestPRPageReadsListDetailAndDiff(t *testing.T) {
	p := newPRPageEnv(t)
	var list []prListItem
	decodeData(t, do(p.s, "GET", p.path(""), "tok-a", "").Body.Bytes(), &list)
	if len(list) != 1 || list[0].Number != 7 || list[0].TaskTitle != "feature" || list[0].Checks != "success" {
		t.Fatalf("list = %+v", list)
	}
	rec := do(p.s, "GET", p.path("/7"), "tok-a", "")
	if rec.Code != 200 {
		t.Fatalf("detail %d %s", rec.Code, rec.Body)
	}
	var d struct {
		Detail       PRDetail       `json:"detail"`
		Conversation []PRThreadItem `json:"conversation"`
		Files        []PRFile       `json:"files"`
		Checks       []CheckRun     `json:"checks"`
	}
	decodeData(t, rec.Body.Bytes(), &d)
	if d.Detail.Title != "Add feature" || d.Detail.Head != "feat" || d.Detail.Base != "main" || d.Detail.Author != "worker" {
		t.Errorf("detail = %+v", d.Detail)
	}
	if len(d.Conversation) != 2 || d.Conversation[0].User != "bob" || d.Conversation[1].User != "carol" {
		t.Errorf("conversation = %+v", d.Conversation)
	}
	if len(d.Files) != 1 || d.Files[0].Filename != "a.go" || len(d.Checks) != 1 {
		t.Errorf("files/checks = %+v %+v", d.Files, d.Checks)
	}
	diff := do(p.s, "GET", p.path("/7/diff"), "tok-a", "")
	if diff.Code != 200 || !strings.Contains(diff.Body.String(), "+hello") {
		t.Errorf("diff = %d %q", diff.Code, diff.Body)
	}
	if rec := do(p.s, "GET", p.path("/99"), "tok-a", ""); rec.Code != 404 {
		t.Errorf("unknown PR = %d", rec.Code)
	}
}

func TestPRPageOwnerCheckedAndSessionRequired(t *testing.T) {
	p := newPRPageEnv(t)
	for _, tok := range []string{"tok-b", ""} {
		for _, c := range [][2]string{{"GET", ""}, {"GET", "/7"}, {"GET", "/7/diff"}, {"POST", "/7/merge"}, {"POST", "/7/review"}} {
			rec := do(p.s, c[0], p.path(c[1]), tok, `{"method":"squash","event":"APPROVE"}`)
			want := 404
			if tok == "" {
				want = 401
			}
			if rec.Code != want {
				t.Errorf("%s %s as %q = %d, want %d", c[0], c[1], tok, rec.Code, want)
			}
		}
	}
	if len(p.api.merges) != 0 || len(p.api.posted) != 0 {
		t.Errorf("foreign user reached GitHub: %v %v", p.api.merges, p.api.posted)
	}
}

func TestPRPageRejectsAgentCallers(t *testing.T) {
	p := newPRPageEnv(t)
	// httptest requests come from 192.0.2.1; make that a sandbox's address.
	if err := p.s.store.CreateSandbox(&Sandbox{ID: "sb-agent", Subdomain: "sx-a", ContainerID: "sx-a", ContainerIP: "192.0.2.1", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{{"GET", ""}, {"GET", "/7"}, {"POST", "/7/merge"}, {"POST", "/7/review"}} {
		if rec := do(p.s, c[0], p.path(c[1]), "tok-a", `{"method":"squash","event":"APPROVE"}`); rec.Code != 403 {
			t.Errorf("agent %s %s = %d, want 403", c[0], c[1], rec.Code)
		}
	}
	if rec := do(p.s, "GET", "/api/pr-inbox", "tok-a", ""); rec.Code != 403 {
		t.Errorf("agent inbox = %d", rec.Code)
	}
	if len(p.api.merges) != 0 {
		t.Errorf("agent merged: %v", p.api.merges)
	}
}

func TestPRPageMergeMovesTaskToDone(t *testing.T) {
	p := newPRPageEnv(t)
	rec := do(p.s, "POST", p.path("/7/merge"), "tok-a", `{"method":"squash"}`)
	if rec.Code != 200 {
		t.Fatalf("merge %d %s", rec.Code, rec.Body)
	}
	if len(p.api.merges) != 1 || p.api.merges[0] != "7:squash" {
		t.Errorf("merges = %v", p.api.merges)
	}
	task, _ := p.s.workstreams.GetTask(p.ws.ID, "TASK-1")
	if task.Status != TaskDone {
		t.Errorf("task = %s", task.Status)
	}
	row, _ := p.s.store.GetPRState(p.ws.ID, 7)
	if row.State != PRMerged {
		t.Errorf("row = %s", row.State)
	}
	acts, _ := p.s.store.ListActivity(p.ws.ID, 0, 20)
	found := false
	for _, a := range acts {
		found = found || a.Name == "pr_merged"
	}
	if !found {
		t.Error("no pr_merged activity row")
	}
	// A merged PR cannot be merged again.
	if rec := do(p.s, "POST", p.path("/7/merge"), "tok-a", `{"method":"squash"}`); rec.Code != 409 {
		t.Errorf("second merge = %d", rec.Code)
	}
}

func TestMergeValidation(t *testing.T) {
	p := newPRPageEnv(t)
	if rec := do(p.s, "POST", p.path("/7/merge"), "tok-a", `{"method":"fast-forward"}`); rec.Code != 400 {
		t.Errorf("bad method = %d", rec.Code)
	}
	if rec := do(p.s, "POST", p.path("/7/merge"), "tok-a", `nope`); rec.Code != 400 {
		t.Errorf("bad body = %d", rec.Code)
	}
	// Draft PRs are not merged.
	row, _ := p.s.store.GetPRState(p.ws.ID, 7)
	row.State = PRDraft
	p.s.store.UpsertPRState(*row)
	if rec := do(p.s, "POST", p.path("/7/merge"), "tok-a", `{"method":"merge"}`); rec.Code != 409 {
		t.Errorf("draft = %d", rec.Code)
	}
	if len(p.api.merges) != 0 {
		t.Errorf("merged anyway: %v", p.api.merges)
	}
}

func TestPRPageNeedsGitHubToken(t *testing.T) {
	p := newPRPageEnv(t)
	if err := p.conns.DeleteConnection(context.Background(), GitHubCredential, ""); err != nil {
		t.Fatal(err)
	}
	if rec := do(p.s, "POST", p.path("/7/merge"), "tok-a", `{"method":"merge"}`); rec.Code != 503 || !strings.Contains(rec.Body.String(), "Connectors page") {
		t.Errorf("no token = %d %s", rec.Code, rec.Body)
	}
	// The stored list still works without GitHub.
	if rec := do(p.s, "GET", p.path(""), "tok-a", ""); rec.Code != 200 {
		t.Errorf("list = %d", rec.Code)
	}
}

// PR page calls act as the workstream's owner: alice's own connection, not
// another user's or the shared one.
func TestPRPageActsAsWorkstreamOwner(t *testing.T) {
	p := newPRPageEnv(t)
	ctx := context.Background()
	if _, err := p.conns.PutConnection(ctx, GitHubCredential, p.users["a"].ID, "alice-tok", "@alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.conns.PutConnection(ctx, GitHubCredential, p.users["b"].ID, "bob-tok", "@bob"); err != nil {
		t.Fatal(err)
	}
	if rec := do(p.s, "POST", p.path("/7/merge"), "tok-a", `{"method":"squash"}`); rec.Code != 200 {
		t.Fatalf("merge = %d %s", rec.Code, rec.Body)
	}
	p.api.mu.Lock()
	defer p.api.mu.Unlock()
	if len(p.api.merges) != 1 || p.api.auth != "Bearer alice-tok" {
		t.Errorf("merges = %v auth = %q, want one merge as alice", p.api.merges, p.api.auth)
	}
}

func TestPRPageReview(t *testing.T) {
	p := newPRPageEnv(t)
	if rec := do(p.s, "POST", p.path("/7/review"), "tok-a", `{"event":"APPROVE"}`); rec.Code != 200 {
		t.Fatalf("approve %d %s", rec.Code, rec.Body)
	}
	if rec := do(p.s, "POST", p.path("/7/review"), "tok-a", `{"event":"REQUEST_CHANGES","body":"fix it"}`); rec.Code != 200 {
		t.Fatalf("request changes %d %s", rec.Code, rec.Body)
	}
	want := []string{"7:APPROVE:", "7:REQUEST_CHANGES:fix it"}
	if strings.Join(p.api.posted, "|") != strings.Join(want, "|") {
		t.Errorf("posted = %v", p.api.posted)
	}
	for _, body := range []string{`{"event":"COMMENT"}`, `{"event":"REQUEST_CHANGES","body":"  "}`, `{"event":"MERGE"}`} {
		if rec := do(p.s, "POST", p.path("/7/review"), "tok-a", body); rec.Code != 400 {
			t.Errorf("%s = %d", body, rec.Code)
		}
	}
	if len(p.api.posted) != 2 {
		t.Errorf("invalid reviews reached GitHub: %v", p.api.posted)
	}
}

// Workers open PRs with the same GitHub account the PR page reviews with, and
// GitHub refuses an author's approval or change request. Approve says why
// (and that merging is the approval); a change request keeps its feedback as
// a comment and says so.
func TestPRPageReviewOfOwnPullRequest(t *testing.T) {
	p := newPRPageEnv(t)
	p.api.mu.Lock()
	p.api.ownPR = true
	p.api.mu.Unlock()

	rec := do(p.s, "POST", p.path("/7/review"), "tok-a", `{"event":"APPROVE"}`)
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "Merge it here") {
		t.Errorf("approve own PR = %d %s, want 409 explaining", rec.Code, rec.Body)
	}
	rec = do(p.s, "POST", p.path("/7/review"), "tok-a", `{"event":"REQUEST_CHANGES","body":"fix it"}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"event":"COMMENT"`) || !strings.Contains(rec.Body.String(), "Posted as a comment") {
		t.Errorf("request changes on own PR = %d %s, want 200 posted as a comment", rec.Code, rec.Body)
	}
	p.api.mu.Lock()
	posted := append([]string(nil), p.api.posted...)
	p.api.mu.Unlock()
	if strings.Join(posted, "|") != "7:COMMENT:fix it" {
		t.Errorf("posted = %v, want the feedback as one comment", posted)
	}
}

func TestPRPageReviewInboxAcrossWorkstreams(t *testing.T) {
	p := newPRPageEnv(t)
	// A second workstream of alice with a PR already approved, one of bob's, and a draft.
	other := func(tok, title string, num int, state, review string) {
		var ws Workstream
		decodeData(t, do(p.s, "POST", "/api/workstreams", tok, `{"title":"`+title+`"}`).Body.Bytes(), &ws)
		if err := p.s.store.UpsertPRState(PRState{WorkstreamID: ws.ID, Number: num, State: state, Mergeable: "mergeable",
			Checks: "success", ReviewState: review, HeadSHA: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	other("tok-a", "approved one", 20, PROpen, "approved")
	other("tok-a", "draft one", 21, PRDraft, "none")
	other("tok-a", "needs eyes", 22, PROpen, "changes_requested")
	other("tok-b", "bobs", 23, PROpen, "none")
	var inbox []prListItem
	decodeData(t, do(p.s, "GET", "/api/pr-inbox", "tok-a", "").Body.Bytes(), &inbox)
	var got []string
	for _, i := range inbox {
		got = append(got, i.Workstream+"#"+strconv.Itoa(i.Number))
	}
	if strings.Join(sorted(got), ",") != "feat#7,needs eyes#22" {
		t.Errorf("inbox = %v", got)
	}
	if rec := do(p.s, "GET", "/api/pr-inbox", "", ""); rec.Code != 401 {
		t.Errorf("anonymous inbox = %d", rec.Code)
	}
}

func sorted(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}
