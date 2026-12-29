package internal

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// routeEnv is a PR env whose TASK has a real owner worker (completed with a
// saved session) and whose PR #7 is the one under test.
type routeEnv struct {
	*prEnv
	resumer *fakeResumer
	ex      *Execution
	lead    *Sandbox
}

func newRouteEnv(t *testing.T) *routeEnv {
	t.Helper()
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	r := &fakeResumer{}
	w.ws.resumer = r
	w.ws.clock = newHoldClock()
	ex, _ := w.addWorkerSandbox(t, ws, lead, "10.0.0.3")
	w.setState(t, ex, StateCompleted, map[string]any{"session_path": "/data/s.db"})
	taskID := w.store.ExecutionTaskID(ex.ID)
	url := "https://github.com/o/r/pull/7"
	if _, err := w.ws.UpdateTask(ws.ID, taskID, TaskUpdate{PRURL: &url}); err != nil {
		t.Fatal(err)
	}
	api := newFakeGitHubAPI(t)
	api.pulls = map[int]map[string]any{7: {
		"number": 7, "node_id": "PR_7", "state": "open", "draft": false, "mergeable": true,
		"head": map[string]string{"sha": "sha1"},
	}}
	api.checks = map[string][]CheckRun{"sha1": {{Name: "ci", Status: "completed", Conclusion: "success"}}}
	creds := &memCredStore{creds: map[string]*Credential{
		GitHubCredential: {ServiceName: GitHubCredential, Token: []byte(testGitToken)},
	}}
	clock := newFakeClock()
	tr := NewPRTracker(w.ws, NewGitHubClient(creds, api.srv.URL), clock, 0)
	pe := &prEnv{wsEnv: w, wsID: ws.ID, api: api, tracker: tr, clock: clock}
	re := &routeEnv{prEnv: pe, resumer: r, ex: ex, lead: lead}
	pe.poll(t) // first sighting records the row
	return re
}

func (p *prEnv) poll(t *testing.T) {
	t.Helper()
	if n := p.tracker.PollOnce(context.Background()); n == 0 {
		t.Fatal("poll refreshed nothing")
	}
}

func (p *prEnv) review(user, state string) {
	p.api.reviews = map[int][]map[string]any{7: {{"id": 1, "state": state, "commit_id": "sha1", "author_association": "MEMBER", "user": map[string]string{"login": user}}}}
}

func (p *prEnv) setSettings(t *testing.T, patch map[string]any) {
	t.Helper()
	if err := p.store.PatchSettings(p.wsID, patch); err != nil {
		t.Fatal(err)
	}
}

func TestPRRouteChangesRequestedReachesOwner(t *testing.T) {
	e := newRouteEnv(t)
	e.review("alice", "CHANGES_REQUESTED")
	e.poll(t)
	waitFor(t, "owner resumed", func() bool { return len(e.resumer.messages()) == 1 })
	if e.resumer.ids[0] != e.ex.ID || !strings.Contains(e.resumer.messages()[0], "requested changes") {
		t.Fatalf("resume = %v %v", e.resumer.ids, e.resumer.messages())
	}
	if evs := e.prEvents(t); len(evs) != 0 {
		t.Errorf("lead inbox should be empty, got %d events", len(evs))
	}
	if row, _ := e.store.GetPRState(e.wsID, 7); row.FixCount != 1 {
		t.Errorf("fix_count = %d", row.FixCount)
	}
}

func TestPRRouteFallsBackToLeadWhenWorkerGoneOrDisabled(t *testing.T) {
	e := newRouteEnv(t)
	e.setState(t, e.ex, StateFailed, nil)
	e.review("alice", "CHANGES_REQUESTED")
	e.poll(t)
	evs := e.prEvents(t)
	if len(evs) != 1 || !strings.Contains(eventSummary(evs[0]), "lead to handle") {
		t.Fatalf("events = %+v", evs)
	}
	if len(e.resumer.messages()) != 0 {
		t.Error("worker was messaged")
	}

	// Disabled kind: CI failure goes to the lead even with a live worker.
	e2 := newRouteEnv(t)
	e2.setSettings(t, map[string]any{"pr_auto_fix": map[string]any{"ci": false, "update_limit": 3}})
	e2.api.checks["sha1"] = []CheckRun{{Name: "ci", Status: "completed", Conclusion: "failure"}}
	e2.poll(t)
	if evs := e2.prEvents(t); len(evs) != 1 || len(e2.resumer.messages()) != 0 {
		t.Fatalf("disabled ci: events=%d msgs=%v", len(evs), e2.resumer.messages())
	}
}

func TestPRRouteUpdateLimitStopsLoops(t *testing.T) {
	e := newRouteEnv(t)
	e.setSettings(t, map[string]any{"pr_auto_fix": map[string]any{"ci": true, "comments": true, "conflicts": true, "update_limit": 1}})
	e.review("alice", "CHANGES_REQUESTED")
	e.poll(t)
	waitFor(t, "first fix sent", func() bool { return len(e.resumer.messages()) == 1 })
	e.review("alice", "APPROVED")
	e.poll(t)
	e.review("alice", "CHANGES_REQUESTED")
	e.poll(t)
	evs := e.prEvents(t)
	var limited bool
	for _, ev := range evs {
		limited = limited || strings.Contains(eventSummary(ev), "auto-fix limit of 1 reached")
	}
	if !limited {
		t.Fatalf("no limit event: %+v", evs)
	}
	if len(e.resumer.messages()) != 1 {
		t.Errorf("worker messaged %d times, want 1", len(e.resumer.messages()))
	}
}

func TestPRRouteSettingsValidation(t *testing.T) {
	e := newRouteEnv(t)
	for _, patch := range []map[string]any{
		{"pr_auto_fix": map[string]any{"update_limit": -1}},
		{"max_open_prs": -2},
		{"auto_merge": map[string]any{"enabled": true, "max_files": 0}},
	} {
		if err := e.store.PatchSettings(e.wsID, patch); err == nil {
			t.Errorf("%v accepted", patch)
		}
	}
	st, _ := e.store.GetSettings(e.wsID)
	if !st.PRAutoFix.CI || st.PRAutoFix.UpdateLimit != 3 || st.AutoMerge.Enabled || st.AutoMerge.MaxFiles != 5 {
		t.Errorf("defaults = %+v", st)
	}
}

func TestPRQueueThirdPROpensAsDraftAndPromotesOnMerge(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	w.ws.resumer = &fakeResumer{}
	w.ws.clock = newHoldClock()
	api := newFakeGitHubAPI(t)
	creds := &memCredStore{creds: map[string]*Credential{
		GitHubCredential: {ServiceName: GitHubCredential, Token: []byte(testGitToken)},
	}}
	gh := NewGitHubClient(creds, api.srv.URL)
	w.mcp.SetPROpener(gh)
	tr := NewPRTracker(w.ws, gh, newFakeClock(), 0)
	if err := w.store.PatchSettings(ws.ID, map[string]any{"max_open_prs": 2}); err != nil {
		t.Fatal(err)
	}
	api.pulls = map[int]map[string]any{}
	for i := 1; i <= 3; i++ {
		_, sb := w.addWorkerSandbox(t, ws, lead, fmt.Sprintf("10.0.0.%d", 2+i))
		if _, err := w.call(t, sb, "open_pr", fmt.Sprintf(`{"title":"PR %d"}`, i)); err != nil {
			t.Fatal(err)
		}
		api.pulls[i] = map[string]any{"number": i, "node_id": fmt.Sprintf("PR_%d", i), "state": "open",
			"draft": i == 3, "mergeable": true, "head": map[string]string{"sha": fmt.Sprintf("s%d", i)}}
	}
	if api.prs[0]["draft"] != "" || api.prs[1]["draft"] != "" || api.prs[2]["draft"] != "true" {
		t.Fatalf("draft flags = %v %v %v", api.prs[0]["draft"], api.prs[1]["draft"], api.prs[2]["draft"])
	}
	row, _ := w.store.GetPRState(ws.ID, 3)
	if row == nil || row.State != PRDraft || !row.Queued {
		t.Fatalf("row 3 = %+v", row)
	}

	tr.PollOnce(context.Background()) // records current state, nothing merged yet
	if len(api.gql) != 0 {
		t.Fatalf("promoted too early: %v", api.gql)
	}
	api.pulls[1]["merged"] = true
	api.pulls[1]["state"] = "closed"
	tr.PollOnce(context.Background())
	if len(api.gql) != 1 || api.gql[0] != "PR_3" {
		t.Fatalf("gql = %v", api.gql)
	}
	api.pulls[3]["draft"] = false // what GitHub reports after ReadyForReview
	tr.PollOnce(context.Background())
	row, _ = w.store.GetPRState(ws.ID, 3)
	if row.State != PROpen || row.Queued {
		t.Errorf("row 3 after promotion = %+v", row)
	}
}

func TestAutoMergeOnlyWhenHighApprovedGreenAndSmall(t *testing.T) {
	files := func(n int) []PRFile {
		out := make([]PRFile, n)
		for i := range out {
			out[i] = PRFile{Filename: fmt.Sprintf("f%d.go", i), Status: "modified"}
		}
		return out
	}
	// The PR starts unapproved with pending checks; the test then flips it.
	run := func(t *testing.T, patch map[string]any, nfiles int, checks, review string) *routeEnv {
		e := newRouteEnv(t)
		e.setSettings(t, patch)
		e.api.files = map[int][]PRFile{7: files(nfiles)}
		e.api.checks["sha1"] = []CheckRun{{Name: "ci", Status: "completed", Conclusion: checks}}
		if review != "" {
			e.review("alice", review)
		}
		e.poll(t)
		return e
	}
	on := map[string]any{"autonomy": "high", "auto_merge": map[string]any{"enabled": true, "max_files": 3}}

	e := run(t, on, 2, "success", "APPROVED")
	if len(e.api.merges) != 1 || e.api.merges[0] != "7:squash" {
		t.Fatalf("merges = %v", e.api.merges)
	}
	if row, _ := e.store.GetPRState(e.wsID, 7); row.State != PRMerged {
		t.Errorf("row = %+v", row)
	}
	for name, c := range map[string]struct {
		patch  map[string]any
		files  int
		checks string
		review string
	}{
		"medium autonomy": {map[string]any{"autonomy": "medium", "auto_merge": map[string]any{"enabled": true, "max_files": 3}}, 2, "success", "APPROVED"},
		"switch off":      {map[string]any{"autonomy": "high"}, 2, "success", "APPROVED"},
		"too many files":  {on, 4, "success", "APPROVED"},
		"checks red":      {on, 2, "failure", "APPROVED"},
		"not approved":    {on, 2, "success", ""},
	} {
		if e := run(t, c.patch, c.files, c.checks, c.review); len(e.api.merges) != 0 {
			t.Errorf("%s: merged %v", name, e.api.merges)
		}
	}
}

func TestAutoMergeIgnoresStaleAndOutsideApprovals(t *testing.T) {
	on := map[string]any{"autonomy": "high", "auto_merge": map[string]any{"enabled": true, "max_files": 3}}
	run := func(t *testing.T, review map[string]any, mergeableState string) *routeEnv {
		e := newRouteEnv(t)
		e.setSettings(t, on)
		e.api.files = map[int][]PRFile{7: {{Filename: "a.go", Status: "modified"}}}
		e.api.pulls[7]["mergeable_state"] = mergeableState
		e.api.reviews = map[int][]map[string]any{7: {review}}
		e.poll(t)
		return e
	}
	rv := func(commit, assoc string) map[string]any {
		return map[string]any{"id": 1, "state": "APPROVED", "commit_id": commit, "author_association": assoc, "user": map[string]string{"login": "alice"}}
	}
	if e := run(t, rv("sha1", "COLLABORATOR"), "clean"); len(e.api.merges) != 1 {
		t.Errorf("trusted current approval did not merge: %v", e.api.merges)
	}
	if e := run(t, rv("old-sha", "MEMBER"), "clean"); len(e.api.merges) != 0 {
		t.Errorf("approval of an old sha merged: %v", e.api.merges)
	}
	if e := run(t, rv("sha1", "CONTRIBUTOR"), "clean"); len(e.api.merges) != 0 {
		t.Errorf("non-collaborator approval merged: %v", e.api.merges)
	}
	if e := run(t, rv("sha1", "MEMBER"), "blocked"); len(e.api.merges) != 0 {
		t.Errorf("mergeable_state blocked still merged: %v", e.api.merges)
	}
}

func TestSummarizeReviewsHeadAndAssociation(t *testing.T) {
	rv := func(user, state, commit, assoc string) PRReview {
		return PRReview{User: user, State: state, CommitID: commit, AuthorAssociation: assoc}
	}
	if got := SummarizeReviews([]PRReview{rv("a", "APPROVED", "old", "OWNER")}, "new"); got != "none" {
		t.Errorf("old sha = %s", got)
	}
	if got := SummarizeReviews([]PRReview{rv("a", "APPROVED", "new", "NONE")}, "new"); got != "none" {
		t.Errorf("outsider = %s", got)
	}
	if got := SummarizeReviews([]PRReview{rv("a", "APPROVED", "new", "OWNER")}, "new"); got != "approved" {
		t.Errorf("owner = %s", got)
	}
}

func TestListChecksPaginatesAndReadsStatuses(t *testing.T) {
	p := newPREnv(t)
	c := NewGitHubClient(&memCredStore{creds: map[string]*Credential{
		GitHubCredential: {ServiceName: GitHubCredential, Token: []byte(testGitToken)},
	}}, p.api.srv.URL)
	var many []CheckRun
	for i := 0; i < 230; i++ {
		many = append(many, CheckRun{Name: fmt.Sprint("c", i), Status: "completed", Conclusion: "success"})
	}
	many[225].Conclusion = "failure" // only visible on page 3
	p.api.mu.Lock()
	p.api.checks["big"] = many
	p.api.statuses = map[string][]map[string]string{"big": {{"context": "legacy", "state": "pending"}}}
	p.api.mu.Unlock()
	runs, err := c.ListChecks(context.Background(), GitRepo{"o", "r"}, "big")
	if err != nil || len(runs) != 231 {
		t.Fatalf("runs = %d, %v", len(runs), err)
	}
	if got := SummarizeChecks(runs); got != "failure" {
		t.Errorf("summary = %s", got)
	}
}
