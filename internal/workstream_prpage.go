package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ---- GitHub client calls used by the PR page ----

// PRDetail is the header of a pull request.
type PRDetail struct {
	Title   string `json:"title"`
	Body    string `json:"body"`
	Author  string `json:"author"`
	URL     string `json:"url"`
	Base    string `json:"base"`
	Head    string `json:"head"`
	Commits int    `json:"commits"`
}

// PRFile is one changed file of a pull request.
type PRFile struct {
	Filename  string `json:"filename"`
	Status    string `json:"status"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Patch     string `json:"patch"`
}

// PRThreadItem is one entry of the conversation: a review or an issue comment.
type PRThreadItem struct {
	Kind      string `json:"kind"` // review | comment
	User      string `json:"user"`
	State     string `json:"state,omitempty"` // review state
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
}

// Review events GitHub accepts.
const (
	ReviewApprove        = "APPROVE"
	ReviewRequestChanges = "REQUEST_CHANGES"
	ReviewComment        = "COMMENT"
)

func prPath(repo GitRepo, number int) string {
	return repoPath(repo) + "/pulls/" + strconv.Itoa(number)
}

// GetPRDetail reads the title, description and branches.
func (a *GitHubAs) GetPRDetail(ctx context.Context, repo GitRepo, number int) (*PRDetail, error) {
	var raw struct {
		Title   string `json:"title"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
		Commits int    `json:"commits"`
		User    struct {
			Login string `json:"login"`
		} `json:"user"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
		Head struct {
			Ref string `json:"ref"`
		} `json:"head"`
	}
	if _, err := a.do(ctx, http.MethodGet, prPath(repo, number), nil, &raw); err != nil {
		return nil, err
	}
	return &PRDetail{Title: raw.Title, Body: raw.Body, Author: raw.User.Login, URL: raw.HTMLURL,
		Base: raw.Base.Ref, Head: raw.Head.Ref, Commits: raw.Commits}, nil
}

// ListPRFiles returns the changed files (first 100).
func (a *GitHubAs) ListPRFiles(ctx context.Context, repo GitRepo, number int) ([]PRFile, error) {
	var out []PRFile
	if _, err := a.do(ctx, http.MethodGet, prPath(repo, number)+"/files?per_page=100", nil, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []PRFile{}
	}
	return out, nil
}

// GetPRDiff returns the unified diff.
func (a *GitHubAs) GetPRDiff(ctx context.Context, repo GitRepo, number int) (string, error) {
	var diff string
	_, err := a.doAccept(ctx, http.MethodGet, a.g.apiBase+prPath(repo, number), "application/vnd.github.diff", nil, &diff)
	return diff, err
}

// ListPRThread returns reviews (with their text) and issue comments, oldest first.
func (a *GitHubAs) ListPRThread(ctx context.Context, repo GitRepo, number int) ([]PRThreadItem, error) {
	type user struct {
		Login string `json:"login"`
	}
	var reviews []struct {
		User        user   `json:"user"`
		State       string `json:"state"`
		Body        string `json:"body"`
		SubmittedAt string `json:"submitted_at"`
	}
	if _, err := a.do(ctx, http.MethodGet, prPath(repo, number)+"/reviews?per_page=100", nil, &reviews); err != nil {
		return nil, err
	}
	var comments []struct {
		User      user   `json:"user"`
		Body      string `json:"body"`
		CreatedAt string `json:"created_at"`
	}
	if _, err := a.do(ctx, http.MethodGet, repoPath(repo)+"/issues/"+strconv.Itoa(number)+"/comments?per_page=100", nil, &comments); err != nil {
		return nil, err
	}
	out := []PRThreadItem{}
	for _, r := range reviews {
		out = append(out, PRThreadItem{Kind: "review", User: r.User.Login, State: r.State, Body: r.Body, CreatedAt: r.SubmittedAt})
	}
	for _, c := range comments {
		out = append(out, PRThreadItem{Kind: "comment", User: c.User.Login, Body: c.Body, CreatedAt: c.CreatedAt})
	}
	// RFC 3339 timestamps sort as strings.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].CreatedAt < out[j-1].CreatedAt; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, nil
}

// CreateReview submits a review. event is APPROVE, REQUEST_CHANGES or COMMENT.
func (a *GitHubAs) CreateReview(ctx context.Context, repo GitRepo, number int, event, body string) error {
	switch event {
	case ReviewApprove, ReviewRequestChanges, ReviewComment:
	default:
		return fmt.Errorf("invalid review event %q", event)
	}
	in := map[string]string{"event": event}
	if body != "" {
		in["body"] = body
	}
	status, err := a.do(ctx, http.MethodPost, prPath(repo, number)+"/reviews", in, nil)
	if err != nil && status == http.StatusUnprocessableEntity && strings.Contains(strings.ToLower(err.Error()), "your own pull request") {
		return fmt.Errorf("%w: %v", ErrOwnPullRequest, err)
	}
	return err
}

// ErrOwnPullRequest is GitHub refusing to let a pull request's author approve
// it or request changes on it. Workers open PRs with the orchestrator's
// GitHub token, and reviews from the PR page use that same token, so the PR
// page can only comment on them.
var ErrOwnPullRequest = errors.New("GitHub does not let a pull request's author approve it or request changes on it")

// PRPageSource is everything the PR routes call on GitHub.
type PRPageSource interface {
	PRSource
	GetPRDetail(ctx context.Context, repo GitRepo, number int) (*PRDetail, error)
	ListPRFiles(ctx context.Context, repo GitRepo, number int) ([]PRFile, error)
	GetPRDiff(ctx context.Context, repo GitRepo, number int) (string, error)
	ListPRThread(ctx context.Context, repo GitRepo, number int) ([]PRThreadItem, error)
	Merge(ctx context.Context, repo GitRepo, number int, method string) error
	CreateReview(ctx context.Context, repo GitRepo, number int, event, body string) error
}

// SetPRPage enables the PR routes. src gives the GitHub calls for one
// workstream, made as its owner (GitHubClient.PRPageSources). tracker may be
// nil (then merges still work but the pr row is not refreshed beyond the
// local update).
func (s *Server) SetPRPage(src func(ws *Workstream) PRPageSource, tracker *PRTracker) {
	s.prPage = src
	s.prTracker = tracker
}

// ---- routes ----

// prListItem is a pr row with the task it belongs to.
type prListItem struct {
	PRState
	TaskTitle  string `json:"task_title"`
	Workstream string `json:"workstream_title,omitempty"`
}

// humanOnly answers 403 and returns false for a request that comes from a
// sandbox (an agent). The routes also sit behind a session cookie, which
// sandboxes never hold; this is the second guard.
func (s *Server) humanOnly(w http.ResponseWriter, r *http.Request) bool {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		sb, err := s.store.IdentifyRequest(r)
		if err != nil {
			log.Printf("human-only route: sandbox lookup: %v", err)
			writeJSONError(w, "Internal error", http.StatusInternalServerError)
			return false
		}
		if sb != nil {
			writeJSONError(w, "agents cannot use this; it is for a person", http.StatusForbidden)
			return false
		}
	}
	return true
}

// handlePRInbox lists the caller's PRs that await review across workstreams.
func (s *Server) handlePRInbox(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.humanOnly(w, r) {
		return
	}
	wss, err := s.workstreams.store.ListWorkstreams(userFrom(r))
	if err != nil {
		log.Printf("pr inbox: %v", err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	out := []prListItem{}
	for _, ws := range wss {
		if ws.State == WorkstreamArchived {
			continue
		}
		rows, err := s.workstreams.store.ListPRStates(ws.ID)
		if err != nil {
			log.Printf("pr inbox %s: %v", ws.ID, err)
			writeJSONError(w, "Internal error", http.StatusInternalServerError)
			return
		}
		titles := s.taskTitles(ws.ID)
		for _, p := range rows {
			// Awaiting review: open (not draft), nobody has approved, or changes
			// were asked for and new commits may have answered them.
			if p.State == PROpen && p.ReviewState != "approved" {
				out = append(out, prListItem{PRState: *p, TaskTitle: titles[p.TaskID], Workstream: ws.Title})
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) taskTitles(wsID string) map[string]string {
	m := map[string]string{}
	tasks, _ := s.workstreams.store.ListTasks(wsID)
	for _, t := range tasks {
		m[t.ID] = t.Title
	}
	return m
}

// handleWorkstreamPRs serves /api/workstreams/{id}/prs[/{number}[/diff|merge|review]].
// parts is the split path: api workstreams {id} prs ...
func (s *Server) handleWorkstreamPRs(w http.ResponseWriter, r *http.Request, parts []string) {
	if !s.humanOnly(w, r) {
		return
	}
	ws, ok := s.loadWorkstream(w, r, parts[2])
	if !ok {
		return
	}
	store := s.workstreams.store
	if len(parts) == 4 {
		if r.Method != http.MethodGet {
			writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		rows, err := store.ListPRStates(ws.ID)
		if err != nil {
			log.Printf("list prs %s: %v", ws.ID, err)
			writeJSONError(w, "Internal error", http.StatusInternalServerError)
			return
		}
		titles := s.taskTitles(ws.ID)
		out := []prListItem{}
		for _, p := range rows {
			out = append(out, prListItem{PRState: *p, TaskTitle: titles[p.TaskID]})
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	number, err := strconv.Atoi(parts[4])
	if err != nil || number <= 0 || len(parts) > 6 {
		writeJSONError(w, "Pull request not found", http.StatusNotFound)
		return
	}
	row, err := store.GetPRState(ws.ID, number)
	if err != nil {
		log.Printf("get pr %s #%d: %v", ws.ID, number, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	if row == nil {
		writeJSONError(w, "Pull request not found", http.StatusNotFound)
		return
	}
	if s.prPage == nil {
		writeJSONError(w, "GitHub is not configured on the orchestrator", http.StatusServiceUnavailable)
		return
	}
	// Every call here acts as the workstream's owner, whoever clicked.
	gh := s.prPage(ws)
	if !gh.HasToken() {
		writeJSONError(w, "GitHub is not connected for this workstream's owner and there is no shared GitHub connection: connect GitHub on the Connectors page", http.StatusServiceUnavailable)
		return
	}
	repo, err := ParseGitRepo(ws.RepoURL)
	if err != nil {
		writeJSONError(w, "This workstream has no GitHub repository", http.StatusConflict)
		return
	}
	sub := ""
	if len(parts) == 6 {
		sub = parts[5]
	}
	ghFail := func(what string, err error) {
		log.Printf("pr page %s #%d %s: %v", ws.ID, number, what, err)
		writeJSONError(w, "GitHub request failed: "+what, http.StatusBadGateway)
	}
	switch {
	case sub == "" && r.Method == http.MethodGet:
		detail, err := gh.GetPRDetail(r.Context(), repo, number)
		if err != nil {
			ghFail("read pull request", err)
			return
		}
		thread, err := gh.ListPRThread(r.Context(), repo, number)
		if err != nil {
			ghFail("read conversation", err)
			return
		}
		files, err := gh.ListPRFiles(r.Context(), repo, number)
		if err != nil {
			ghFail("read files", err)
			return
		}
		checks := []CheckRun{}
		if row.HeadSHA != "" {
			if checks, err = gh.ListChecks(r.Context(), repo, row.HeadSHA); err != nil {
				ghFail("read checks", err)
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"pr": prListItem{PRState: *row, TaskTitle: s.taskTitles(ws.ID)[row.TaskID]}, "detail": detail,
			"conversation": thread, "files": files, "checks": checks,
		})
	case sub == "diff" && r.Method == http.MethodGet:
		diff, err := gh.GetPRDiff(r.Context(), repo, number)
		if err != nil {
			ghFail("read diff", err)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte(diff))
	case sub == "merge" && r.Method == http.MethodPost:
		var req struct {
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "merge", "squash", "rebase":
		default:
			writeJSONError(w, "method must be merge, squash or rebase", http.StatusBadRequest)
			return
		}
		if row.State != PROpen {
			writeJSONError(w, "Only an open, non-draft pull request can be merged (state: "+row.State+")", http.StatusConflict)
			return
		}
		// The click is the approval at every autonomy level; a human session
		// is the only way in, so low autonomy is honored by construction.
		if err := gh.Merge(r.Context(), repo, number, req.Method); err != nil {
			ghFail("merge", err)
			return
		}
		s.afterMerge(ws, row, req.Method)
		writeJSON(w, http.StatusOK, map[string]any{"merged": number, "method": req.Method})
	case sub == "review" && r.Method == http.MethodPost:
		var req struct {
			Event string `json:"event"`
			Body  string `json:"body"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		switch req.Event {
		case ReviewApprove:
		case ReviewRequestChanges, ReviewComment:
			if strings.TrimSpace(req.Body) == "" {
				writeJSONError(w, "body is required for this review event", http.StatusBadRequest)
				return
			}
		default:
			writeJSONError(w, "event must be APPROVE, REQUEST_CHANGES or COMMENT", http.StatusBadRequest)
			return
		}
		event, note := req.Event, ""
		err := gh.CreateReview(r.Context(), repo, number, req.Event, req.Body)
		if errors.Is(err, ErrOwnPullRequest) {
			switch req.Event {
			case ReviewRequestChanges:
				// Keep the feedback: post it as a comment, which the author may
				// leave, and say why it is not a "changes requested" review.
				if err = gh.CreateReview(r.Context(), repo, number, ReviewComment, req.Body); err == nil {
					event = ReviewComment
					note = "Posted as a comment: this pull request was opened with the same GitHub account the PR page reviews with, and GitHub does not let a pull request's author request changes on it."
				}
			case ReviewApprove:
				writeJSONError(w, "GitHub does not let a pull request's author approve it, and this one was opened with the same GitHub account the PR page reviews with. Merge it here (merging is the approval), or approve it on GitHub from another account.", http.StatusConflict)
				return
			}
		}
		if err != nil {
			ghFail("submit review", err)
			return
		}
		if s.prTracker != nil {
			if _, err := s.prTracker.Refresh(r.Context(), ws.ID, repo, number); err != nil {
				log.Printf("pr page %s #%d refresh after review: %v", ws.ID, number, err)
			}
		}
		out := map[string]any{"reviewed": number, "event": event}
		if note != "" {
			out["note"] = note
		}
		writeJSON(w, http.StatusOK, out)
	default:
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// afterMerge records the merge locally: the pr row becomes merged (which also
// tells the lead through a pr_event) and the owning task moves to done.
// GitHub already merged; failures here are logged, not returned, and the
// poller or webhook will converge the row.
func (s *Server) afterMerge(ws *Workstream, row *PRState, method string) {
	snap := *row
	snap.State = PRMerged
	snap.UpdatedAt = time.Now()
	if s.prTracker != nil {
		if _, err := s.prTracker.applyPRSnapshot(snap); err != nil {
			log.Printf("pr merge %s #%d: apply snapshot: %v", ws.ID, row.Number, err)
		}
	} else if err := s.workstreams.store.UpsertPRState(snap); err != nil {
		log.Printf("pr merge %s #%d: store: %v", ws.ID, row.Number, err)
	}
	if row.TaskID != "" {
		if err := s.workstreams.markTaskDone(ws.ID, row.TaskID); err != nil {
			log.Printf("pr merge %s #%d: task %s: %v", ws.ID, row.Number, row.TaskID, err)
		}
	}
	if _, err := s.workstreams.store.InsertActivity(Activity{WorkstreamID: ws.ID, Role: "human", Kind: ActivityStateChange,
		Name: "pr_merged", Summary: truncateActivity(fmt.Sprintf("PR #%d merged (%s) from the app", row.Number, method)), CreatedAt: time.Now()}); err != nil {
		log.Printf("pr merge %s #%d: activity: %v", ws.ID, row.Number, err)
	}
}

// markTaskDone moves a task to done through the status graph (todo goes via
// in_progress). A task already done or canceled is left alone.
func (w *WorkstreamManager) markTaskDone(wsID, taskID string) error {
	t, err := w.store.GetTask(wsID, taskID)
	if err != nil {
		return err
	}
	if t == nil {
		return ErrTaskNotFound
	}
	if t.Status == TaskDone || t.Status == TaskCanceled {
		return nil
	}
	if t.Status == TaskTodo {
		st := TaskInProgress
		if _, err := w.UpdateTask(wsID, taskID, TaskUpdate{Status: &st}); err != nil {
			return err
		}
	}
	st := TaskDone
	_, err = w.UpdateTask(wsID, taskID, TaskUpdate{Status: &st})
	return err
}
