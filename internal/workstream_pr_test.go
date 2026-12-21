package internal

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"agentorbit/internal/connectors"
)

type prEnv struct {
	*wsEnv
	wsID    string
	api     *fakeGitHubAPI
	tracker *PRTracker
	clock   *fakeClock
	conns   *connectors.Store // github with a shared connection (testGitToken)
}

// newPREnv has one workstream (repo o/r) with TASK-1 whose PR is #7.
func newPREnv(t *testing.T) *prEnv {
	t.Helper()
	w := newWSEnv(t)
	ws, _ := w.newWorkstream(t, "10.0.0.2")
	w.ws.resumer = &fakeResumer{}
	w.ws.clock = newHoldClock() // wakes wait forever; tests read the inbox
	task, err := w.ws.CreateTask(ws.ID, "feature", "")
	if err != nil {
		t.Fatal(err)
	}
	url := "https://github.com/o/r/pull/7"
	if _, err := w.ws.UpdateTask(ws.ID, task.ID, TaskUpdate{PRURL: &url}); err != nil {
		t.Fatal(err)
	}
	api := newFakeGitHubAPI(t)
	api.pulls = map[int]map[string]any{7: {
		"number": 7, "node_id": "PR_node", "state": "open", "draft": false, "mergeable": true,
		"head": map[string]string{"sha": "sha1"},
	}}
	api.checks = map[string][]CheckRun{"sha1": {{Name: "ci", Status: "in_progress"}}}
	conns := newGitHubConns(t, w.store, testGitToken)
	clock := newFakeClock()
	tr := NewPRTracker(w.ws, NewGitHubClient(conns, api.srv.URL).PRSources(), clock, 0)
	return &prEnv{wsEnv: w, wsID: ws.ID, api: api, tracker: tr, clock: clock, conns: conns}
}

func eventSummary(e WorkstreamEvent) string {
	var pl eventPayload
	json.Unmarshal([]byte(e.Payload), &pl)
	return pl.Summary
}

func (p *prEnv) prEvents(t *testing.T) []WorkstreamEvent {
	t.Helper()
	evs, err := p.store.UndeliveredEvents(p.wsID)
	if err != nil {
		t.Fatal(err)
	}
	var out []WorkstreamEvent
	for _, e := range evs {
		if e.Kind == EventPR {
			out = append(out, e)
		}
	}
	return out
}

func TestGitHubClientPRCalls(t *testing.T) {
	p := newPREnv(t)
	ctx := context.Background()
	c := NewGitHubClient(p.conns, p.api.srv.URL).For(connectors.Caller{})
	repo := GitRepo{"o", "r"}

	info, err := c.GetPR(ctx, repo, 7)
	if err != nil || info.HeadSHA != "sha1" || info.Mergeable == nil || !*info.Mergeable || info.NodeID != "PR_node" {
		t.Fatalf("GetPR = %+v, %v", info, err)
	}
	p.api.reviews = map[int][]map[string]any{7: {{"id": 1, "state": "APPROVED", "commit_id": "sha1", "user": map[string]string{"login": "alice"}}}}
	revs, err := c.ListReviews(ctx, repo, 7)
	if err != nil || len(revs) != 1 || revs[0].User != "alice" || revs[0].State != "APPROVED" {
		t.Fatalf("ListReviews = %+v, %v", revs, err)
	}
	runs, err := c.ListChecks(ctx, repo, "sha1")
	if err != nil || len(runs) != 1 || runs[0].Name != "ci" {
		t.Fatalf("ListChecks = %+v, %v", runs, err)
	}
	if err := c.Merge(ctx, repo, 7, "squash"); err != nil {
		t.Fatal(err)
	}
	if err := c.Merge(ctx, repo, 7, "fast-forward"); err == nil {
		t.Error("invalid merge method accepted")
	}
	if err := c.UpdateBranch(ctx, repo, 7); err != nil {
		t.Fatal(err)
	}
	if err := c.ReadyForReview(ctx, "PR_node"); err != nil {
		t.Fatal(err)
	}
	if len(p.api.merges) != 1 || p.api.merges[0] != "7:squash" || len(p.api.updates) != 1 || len(p.api.gql) != 1 || p.api.gql[0] != "PR_node" {
		t.Errorf("merges=%v updates=%v gql=%v", p.api.merges, p.api.updates, p.api.gql)
	}
	if _, err := c.GetPR(ctx, repo, 99); err == nil {
		t.Error("missing PR did not error")
	}
	empty := newGitHubConns(t, newTestStore(t), "")
	if !c.HasToken() || NewGitHubClient(empty, "").For(connectors.Caller{}).HasToken() || NewGitHubClient(nil, "").For(connectors.Caller{}).HasToken() {
		t.Error("HasToken wrong")
	}
}

func TestPRStateSummaries(t *testing.T) {
	if got := SummarizeChecks(nil); got != "none" {
		t.Errorf("no checks = %s", got)
	}
	ok := CheckRun{Status: "completed", Conclusion: "success"}
	if got := SummarizeChecks([]CheckRun{ok, {Status: "queued"}}); got != "pending" {
		t.Errorf("pending = %s", got)
	}
	if got := SummarizeChecks([]CheckRun{ok, {Status: "completed", Conclusion: "failure"}, {Status: "queued"}}); got != "failure" {
		t.Errorf("failure = %s", got)
	}
	if got := SummarizeChecks([]CheckRun{ok, {Status: "completed", Conclusion: "skipped"}}); got != "success" {
		t.Errorf("success = %s", got)
	}
	rv := func(user, state string) PRReview {
		return PRReview{User: user, State: state, CommitID: "h", AuthorAssociation: "MEMBER"}
	}
	if got := SummarizeReviews([]PRReview{rv("a", "APPROVED"), rv("b", "CHANGES_REQUESTED")}, "h"); got != "changes_requested" {
		t.Errorf("changes = %s", got)
	}
	if got := SummarizeReviews([]PRReview{rv("b", "CHANGES_REQUESTED"), rv("b", "APPROVED")}, "h"); got != "approved" {
		t.Errorf("latest wins = %s", got)
	}
	if got := SummarizeReviews([]PRReview{rv("a", "APPROVED"), rv("a", "DISMISSED"), rv("c", "COMMENTED")}, "h"); got != "none" {
		t.Errorf("dismissed = %s", got)
	}
	if PRNumberFromURL("https://github.com/o/r/pull/12") != 12 || PRNumberFromURL("nope") != 0 {
		t.Error("PRNumberFromURL")
	}
}

func TestPRStatePollWritesRowAndEmitsOnChange(t *testing.T) {
	p := newPREnv(t)
	ctx := context.Background()

	if n := p.tracker.PollOnce(ctx); n != 1 {
		t.Fatalf("first poll refreshed %d", n)
	}
	row, _ := p.store.GetPRState(p.wsID, 7)
	if row == nil || row.TaskID != "TASK-1" || row.State != PROpen || row.Checks != "pending" ||
		row.Mergeable != "mergeable" || row.ReviewState != "none" || row.HeadSHA != "sha1" {
		t.Fatalf("row = %+v", row)
	}
	if evs := p.prEvents(t); len(evs) != 0 {
		t.Fatalf("first sighting emitted %d events", len(evs))
	}

	// Unchanged: still no event.
	p.tracker.PollOnce(ctx)
	if evs := p.prEvents(t); len(evs) != 0 {
		t.Fatalf("unchanged poll emitted %d events", len(evs))
	}

	// Checks go red and a reviewer asks for changes: one event per change.
	p.api.checks["sha1"] = []CheckRun{{Name: "ci", Status: "completed", Conclusion: "failure"}}
	p.tracker.PollOnce(ctx)
	p.api.reviews = map[int][]map[string]any{7: {{"id": 1, "state": "CHANGES_REQUESTED", "user": map[string]string{"login": "bob"}}}}
	p.tracker.PollOnce(ctx)
	evs := p.prEvents(t)
	if len(evs) != 2 || !strings.Contains(eventSummary(evs[0]), "checks pending -> failure") || !strings.Contains(eventSummary(evs[1]), "review none -> changes_requested") {
		t.Fatalf("events = %+v", evs)
	}
	if !strings.Contains(evs[0].Payload, "TASK-1") {
		t.Errorf("event has no task: %s", evs[0].Payload)
	}

	// Merged: event, then the PR leaves the poll set.
	p.api.pulls[7]["state"] = "closed"
	p.api.pulls[7]["merged"] = true
	p.tracker.PollOnce(ctx)
	if row, _ := p.store.GetPRState(p.wsID, 7); row.State != PRMerged {
		t.Errorf("state = %s", row.State)
	}
	if n := p.tracker.PollOnce(ctx); n != 0 {
		t.Errorf("merged PR still polled (%d)", n)
	}
	if evs := p.prEvents(t); len(evs) != 3 {
		t.Errorf("events = %d, want 3", len(evs))
	}
	rows, _ := p.store.ListPRStates(p.wsID)
	if len(rows) != 1 {
		t.Errorf("rows = %d", len(rows))
	}
}

func TestPRStatePollerOffWithoutToken(t *testing.T) {
	p := newPREnv(t)
	if err := p.conns.DeleteConnection(context.Background(), GitHubCredential, ""); err != nil {
		t.Fatal(err)
	}
	if n := p.tracker.PollOnce(context.Background()); n != 0 {
		t.Errorf("polled %d without a token", n)
	}
	if rows, _ := p.store.ListPRStates(p.wsID); len(rows) != 0 {
		t.Errorf("rows written without a token")
	}
}

func TestPRStateRunUsesInjectedClockAndInterval(t *testing.T) {
	p := newPREnv(t)
	tr := NewPRTracker(p.ws, p.tracker.src, p.clock, 0)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { tr.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(p.clock.Waits()) < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if w := p.clock.Waits(); len(w) < 2 || w[0] != 60*time.Second {
		t.Errorf("waits = %v", w)
	}
	if row, _ := p.store.GetPRState(p.wsID, 7); row == nil {
		t.Error("Run did not write the pr row")
	}
}

// ---- webhook ----

func sign1(secret string, body []byte) string {
	m := hmac.New(sha1.New, []byte(secret))
	m.Write(body)
	return "sha1=" + hex.EncodeToString(m.Sum(nil))
}

func sign256(secret string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

func TestWebhookVerifierSha1AndSha256(t *testing.T) {
	v := NewHMACVerifier(map[string][]byte{"github": []byte("s3cret")})
	body := []byte(`{"a":1}`)
	cases := []struct {
		name, sig string
		ok        bool
	}{
		{"sha256", sign256("s3cret", body), true},
		{"sha1", sign1("s3cret", body), true},
		{"bare sha256 hex", strings.TrimPrefix(sign256("s3cret", body), "sha256="), true},
		{"sha1 digest labelled sha256", "sha256=" + strings.TrimPrefix(sign1("s3cret", body), "sha1="), false},
		{"sha256 digest labelled sha1", "sha1=" + strings.TrimPrefix(sign256("s3cret", body), "sha256="), false},
		{"wrong secret sha1", sign1("nope", body), false},
		{"wrong secret sha256", sign256("nope", body), false},
		{"tampered body", sign1("s3cret", []byte(`{"a":2}`)), false},
		{"not hex", "sha1=zz", false},
		{"empty", "", false},
	}
	for _, c := range cases {
		if err := v.Verify("github", body, c.sig); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

func githubHook(h *WebhookHandler, event, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/hooks/github", strings.NewReader(body))
	req.Header.Set("X-GitHub-Event", event)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestWebhookGitHubPRSignaturesPingAndRepoFilter(t *testing.T) {
	p := newPREnv(t)
	h := NewWebhookHandler(p.store, p.o, p.tmpls)
	h.RegisterVerifier("github", NewHMACVerifier(map[string][]byte{"github": []byte("s3cret")}))
	h.SetPRTracker(p.tracker)
	prBody := `{"action":"synchronize","number":7,"pull_request":{"number":7},"repository":{"full_name":"o/r"}}`
	b := []byte(prBody)

	// Unsigned and badly signed are refused when a secret is configured.
	if rec := githubHook(h, "pull_request", prBody, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("unsigned = %d", rec.Code)
	}
	if rec := githubHook(h, "ping", `{}`, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("unsigned ping = %d", rec.Code)
	}
	if rec := githubHook(h, "pull_request", prBody, map[string]string{"X-Hub-Signature-256": sign256("wrong", b)}); rec.Code != http.StatusUnauthorized {
		t.Errorf("bad sha256 = %d", rec.Code)
	}
	if rec := githubHook(h, "pull_request", prBody, map[string]string{"X-Hub-Signature": sign1("wrong", b)}); rec.Code != http.StatusUnauthorized {
		t.Errorf("bad sha1 = %d", rec.Code)
	}
	if row, _ := p.store.GetPRState(p.wsID, 7); row != nil {
		t.Fatal("rejected delivery wrote a row")
	}

	// Ping, signed with the legacy header.
	ping := `{"zen":"hi"}`
	rec := githubHook(h, "ping", ping, map[string]string{"X-Hub-Signature": sign1("s3cret", []byte(ping))})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "pong") {
		t.Errorf("ping = %d %s", rec.Code, rec.Body.String())
	}

	// A sha1-signed PR delivery updates the row; sha256 works too.
	rec = githubHook(h, "pull_request", prBody, map[string]string{"X-Hub-Signature": sign1("s3cret", b)})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"handled":true`) {
		t.Fatalf("sha1 PR = %d %s", rec.Code, rec.Body.String())
	}
	row, _ := p.store.GetPRState(p.wsID, 7)
	if row == nil || row.Checks != "pending" {
		t.Fatalf("row = %+v", row)
	}
	p.api.checks["sha1"] = []CheckRun{{Name: "ci", Status: "completed", Conclusion: "success"}}
	suite := `{"action":"completed","check_suite":{"pull_requests":[{"number":7}]},"repository":{"full_name":"O/R"}}`
	rec = githubHook(h, "check_suite", suite, map[string]string{"X-Hub-Signature-256": sign256("s3cret", []byte(suite))})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"handled":true`) {
		t.Fatalf("sha256 check_suite = %d %s", rec.Code, rec.Body.String())
	}
	if row, _ := p.store.GetPRState(p.wsID, 7); row.Checks != "success" {
		t.Errorf("checks = %s", row.Checks)
	}
	if evs := p.prEvents(t); len(evs) != 1 || !strings.Contains(eventSummary(evs[0]), "checks pending -> success") {
		t.Errorf("events = %+v", evs)
	}

	// Another repository is acknowledged but ignored.
	other := `{"number":7,"pull_request":{"number":7},"repository":{"full_name":"x/y"}}`
	rec = githubHook(h, "pull_request", other, map[string]string{"X-Hub-Signature-256": sign256("s3cret", []byte(other))})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"handled":false`) {
		t.Errorf("other repo = %d %s", rec.Code, rec.Body.String())
	}
	// A PR no task owns is ignored too.
	unknown := `{"number":99,"pull_request":{"number":99},"repository":{"full_name":"o/r"}}`
	rec = githubHook(h, "pull_request", unknown, map[string]string{"X-Hub-Signature-256": sign256("s3cret", []byte(unknown))})
	if !strings.Contains(rec.Body.String(), `"handled":false`) {
		t.Errorf("unknown PR = %s", rec.Body.String())
	}
	if row, _ := p.store.GetPRState(p.wsID, 99); row != nil {
		t.Error("row written for a PR no task owns")
	}
}

func TestWebhookGitHubWithoutSecretStaysOpen(t *testing.T) {
	p := newPREnv(t)
	h := NewWebhookHandler(p.store, p.o, p.tmpls)
	h.SetPRTracker(p.tracker)
	rec := githubHook(h, "ping", `{}`, nil)
	if rec.Code != http.StatusOK {
		t.Errorf("unsigned ping with no secret configured = %d", rec.Code)
	}
}

// slowPRSource answers its first GetPR slowly (head "A") and later ones at once
// (head "B"), so an unserialized pair of refreshes would apply A over B.
type slowPRSource struct {
	mu      sync.Mutex
	calls   int
	started chan struct{}
	gate    chan struct{}
}

func (s *slowPRSource) HasToken() bool { return true }
func (s *slowPRSource) GetPR(ctx context.Context, repo GitRepo, number int) (*PRInfo, error) {
	s.mu.Lock()
	s.calls++
	n := s.calls
	s.mu.Unlock()
	if n == 1 {
		close(s.started)
		<-s.gate
		return &PRInfo{Number: number, State: "open", HeadSHA: "A"}, nil
	}
	return &PRInfo{Number: number, State: "open", HeadSHA: "B"}, nil
}
func (s *slowPRSource) ListChecks(ctx context.Context, repo GitRepo, sha string) ([]CheckRun, error) {
	if sha == "A" {
		return []CheckRun{{Name: "ci", Status: "completed", Conclusion: "success"}}, nil
	}
	return []CheckRun{{Name: "ci", Status: "in_progress"}}, nil
}
func (s *slowPRSource) ListReviews(ctx context.Context, repo GitRepo, number int) ([]PRReview, error) {
	return nil, nil
}

func TestConcurrentRefreshesApplyInFetchOrder(t *testing.T) {
	p := newPREnv(t)
	src := &slowPRSource{started: make(chan struct{}), gate: make(chan struct{})}
	p.tracker.src = func(*Workstream) PRSource { return src }
	// Seed the row so later snapshots are changes, not first sightings.
	p.store.UpsertPRState(PRState{WorkstreamID: p.wsID, TaskID: "TASK-1", Number: 7, State: PROpen, Mergeable: "unknown", Checks: "none", ReviewState: "none", HeadSHA: "seed", UpdatedAt: time.Now()})
	repo := GitRepo{"o", "r"}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); p.tracker.Refresh(context.Background(), p.wsID, repo, 7) }()
	<-src.started
	go func() { defer wg.Done(); p.tracker.Refresh(context.Background(), p.wsID, repo, 7) }()
	time.Sleep(50 * time.Millisecond) // B is waiting behind A
	close(src.gate)
	wg.Wait()
	row, _ := p.store.GetPRState(p.wsID, 7)
	if row.HeadSHA != "B" || row.Checks != "pending" {
		t.Fatalf("final row = %+v, want the later refresh's data (B, pending)", row)
	}
	if evs := p.prEvents(t); len(evs) != 2 {
		t.Errorf("events = %d, want exactly the two real transitions", len(evs))
	}
}

func TestWebhookGitHubPRStreamNeedsConfiguredSecret(t *testing.T) {
	p := newPREnv(t)
	h := NewWebhookHandler(p.store, p.o, p.tmpls)
	h.SetPRTracker(p.tracker)
	prBody := `{"action":"synchronize","number":7,"pull_request":{"number":7},"repository":{"full_name":"o/r"}}`
	// No verifier at all: a forged delivery must not refresh anything.
	githubHook(h, "pull_request", prBody, nil)
	if row, _ := p.store.GetPRState(p.wsID, 7); row != nil {
		t.Fatalf("unauthenticated delivery refreshed the PR: %+v", row)
	}
	// With a secret configured, a correctly signed delivery does.
	h.RegisterVerifier("github", NewHMACVerifier(map[string][]byte{"github": []byte("s3cret")}))
	rec := githubHook(h, "pull_request", prBody, map[string]string{"X-Hub-Signature-256": sign256("s3cret", []byte(prBody))})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"handled":true`) {
		t.Fatalf("signed delivery = %d %s", rec.Code, rec.Body.String())
	}
	if row, _ := p.store.GetPRState(p.wsID, 7); row == nil {
		t.Fatal("signed delivery did not refresh")
	}
}
