package internal

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// GitHubCredential is the credential-store service name of the one GitHub
// token the orchestrator uses for the git proxy and open_pr. The token is
// only ever added to requests the orchestrator makes; a sandbox never sees it.
const GitHubCredential = "github"

// maxPushCommandBytes bounds the command section of a push that the proxy
// buffers to read ref names (the pack itself is streamed, never buffered).
const maxPushCommandBytes = 1 << 20

// GitRepo is the owner and name of a GitHub repository.
type GitRepo struct{ Owner, Name string }

func (r GitRepo) String() string { return r.Owner + "/" + r.Name }

// ParseGitRepo extracts owner and repository name from a repo URL such as
// https://github.com/o/r(.git) or git@github.com:o/r.git. Only the path is
// used: the host the token is sent to is configuration, never the user's URL.
func ParseGitRepo(repoURL string) (GitRepo, error) {
	s := strings.TrimSpace(repoURL)
	var path string
	switch {
	case strings.Contains(s, "://"):
		u, err := url.Parse(s)
		if err != nil {
			return GitRepo{}, fmt.Errorf("invalid repo url %q", repoURL)
		}
		path = u.Path
	case strings.Contains(s, ":"): // scp-like git@host:o/r.git
		path = s[strings.Index(s, ":")+1:]
	default:
		path = s
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	parts := strings.Split(path, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return GitRepo{}, fmt.Errorf("repo url %q is not owner/repo", repoURL)
	}
	return GitRepo{Owner: parts[0], Name: parts[1]}, nil
}

// ErrNoRepo is returned by git-backed tools of a workstream without a repository.
var ErrNoRepo = errors.New("this workstream has no repository, so git and open_pr are unavailable; write results to the shared folder instead")

// BranchPrefix is the only place a workstream's sandboxes may push.
func BranchPrefix(wsID string) string { return "refs/heads/ws-" + wsID + "/" }

// TaskBranch is the branch a worker pushes for a task.
func TaskBranch(wsID, taskID string) string { return "ws-" + wsID + "/" + taskID }

// GitProxy serves /git-proxy/<workstream>/<owner>/<repo>/... to sandboxes. It
// identifies the sandbox by source IP, allows only the sandbox's own
// workstream and that workstream's repo, rejects pushes to any ref outside
// refs/heads/ws-<id>/, and forwards the rest to GitHub with the token added.
type GitProxy struct {
	store    *Store
	creds    CredentialStore
	upstream string // base URL of the git host, e.g. https://github.com
	client   *http.Client
}

func NewGitProxy(store *Store, creds CredentialStore, upstreamBase string) *GitProxy {
	if upstreamBase == "" {
		upstreamBase = "https://github.com"
	}
	return &GitProxy{
		store: store, creds: creds, upstream: strings.TrimRight(upstreamBase, "/"),
		client: &http.Client{
			Timeout: 30 * time.Minute,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				return nil
			},
		},
	}
}

func (p *GitProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	// git-proxy <ws> <owner> <repo> <suffix...>
	if len(parts) < 5 || parts[0] != "git-proxy" {
		http.NotFound(w, r)
		return
	}
	wsID, owner, name := parts[1], parts[2], strings.TrimSuffix(parts[3], ".git")
	suffix := strings.Join(parts[4:], "/")

	var service string
	switch {
	case suffix == "info/refs" && r.Method == http.MethodGet:
		service = r.URL.Query().Get("service")
		if service != "git-upload-pack" && service != "git-receive-pack" {
			http.Error(w, "unsupported git service", http.StatusForbidden)
			return
		}
	case suffix == "git-upload-pack" && r.Method == http.MethodPost:
		service = "git-upload-pack"
	case suffix == "git-receive-pack" && r.Method == http.MethodPost:
		service = "git-receive-pack"
	default:
		http.NotFound(w, r)
		return
	}

	sb, status, msg := p.store.proxySandbox(r)
	if sb == nil {
		http.Error(w, msg, status)
		return
	}
	_, sbWS, _, _ := p.store.ExecutionWorkstreamRole(sb.ID)
	if sbWS == "" || sbWS != wsID {
		http.Error(w, "sandbox does not belong to this workstream", http.StatusForbidden)
		return
	}
	ws, err := p.store.GetWorkstream(wsID)
	if err != nil || ws == nil {
		http.Error(w, "workstream not found", http.StatusNotFound)
		return
	}
	if strings.TrimSpace(ws.RepoURL) == "" {
		http.Error(w, ErrNoRepo.Error(), http.StatusConflict)
		return
	}
	want, err := ParseGitRepo(ws.RepoURL)
	if err != nil || !strings.EqualFold(want.Owner, owner) || !strings.EqualFold(want.Name, name) {
		http.Error(w, "repository is not this workstream's repository", http.StatusForbidden)
		return
	}

	token, err := githubToken(p.creds)
	if err != nil {
		log.Printf("git proxy: %v", err)
		// 503, not 502: nothing upstream failed, the orchestrator is not set
		// up for git. Say so, for whoever reads the proxy's reply.
		http.Error(w, "git proxy: no github credential is configured on the orchestrator (store one with POST /api/credentials)", http.StatusServiceUnavailable)
		return
	}

	body := r.Body
	contentLength := r.ContentLength
	if r.Method == http.MethodPost {
		if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
			zr, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, "invalid gzip body", http.StatusBadRequest)
				return
			}
			body, contentLength = zr, -1 // forwarded decompressed
		}
		if service == "git-receive-pack" {
			prefix, err := checkPushCommands(body, wsID)
			if err != nil {
				log.Printf("git proxy: push rejected for workstream %s: %v", wsID, err)
				http.Error(w, "push rejected: "+err.Error(), http.StatusForbidden)
				return
			}
			body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(prefix), body), body}
		}
	}

	target := p.upstream + "/" + want.Owner + "/" + want.Name + ".git/" + suffix
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	var out io.Reader
	if r.Method == http.MethodPost {
		out = body
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, out)
	if err != nil {
		http.Error(w, "bad upstream request", http.StatusBadGateway)
		return
	}
	if r.Method == http.MethodPost {
		req.ContentLength = contentLength
	}
	for _, h := range []string{"Content-Type", "Accept", "Git-Protocol", "User-Agent"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	req.SetBasicAuth("x-access-token", token)

	resp, err := p.client.Do(req)
	if err != nil {
		log.Printf("git proxy: upstream: %v", err)
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, h := range []string{"Content-Type", "Cache-Control", "Expires", "Pragma"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	fl, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if fl != nil {
				fl.Flush()
			}
		}
		if rerr != nil {
			return
		}
	}
}

func githubToken(creds CredentialStore) (string, error) {
	if creds == nil {
		return "", errors.New("credential store not configured")
	}
	c, err := creds.GetCredential(GitHubCredential)
	if err != nil {
		return "", fmt.Errorf("get %s credential: %w", GitHubCredential, err)
	}
	if c == nil || len(c.Token) == 0 {
		return "", fmt.Errorf("no %q credential stored", GitHubCredential)
	}
	return strings.TrimSpace(string(c.Token)), nil
}

// checkPushCommands reads the command section of a git-receive-pack request
// (pkt-lines up to the flush packet "0000"), requires every ref to be under
// refs/heads/ws-<wsID>/, and returns the bytes it consumed so the caller can
// forward them ahead of the rest of the stream. Nothing after the flush is read.
func checkPushCommands(r io.Reader, wsID string) ([]byte, error) {
	prefix := BranchPrefix(wsID)
	var consumed bytes.Buffer
	commands := 0
	for {
		var hdr [4]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return nil, fmt.Errorf("malformed push request: %w", err)
		}
		consumed.Write(hdr[:])
		n, err := strconv.ParseUint(string(hdr[:]), 16, 32)
		if err != nil {
			return nil, errors.New("malformed push request: bad packet length")
		}
		if n == 0 { // flush
			break
		}
		if n < 4 {
			return nil, errors.New("malformed push request: bad packet length")
		}
		if consumed.Len()+int(n) > maxPushCommandBytes {
			return nil, errors.New("push command section too large")
		}
		payload := make([]byte, n-4)
		if _, err := io.ReadFull(r, payload); err != nil {
			return nil, fmt.Errorf("malformed push request: %w", err)
		}
		consumed.Write(payload)

		line := string(payload)
		if i := strings.IndexByte(line, 0); i >= 0 { // first line carries \0capabilities
			line = line[:i]
		}
		line = strings.TrimRight(line, "\n")
		if strings.HasPrefix(line, "shallow ") {
			continue
		}
		if strings.HasPrefix(line, "push-cert") {
			return nil, errors.New("signed pushes are not supported")
		}
		f := strings.Fields(line)
		if len(f) != 3 {
			return nil, errors.New("malformed push command")
		}
		if !strings.HasPrefix(f[2], prefix) || len(f[2]) == len(prefix) || strings.Contains(f[2], "..") {
			return nil, fmt.Errorf("ref %s is not under %s", f[2], prefix)
		}
		commands++
	}
	if commands == 0 {
		return nil, errors.New("push has no ref updates")
	}
	return consumed.Bytes(), nil
}

// GitHubClient calls the GitHub REST API with the stored token. APIBase is
// configurable so tests (and GitHub Enterprise) can point it elsewhere.
type GitHubClient struct {
	creds   CredentialStore
	apiBase string
	client  *http.Client
}

func NewGitHubClient(creds CredentialStore, apiBase string) *GitHubClient {
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	return &GitHubClient{creds: creds, apiBase: strings.TrimRight(apiBase, "/"), client: &http.Client{Timeout: 30 * time.Second}}
}

// PROpener creates a pull request and returns its URL.
type PROpener interface {
	OpenPR(ctx context.Context, repo GitRepo, head, title, body string) (string, error)
}

func (g *GitHubClient) do(ctx context.Context, method, path string, in, out any) (int, error) {
	return g.doURL(ctx, method, g.apiBase+path, in, out)
}

func (g *GitHubClient) doURL(ctx context.Context, method, target string, in, out any) (int, error) {
	return g.doAccept(ctx, method, target, "application/vnd.github+json", in, out)
}

// doAccept is doURL with a chosen Accept header (the diff media type).
// When out is a *string the raw body is stored there instead of decoded.
func (g *GitHubClient) doAccept(ctx context.Context, method, target, accept string, in, out any) (int, error) {
	path := strings.TrimPrefix(target, g.apiBase)
	token, err := githubToken(g.creds)
	if err != nil {
		return 0, err
	}
	var rd io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", accept)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("github %s %s: %d %s", method, path, resp.StatusCode, truncate(string(raw), 300))
	}
	if rs, ok := out.(*string); ok {
		*rs = string(raw)
		return resp.StatusCode, nil
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, fmt.Errorf("github %s %s: bad response: %w", method, path, err)
		}
	}
	return resp.StatusCode, nil
}

// OpenPR opens a PR from head into the repository's default branch.
func (g *GitHubClient) OpenPR(ctx context.Context, repo GitRepo, head, title, body string) (string, error) {
	return g.OpenPRDraft(ctx, repo, head, title, body, false)
}

// DraftPROpener can open a PR as a draft (used by the max_open_prs queue).
type DraftPROpener interface {
	OpenPRDraft(ctx context.Context, repo GitRepo, head, title, body string, draft bool) (string, error)
}

// OpenPRDraft opens a PR, as a draft when draft is true.
func (g *GitHubClient) OpenPRDraft(ctx context.Context, repo GitRepo, head, title, body string, draft bool) (string, error) {
	var info struct {
		DefaultBranch string `json:"default_branch"`
	}
	base := "/repos/" + url.PathEscape(repo.Owner) + "/" + url.PathEscape(repo.Name)
	if _, err := g.do(ctx, http.MethodGet, base, nil, &info); err != nil {
		return "", err
	}
	if info.DefaultBranch == "" {
		info.DefaultBranch = "main"
	}
	var pr struct {
		HTMLURL string `json:"html_url"`
	}
	req := map[string]any{"title": title, "head": head, "base": info.DefaultBranch, "body": body}
	if draft {
		req["draft"] = true
	}
	_, err := g.do(ctx, http.MethodPost, base+"/pulls", req, &pr)
	if err != nil {
		return "", err
	}
	if pr.HTMLURL == "" {
		return "", errors.New("github returned no PR url")
	}
	return pr.HTMLURL, nil
}

// ---- PR state (REST + one GraphQL mutation) ----

// HasToken reports whether a GitHub token is stored. The PR poller stays off without one.
func (g *GitHubClient) HasToken() bool {
	_, err := githubToken(g.creds)
	return err == nil
}

func repoPath(repo GitRepo) string {
	return "/repos/" + url.PathEscape(repo.Owner) + "/" + url.PathEscape(repo.Name)
}

// PRInfo is the part of a pull request the state tracker uses.
type PRInfo struct {
	Number         int
	NodeID         string
	State          string // open | closed
	Merged         bool
	Draft          bool
	Mergeable      *bool // nil while GitHub is still computing it
	MergeableState string
	HeadSHA        string
}

// CheckRun is one check on a commit.
type CheckRun struct {
	Name       string `json:"name"`
	Status     string `json:"status"`     // queued | in_progress | completed
	Conclusion string `json:"conclusion"` // success | failure | ...
}

// PRReview is one submitted review.
type PRReview struct {
	ID       int64  `json:"id"`
	User     string `json:"-"`
	State    string `json:"state"` // APPROVED | CHANGES_REQUESTED | COMMENTED | DISMISSED
	CommitID string `json:"commit_id"`
	// AuthorAssociation is the reviewer's relation to the repository
	// (OWNER, MEMBER, COLLABORATOR, CONTRIBUTOR, NONE, ...).
	AuthorAssociation string `json:"author_association"`
}

// GetPR reads a pull request.
func (g *GitHubClient) GetPR(ctx context.Context, repo GitRepo, number int) (*PRInfo, error) {
	var raw struct {
		Number         int    `json:"number"`
		NodeID         string `json:"node_id"`
		State          string `json:"state"`
		Merged         bool   `json:"merged"`
		Draft          bool   `json:"draft"`
		Mergeable      *bool  `json:"mergeable"`
		MergeableState string `json:"mergeable_state"`
		Head           struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if _, err := g.do(ctx, http.MethodGet, repoPath(repo)+"/pulls/"+strconv.Itoa(number), nil, &raw); err != nil {
		return nil, err
	}
	return &PRInfo{Number: raw.Number, NodeID: raw.NodeID, State: raw.State, Merged: raw.Merged, Draft: raw.Draft,
		Mergeable: raw.Mergeable, MergeableState: raw.MergeableState, HeadSHA: raw.Head.SHA}, nil
}

// maxCheckPages bounds how many pages of checks or statuses are read.
const maxCheckPages = 10

// ListChecks returns the check runs of a commit plus its legacy commit
// statuses (mapped to check runs), reading up to maxCheckPages pages of 100.
func (g *GitHubClient) ListChecks(ctx context.Context, repo GitRepo, sha string) ([]CheckRun, error) {
	base := repoPath(repo) + "/commits/" + url.PathEscape(sha)
	var runs []CheckRun
	for page := 1; page <= maxCheckPages; page++ {
		var out struct {
			CheckRuns []CheckRun `json:"check_runs"`
		}
		if _, err := g.do(ctx, http.MethodGet, fmt.Sprintf("%s/check-runs?per_page=100&page=%d", base, page), nil, &out); err != nil {
			return nil, err
		}
		runs = append(runs, out.CheckRuns...)
		if len(out.CheckRuns) < 100 {
			break
		}
	}
	// Legacy statuses (older CI integrations) also gate a merge. Best effort:
	// an API without the combined-status route just contributes nothing.
	for page := 1; page <= maxCheckPages; page++ {
		var out struct {
			Statuses []struct {
				Context string `json:"context"`
				State   string `json:"state"` // success | pending | failure | error
			} `json:"statuses"`
		}
		if _, err := g.do(ctx, http.MethodGet, fmt.Sprintf("%s/status?per_page=100&page=%d", base, page), nil, &out); err != nil {
			break
		}
		for _, st := range out.Statuses {
			c := CheckRun{Name: st.Context, Status: "completed", Conclusion: st.State}
			switch st.State {
			case "success":
			case "pending":
				c.Status, c.Conclusion = "in_progress", ""
			default:
				c.Conclusion = "failure"
			}
			runs = append(runs, c)
		}
		if len(out.Statuses) < 100 {
			break
		}
	}
	return runs, nil
}

// ListReviews returns the reviews of a pull request, oldest first (first 100).
func (g *GitHubClient) ListReviews(ctx context.Context, repo GitRepo, number int) ([]PRReview, error) {
	var raw []struct {
		PRReview
		User struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if _, err := g.do(ctx, http.MethodGet, repoPath(repo)+"/pulls/"+strconv.Itoa(number)+"/reviews?per_page=100", nil, &raw); err != nil {
		return nil, err
	}
	out := make([]PRReview, 0, len(raw))
	for _, r := range raw {
		r.PRReview.User = r.User.Login
		out = append(out, r.PRReview)
	}
	return out, nil
}

// Merge merges a pull request with method merge, squash or rebase.
func (g *GitHubClient) Merge(ctx context.Context, repo GitRepo, number int, method string) error {
	switch method {
	case "merge", "squash", "rebase":
	default:
		return fmt.Errorf("invalid merge method %q", method)
	}
	_, err := g.do(ctx, http.MethodPut, repoPath(repo)+"/pulls/"+strconv.Itoa(number)+"/merge",
		map[string]string{"merge_method": method}, nil)
	return err
}

// UpdateBranch merges the base branch into the pull request's branch.
func (g *GitHubClient) UpdateBranch(ctx context.Context, repo GitRepo, number int) error {
	_, err := g.do(ctx, http.MethodPut, repoPath(repo)+"/pulls/"+strconv.Itoa(number)+"/update-branch", map[string]string{}, nil)
	return err
}

// ReadyForReview takes a draft pull request out of draft (GraphQL only).
func (g *GitHubClient) ReadyForReview(ctx context.Context, nodeID string) error {
	endpoint := g.apiBase + "/graphql"
	if strings.HasSuffix(g.apiBase, "/api/v3") { // GitHub Enterprise
		endpoint = strings.TrimSuffix(g.apiBase, "/v3") + "/graphql"
	}
	var out struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	in := map[string]any{
		"query":     `mutation($id: ID!) { markPullRequestReadyForReview(input: {pullRequestId: $id}) { pullRequest { id } } }`,
		"variables": map[string]string{"id": nodeID},
	}
	if _, err := g.doURL(ctx, http.MethodPost, endpoint, in, &out); err != nil {
		return err
	}
	if len(out.Errors) > 0 {
		return fmt.Errorf("github graphql: %s", truncate(out.Errors[0].Message, 300))
	}
	return nil
}
