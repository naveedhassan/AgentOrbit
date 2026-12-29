package internal

import (
	"context"
	"fmt"
	"log"
	"strconv"
)

// PRActor is the write side of GitHub the tracker uses for promotion and
// auto-merge. GitHubAs implements it; a source that does not disables both.
type PRActor interface {
	Merge(ctx context.Context, repo GitRepo, number int, method string) error
	ReadyForReview(ctx context.Context, nodeID string) error
	ListPRFiles(ctx context.Context, repo GitRepo, number int) ([]PRFile, error)
}

// prFixKind names the auto-fixable problem a change introduced, or "".
// Review changes win over CI, CI over conflicts.
func prFixKind(prev, cur PRState) string {
	if cur.State != PROpen && cur.State != PRDraft {
		return ""
	}
	switch {
	case cur.ReviewState == "changes_requested" && prev.ReviewState != "changes_requested":
		return "comments"
	case cur.Checks == "failure" && prev.Checks != "failure":
		return "ci"
	case cur.Mergeable == "conflicting" && prev.Mergeable != "conflicting":
		return "conflicts"
	}
	return ""
}

func fixEnabled(f PRAutoFix, kind string) bool {
	switch kind {
	case "comments":
		return f.Comments
	case "ci":
		return f.CI
	case "conflicts":
		return f.Conflicts
	}
	return false
}

var fixAdvice = map[string]string{
	"comments":  "A reviewer requested changes on your pull request.",
	"ci":        "Checks failed on your pull request.",
	"conflicts": "Your pull request has merge conflicts with the base branch.",
}

// routePREvent sends an auto-fixable change to the owning worker as a resume
// message. It returns routed=true when the worker took it. When the worker is
// gone (not completed with a saved session, or no owner) or the per-PR update
// limit is spent, the event goes to the lead; the returned summary says so.
func (t *PRTracker) routePREvent(prev, snap PRState, summary string) (routed bool, out string) {
	kind := prFixKind(prev, snap)
	if kind == "" {
		return false, summary
	}
	st, err := t.ws.store.GetSettings(snap.WorkstreamID)
	if err != nil || !fixEnabled(st.PRAutoFix, kind) {
		return false, summary
	}
	if prev.FixCount >= st.PRAutoFix.UpdateLimit {
		return false, fmt.Sprintf("%s (auto-fix limit of %d reached; not sent to the worker again, please take over)", summary, st.PRAutoFix.UpdateLimit)
	}
	task, err := t.ws.store.GetTask(snap.WorkstreamID, snap.TaskID)
	if err != nil || task == nil || task.OwnerExecutionID == "" || t.ws.resumer == nil {
		return false, summary + " (no worker owns this task; lead to handle)"
	}
	ex, err := t.ws.store.GetExecution(task.OwnerExecutionID)
	if err != nil || ex == nil || ex.State != StateCompleted || ex.SessionPath == "" {
		return false, summary + " (the owning worker is not available; lead to handle)"
	}
	msg := fmt.Sprintf("%s %s Pull the latest changes of your branch, fix it, and push to the same branch. (automatic message %d of %d for this PR)",
		fixAdvice[kind], summary, prev.FixCount+1, st.PRAutoFix.UpdateLimit)
	if task.PRURL != "" {
		msg += " PR: " + task.PRURL
	}
	if _, err := t.ws.store.db.Exec(`UPDATE pr SET fix_count = fix_count + 1 WHERE workstream_id = ? AND number = ?`, snap.WorkstreamID, snap.Number); err != nil {
		log.Printf("pr route %s #%d: %v", snap.WorkstreamID, snap.Number, err)
		return false, summary
	}
	go func() {
		if _, err := t.ws.resumer.resumeExecution(context.Background(), ex, msg); err != nil {
			log.Printf("workstream %s: pr route to %s: %v", snap.WorkstreamID, ex.ID, err)
			t.ws.store.InsertActivity(Activity{WorkstreamID: snap.WorkstreamID, ExecutionID: ex.ID, Role: RoleWorker, Kind: ActivityEvent,
				Name: "pr_route_failed", Summary: truncateActivity(summary + ": " + err.Error()), CreatedAt: t.clock.Now().UTC()})
			t.ws.publish(snap.WorkstreamID, WorkstreamChange{Kind: "activity"})
		}
	}()
	t.ws.publish(snap.WorkstreamID, WorkstreamChange{Kind: "agents", ID: ex.ID})
	return true, summary + " (sent to the owning worker)"
}

// afterSnapshot runs the GitHub-calling follow-ups of a stored snapshot.
func (t *PRTracker) afterSnapshot(ctx context.Context, prev *PRState, snap PRState) {
	if t.src == nil || prev == nil {
		return
	}
	ws, err := t.ws.store.GetWorkstream(snap.WorkstreamID)
	if err != nil || ws == nil {
		return
	}
	src := t.src(ws) // as the workstream's owner
	actor, _ := src.(PRActor)
	if actor == nil {
		return
	}
	repo, err := ParseGitRepo(ws.RepoURL)
	if err != nil {
		return
	}
	st, err := t.ws.store.GetSettings(snap.WorkstreamID)
	if err != nil {
		return
	}
	if snap.State == PRMerged && prev.State != PRMerged {
		t.promoteQueued(ctx, src, actor, snap.WorkstreamID, repo, st)
	}
	if snap.State == PROpen && !prev.sameAs(snap) {
		t.maybeAutoMerge(ctx, src, actor, repo, st, snap)
	}
}

// OpenPRCount is the number of the workstream's PRs that count against
// max_open_prs: open and not draft.
func (s *Store) OpenPRCount(wsID string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM pr WHERE workstream_id = ? AND state = ?`, wsID, PROpen).Scan(&n)
	return n, err
}

// promoteQueued takes queued drafts (lowest number first) out of draft while
// there is room under max_open_prs.
func (t *PRTracker) promoteQueued(ctx context.Context, src PRSource, actor PRActor, wsID string, repo GitRepo, st WorkstreamSettings) {
	if st.MaxOpenPRs <= 0 {
		return
	}
	rows, err := t.ws.store.ListPRStates(wsID)
	if err != nil {
		return
	}
	open, _ := t.ws.store.OpenPRCount(wsID)
	for _, r := range rows {
		if open >= st.MaxOpenPRs {
			return
		}
		if !r.Queued || r.State != PRDraft {
			continue
		}
		info, err := src.GetPR(ctx, repo, r.Number)
		if err != nil {
			log.Printf("pr promote %s #%d: %v", wsID, r.Number, err)
			continue
		}
		if err := actor.ReadyForReview(ctx, info.NodeID); err != nil {
			log.Printf("pr promote %s #%d: %v", wsID, r.Number, err)
			continue
		}
		if _, err := t.ws.store.db.Exec(`UPDATE pr SET state = ?, queued = 0 WHERE workstream_id = ? AND number = ?`, PROpen, wsID, r.Number); err != nil {
			log.Printf("pr promote %s #%d: %v", wsID, r.Number, err)
			continue
		}
		open++
		t.ws.store.InsertActivity(Activity{WorkstreamID: wsID, Role: "system", Kind: ActivityStateChange,
			Name: "pr_promoted", Summary: truncateActivity(fmt.Sprintf("PR #%d taken out of draft (a PR merged)", r.Number)), CreatedAt: t.clock.Now().UTC()})
		t.ws.publish(wsID, WorkstreamChange{Kind: "prs", ID: strconv.Itoa(r.Number)})
	}
}

func (t *PRTracker) maybeAutoMerge(ctx context.Context, src PRSource, actor PRActor, repo GitRepo, st WorkstreamSettings, snap PRState) {
	if !AutoMergeEligible(st) || !st.AutoMerge.Enabled || snap.ReviewState != "approved" || snap.Checks != "success" || snap.Mergeable == "conflicting" {
		return
	}
	// Re-read the PR: the head must still be the one that was reviewed, and
	// GitHub's own verdict (when it gives one) must be "clean".
	info, err := src.GetPR(ctx, repo, snap.Number)
	if err != nil {
		log.Printf("auto-merge %s #%d: re-read: %v", snap.WorkstreamID, snap.Number, err)
		return
	}
	if info.HeadSHA != snap.HeadSHA || (info.MergeableState != "" && info.MergeableState != "clean") {
		return
	}
	files, err := actor.ListPRFiles(ctx, repo, snap.Number)
	if err != nil {
		log.Printf("auto-merge %s #%d: files: %v", snap.WorkstreamID, snap.Number, err)
		return
	}
	if len(files) == 0 || len(files) > st.AutoMerge.MaxFiles {
		return
	}
	if err := actor.Merge(ctx, repo, snap.Number, "squash"); err != nil {
		log.Printf("auto-merge %s #%d: %v", snap.WorkstreamID, snap.Number, err)
		return
	}
	merged := snap
	merged.State = PRMerged
	merged.UpdatedAt = t.clock.Now()
	t.ws.store.InsertActivity(Activity{WorkstreamID: snap.WorkstreamID, Role: "system", Kind: ActivityStateChange,
		Name: "pr_auto_merged", Summary: truncateActivity(fmt.Sprintf("PR #%d merged automatically (%d files, approved, checks green)", snap.Number, len(files))), CreatedAt: t.clock.Now().UTC()})
	t.ws.publish(snap.WorkstreamID, WorkstreamChange{Kind: "activity"})
	if snap.TaskID != "" {
		if err := t.ws.markTaskDone(snap.WorkstreamID, snap.TaskID); err != nil {
			log.Printf("auto-merge %s #%d: task: %v", snap.WorkstreamID, snap.Number, err)
		}
	}
	// Records merged, tells the lead, and frees a queue slot.
	if _, err := t.applyPRSnapshot(merged); err != nil {
		log.Printf("auto-merge %s #%d: snapshot: %v", snap.WorkstreamID, snap.Number, err)
	}
}
