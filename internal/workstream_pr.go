package internal

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// EventPR is the inbox kind written when a PR's tracked state changes.
const EventPR = "pr_event"

// DefaultPRPollInterval is how often open PRs are re-read as a backup to webhooks.
const DefaultPRPollInterval = 60 * time.Second

// PR states stored in the pr table.
const (
	PROpen   = "open"
	PRDraft  = "draft"
	PRClosed = "closed"
	PRMerged = "merged"
)

// PRState is one row of the pr table.
type PRState struct {
	WorkstreamID string    `json:"workstream_id"`
	TaskID       string    `json:"task_id"`
	Number       int       `json:"number"`
	State        string    `json:"state"`        // open | draft | closed | merged
	Mergeable    string    `json:"mergeable"`    // mergeable | conflicting | unknown
	Checks       string    `json:"checks"`       // none | pending | success | failure
	ReviewState  string    `json:"review_state"` // none | approved | changes_requested
	HeadSHA      string    `json:"head_sha"`
	UpdatedAt    time.Time `json:"updated_at"`
	Queued       bool      `json:"queued"`    // opened as a draft by the max_open_prs queue
	FixCount     int       `json:"fix_count"` // auto-fix messages sent to the worker
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (p PRState) sameAs(o PRState) bool {
	return p.State == o.State && p.Mergeable == o.Mergeable && p.Checks == o.Checks &&
		p.ReviewState == o.ReviewState && p.HeadSHA == o.HeadSHA
}

func (s *Store) migratePRs() error {
	_, err := s.db.Exec(`
	CREATE TABLE IF NOT EXISTS pr (
		workstream_id TEXT NOT NULL REFERENCES workstreams(id) ON DELETE CASCADE,
		task_id       TEXT NOT NULL DEFAULT '',
		number        INTEGER NOT NULL,
		state         TEXT NOT NULL DEFAULT 'open',
		mergeable     TEXT NOT NULL DEFAULT 'unknown',
		checks        TEXT NOT NULL DEFAULT 'none',
		review_state  TEXT NOT NULL DEFAULT 'none',
		head_sha      TEXT NOT NULL DEFAULT '',
		updated_at    TEXT NOT NULL,
		queued        INTEGER NOT NULL DEFAULT 0,
		fix_count     INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (workstream_id, number)
	);
	CREATE INDEX IF NOT EXISTS idx_pr_state ON pr(state);`)
	if err != nil {
		return fmt.Errorf("pr table: %w", err)
	}
	for _, col := range []string{"queued INTEGER NOT NULL DEFAULT 0", "fix_count INTEGER NOT NULL DEFAULT 0"} {
		name := strings.Fields(col)[0]
		var n int
		s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('pr') WHERE name=?", name).Scan(&n)
		if n == 0 {
			if _, err := s.db.Exec("ALTER TABLE pr ADD COLUMN " + col); err != nil {
				return fmt.Errorf("add pr.%s column: %w", name, err)
			}
		}
	}
	return nil
}

const prCols = `workstream_id, task_id, number, state, mergeable, checks, review_state, head_sha, updated_at, queued, fix_count`

func scanPR(sc interface{ Scan(...any) error }) (*PRState, error) {
	p := &PRState{}
	var updated string
	var queued int
	if err := sc.Scan(&p.WorkstreamID, &p.TaskID, &p.Number, &p.State, &p.Mergeable, &p.Checks, &p.ReviewState, &p.HeadSHA, &updated, &queued, &p.FixCount); err != nil {
		return nil, err
	}
	p.Queued = queued != 0
	p.UpdatedAt = parseTime(updated)
	return p, nil
}

// GetPRState returns nil when the PR has no row.
func (s *Store) GetPRState(wsID string, number int) (*PRState, error) {
	p, err := scanPR(s.db.QueryRow(`SELECT `+prCols+` FROM pr WHERE workstream_id = ? AND number = ?`, wsID, number))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return p, err
}

// ListPRStates returns the workstream's PR rows, lowest number first (never nil).
func (s *Store) ListPRStates(wsID string) ([]*PRState, error) {
	rows, err := s.db.Query(`SELECT `+prCols+` FROM pr WHERE workstream_id = ? ORDER BY number`, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PRState{}
	for rows.Next() {
		p, err := scanPR(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// UpsertPRState writes the row.
func (s *Store) UpsertPRState(p PRState) error {
	_, err := s.db.Exec(`INSERT INTO pr (`+prCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0)
		ON CONFLICT(workstream_id, number) DO UPDATE SET task_id = excluded.task_id, state = excluded.state,
		mergeable = excluded.mergeable, checks = excluded.checks, review_state = excluded.review_state,
		head_sha = excluded.head_sha, updated_at = excluded.updated_at`,
		p.WorkstreamID, p.TaskID, p.Number, p.State, p.Mergeable, p.Checks, p.ReviewState, p.HeadSHA, p.UpdatedAt.Format(timeFormat), boolInt(p.Queued))
	return err
}

var prURLNumber = regexp.MustCompile(`/pull/(\d+)`)

// PRNumberFromURL extracts N from https://github.com/o/r/pull/N.
func PRNumberFromURL(prURL string) int {
	u, err := url.Parse(prURL)
	if err != nil {
		return 0
	}
	m := prURLNumber.FindStringSubmatch(u.Path)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// SummarizeChecks reduces check runs to none | pending | success | failure.
func SummarizeChecks(runs []CheckRun) string {
	if len(runs) == 0 {
		return "none"
	}
	pending := false
	for _, r := range runs {
		if r.Status != "completed" {
			pending = true
			continue
		}
		switch r.Conclusion {
		case "success", "neutral", "skipped":
		default: // failure, cancelled, timed_out, action_required, ...
			return "failure"
		}
	}
	if pending {
		return "pending"
	}
	return "success"
}

// reviewerTrusted reports whether a review from this author association may
// approve a merge.
func reviewerTrusted(assoc string) bool {
	switch assoc {
	case "OWNER", "MEMBER", "COLLABORATOR":
		return true
	}
	return false
}

// SummarizeReviews takes each reviewer's latest decisive review: any
// changes_requested wins, then approved, else none. An approval only counts
// when it was given on headSHA (the PR's current head) by an owner, member or
// collaborator; a later push or an outside reviewer's approval is ignored.
// changes_requested always blocks, whoever wrote it (the safe direction).
func SummarizeReviews(reviews []PRReview, headSHA string) string {
	latest := map[string]string{}
	for _, r := range reviews { // oldest first
		switch r.State {
		case "APPROVED":
			if r.CommitID == headSHA && headSHA != "" && reviewerTrusted(r.AuthorAssociation) {
				latest[r.User] = r.State
			} else {
				delete(latest, r.User)
			}
		case "CHANGES_REQUESTED":
			latest[r.User] = r.State
		case "DISMISSED":
			delete(latest, r.User)
		}
	}
	approved := false
	for _, st := range latest {
		if st == "CHANGES_REQUESTED" {
			return "changes_requested"
		}
		approved = true
	}
	if approved {
		return "approved"
	}
	return "none"
}

// PRSource is the GitHub calls the tracker needs, made as one caller
// (GitHubAs implements it).
type PRSource interface {
	HasToken() bool
	GetPR(ctx context.Context, repo GitRepo, number int) (*PRInfo, error)
	ListChecks(ctx context.Context, repo GitRepo, sha string) ([]CheckRun, error)
	ListReviews(ctx context.Context, repo GitRepo, number int) ([]PRReview, error)
}

// PRTracker keeps the pr table current. The poller and the webhook both end
// in applyPRSnapshot, so they cannot disagree about what changed.
type PRTracker struct {
	ws *WorkstreamManager
	// src gives the GitHub calls for one workstream, made as its owner
	// (GitHubClient.PRSources). nil disables the tracker.
	src      func(ws *Workstream) PRSource
	clock    Clock
	interval time.Duration
	mu       sync.Mutex // guards the stored-row read-modify-write in applyLocked and refreshLocks
	// refreshLocks serializes Refresh per PR (workstream+number): a poll and a
	// webhook refresh of one PR fetch and apply in order, so an older snapshot
	// can never overwrite a newer one.
	refreshLocks map[string]*sync.Mutex
}

func (t *PRTracker) refreshLock(wsID string, number int) *sync.Mutex {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.refreshLocks == nil {
		t.refreshLocks = map[string]*sync.Mutex{}
	}
	key := wsID + "#" + strconv.Itoa(number)
	l := t.refreshLocks[key]
	if l == nil {
		l = &sync.Mutex{}
		t.refreshLocks[key] = l
	}
	return l
}

func NewPRTracker(ws *WorkstreamManager, src func(ws *Workstream) PRSource, clock Clock, interval time.Duration) *PRTracker {
	if clock == nil {
		clock = realClock{}
	}
	if interval <= 0 {
		interval = DefaultPRPollInterval
	}
	return &PRTracker{ws: ws, src: src, clock: clock, interval: interval}
}

// Run polls until ctx ends. A workstream whose owner has no GitHub token
// (and with no shared one) is skipped.
func (t *PRTracker) Run(ctx context.Context) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-t.clock.After(t.interval):
		}
		if ctx.Err() != nil {
			return
		}
		t.PollOnce(ctx)
	}
}

// PollOnce refreshes every tracked PR that is still open (or has no row yet)
// of workstreams whose owner has a GitHub token (theirs or the shared one).
// It returns the number refreshed.
func (t *PRTracker) PollOnce(ctx context.Context) int {
	if t.src == nil {
		return 0
	}
	wss, err := t.ws.store.ListWorkstreams(nil)
	if err != nil {
		log.Printf("pr poll: %v", err)
		return 0
	}
	n := 0
	for _, ws := range wss {
		if ws.State == WorkstreamArchived {
			continue
		}
		repo, err := ParseGitRepo(ws.RepoURL)
		if err != nil {
			continue
		}
		src := t.src(ws)
		if !src.HasToken() {
			continue
		}
		tasks, _ := t.ws.store.ListTasks(ws.ID)
		for _, task := range tasks {
			num := PRNumberFromURL(task.PRURL)
			if num == 0 {
				continue
			}
			if cur, _ := t.ws.store.GetPRState(ws.ID, num); cur != nil && cur.State != PROpen && cur.State != PRDraft {
				continue
			}
			if _, err := t.refresh(ctx, src, ws.ID, repo, num); err != nil {
				log.Printf("pr poll: %s #%d: %v", ws.ID, num, err)
				continue
			}
			n++
		}
	}
	return n
}

// Refresh reads one PR from GitHub, as the workstream's owner, and applies
// the snapshot. A PR that no task of the workstream owns is ignored.
func (t *PRTracker) Refresh(ctx context.Context, wsID string, repo GitRepo, number int) (bool, error) {
	if t.src == nil {
		return false, nil
	}
	ws, err := t.ws.store.GetWorkstream(wsID)
	if err != nil {
		return false, err
	}
	if ws == nil {
		return false, nil
	}
	return t.refresh(ctx, t.src(ws), wsID, repo, number)
}

func (t *PRTracker) refresh(ctx context.Context, src PRSource, wsID string, repo GitRepo, number int) (bool, error) {
	taskID := ""
	tasks, _ := t.ws.store.ListTasks(wsID)
	for _, task := range tasks {
		if PRNumberFromURL(task.PRURL) == number {
			taskID = task.ID
		}
	}
	if taskID == "" {
		return false, nil
	}
	l := t.refreshLock(wsID, number)
	l.Lock()
	defer l.Unlock()
	info, err := src.GetPR(ctx, repo, number)
	if err != nil {
		return false, err
	}
	snap := PRState{WorkstreamID: wsID, TaskID: taskID, Number: number, HeadSHA: info.HeadSHA, Mergeable: "unknown", UpdatedAt: t.clock.Now()}
	switch {
	case info.Merged:
		snap.State = PRMerged
	case info.State == "closed":
		snap.State = PRClosed
	case info.Draft:
		snap.State = PRDraft
	default:
		snap.State = PROpen
	}
	if info.Mergeable != nil {
		snap.Mergeable = map[bool]string{true: "mergeable", false: "conflicting"}[*info.Mergeable]
	}
	if info.HeadSHA != "" {
		runs, err := src.ListChecks(ctx, repo, info.HeadSHA)
		if err != nil {
			return false, err
		}
		snap.Checks = SummarizeChecks(runs)
	} else {
		snap.Checks = "none"
	}
	reviews, err := src.ListReviews(ctx, repo, number)
	if err != nil {
		return false, err
	}
	snap.ReviewState = SummarizeReviews(reviews, info.HeadSHA)
	_, err = t.applyPRSnapshot(snap)
	return err == nil, err
}

// applyPRSnapshot stores the snapshot and, when it differs from the stored
// row, emits one pr_event. A first sighting only records the row. The event
// goes to the owning worker when it is an auto-fixable problem (see
// routePREvent), else to the lead. Merge, promotion and auto-merge follow
// after the lock is released because they call GitHub.
func (t *PRTracker) applyPRSnapshot(snap PRState) (bool, error) {
	changed, prev, err := t.applyLocked(snap)
	if err != nil {
		return changed, err
	}
	t.afterSnapshot(context.Background(), prev, snap)
	return changed, nil
}

func (t *PRTracker) applyLocked(snap PRState) (bool, *PRState, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	store := t.ws.store
	prev, err := store.GetPRState(snap.WorkstreamID, snap.Number)
	if err != nil {
		return false, nil, err
	}
	if err := store.UpsertPRState(snap); err != nil {
		return false, nil, err
	}
	t.ws.publish(snap.WorkstreamID, WorkstreamChange{Kind: "prs", ID: strconv.Itoa(snap.Number)})
	if prev == nil || prev.sameAs(snap) {
		return false, prev, nil
	}
	summary := fmt.Sprintf("PR #%d: %s", snap.Number, describePRChange(*prev, snap))
	routed, summary := t.routePREvent(*prev, snap, summary)
	// Automations match the pr_event stream first.
	t.ws.FireGitHubAutomations(snap, summary)
	b, _ := json.Marshal(eventPayload{TaskID: snap.TaskID, Summary: summary})
	id, err := store.InsertEvent(snap.WorkstreamID, EventPR, string(b), t.clock.Now())
	if err != nil {
		return true, prev, err
	}
	if routed {
		// The worker already has it; the row stays as the audit trail.
		return true, prev, store.MarkEventsDelivered([]int64{id}, t.clock.Now())
	}
	t.ws.scheduleWake(snap.WorkstreamID)
	return true, prev, nil
}

func describePRChange(old, cur PRState) string {
	var parts []string
	add := func(name, o, n string) {
		if o != n {
			parts = append(parts, fmt.Sprintf("%s %s -> %s", name, o, n))
		}
	}
	add("state", old.State, cur.State)
	add("mergeable", old.Mergeable, cur.Mergeable)
	add("checks", old.Checks, cur.Checks)
	add("review", old.ReviewState, cur.ReviewState)
	if old.HeadSHA != cur.HeadSHA {
		parts = append(parts, "new commits pushed")
	}
	return strings.Join(parts, ", ")
}

// HandleWebhook refreshes the PRs a GitHub delivery names, in every workstream
// whose repository matches fullName (owner/repo). With no numbers it looks the
// PRs up by head sha. It returns how many tracked PRs it refreshed; zero means
// the delivery was for another repository or an untracked PR.
func (t *PRTracker) HandleWebhook(ctx context.Context, fullName string, numbers []int, sha string) (int, error) {
	if t.src == nil {
		return 0, nil
	}
	wss, err := t.ws.store.ListWorkstreams(nil)
	if err != nil {
		return 0, err
	}
	refreshed := 0
	for _, ws := range wss {
		repo, err := ParseGitRepo(ws.RepoURL)
		if err != nil || !strings.EqualFold(repo.String(), fullName) {
			continue
		}
		nums := numbers
		if len(nums) == 0 && sha != "" {
			rows, _ := t.ws.store.ListPRStates(ws.ID)
			for _, r := range rows {
				if r.HeadSHA == sha {
					nums = append(nums, r.Number)
				}
			}
		}
		src := t.src(ws)
		for _, n := range nums {
			ok, err := t.refresh(ctx, src, ws.ID, repo, n)
			if err != nil {
				return refreshed, err
			}
			if ok {
				refreshed++
			}
		}
	}
	return refreshed, nil
}

// prStateNote is the pull request table as the orchestrator holds it, for the
// lead's resume messages. The lead cannot see GitHub, so without it a PR it
// has not watched merge gets reported as merged. Empty when there are no PRs.
func (w *WorkstreamManager) prStateNote(wsID string) string {
	prs, err := w.store.ListPRStates(wsID)
	if err != nil || len(prs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\nPull requests right now (from GitHub through the orchestrator):\n")
	for _, p := range prs {
		fmt.Fprintf(&b, "- #%d", p.Number)
		if p.TaskID != "" {
			fmt.Fprintf(&b, " (%s)", p.TaskID)
		}
		fmt.Fprintf(&b, ": %s", p.State)
		if p.State == PROpen || p.State == PRDraft {
			fmt.Fprintf(&b, ", %s, checks %s, review %s", p.Mergeable, p.Checks, p.ReviewState)
		}
		b.WriteString("\n")
	}
	b.WriteString("Call a PR merged only if it is listed as merged here. The user approves merges.")
	return b.String()
}
