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

	"agentorbit/internal/connectors"
)

// GitHubCredential is the connectors catalog name of the GitHub server. The
// git proxy and every GitHubClient call resolve it for the workstream owner:
// their own connection, else the shared one. The token is only ever added to
// requests the orchestrator makes; a sandbox never sees it.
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
// refs/heads/ws-<id>/, and forwards the rest to GitHub with the sandbox
// owner's GitHub token (their connection, else the shared one) added.
type GitProxy struct {
	store    *Store
	resolver connectors.Resolver
	failer   connectionFailer // nil when the resolver can't record failures
	upstream string           // base URL of the git host, e.g. https://github.com
	client   *http.Client
	// sharedRepo limits the shared GitHub connection; nil allows every repo.
	sharedRepo SharedRepoPolicy
}

// SetSharedRepoPolicy limits which repositories a workstream may push to
// with the shared GitHub connection.
func (p *GitProxy) SetSharedRepoPolicy(f SharedRepoPolicy) { p.sharedRepo = f }

func NewGitProxy(store *Store, resolver connectors.Resolver, upstreamBase string) *GitProxy {
	if upstreamBase == "" {
		upstreamBase = "https://github.com"
	}
	return &GitProxy{
		store: store, resolver: resolver, failer: failerOf(resolver), upstream: strings.TrimRight(upstreamBase, "/"),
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

	// Git access is governed by the workstream's repo and branch rules above,
	// not by the sandbox's MCP server list, so the caller has no allowed list.
	gh, err := resolveGitHub(r.Context(), p.resolver, connectors.Caller{UserID: sb.UserID})
	if err != nil {
		log.Printf("git proxy: workstream %s: %v", wsID, err)
		if !isNotConnected(err) {
			http.Error(w, "git proxy: could not read the github connection", http.StatusInternalServerError)
			return
		}
		// 503, not 502: nothing upstream failed, there is no GitHub token to
		// push with. Say so, and how to fix it, for whoever reads the reply.
		http.Error(w, "git proxy: no GitHub token for this workstream: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	if gh.source == connectors.SourceShared && p.sharedRepo != nil && !p.sharedRepo(sb.UserID, want) {
		http.Error(w, "git proxy: "+sharedRepoRefused(want).Error(), http.StatusForbidden)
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
	req.SetBasicAuth("x-access-token", gh.token)

	resp, err := p.client.Do(req)
	if err != nil {
		log.Printf("git proxy: upstream: %v", err)
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		// GitHub refused the token: show the connection as failing on the
		// Connectors page, even when only pushes break.
		markGitHubFailing(r.Context(), p.failer, gh, "git "+service)
	}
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

// resolveGitHubToken returns the GitHub token caller uses: their own
// connection, else the shared one. A failure that a connection would fix
// satisfies isNotConnected and its message names the Connectors page.
func resolveGitHubToken(ctx context.Context, r connectors.Resolver, c connectors.Caller) (string, error) {
	gh, err := resolveGitHub(ctx, r, c)
	return gh.token, err
}

// gitHubConn is the GitHub token a call uses and the connection it came
// from.
type gitHubConn struct {
	token        string
	connectionID string
	source       connectors.Source
}

// resolveGitHub is resolveGitHubToken plus the connection the token came
// from, so a refused token can be recorded on it.
func resolveGitHub(ctx context.Context, r connectors.Resolver, c connectors.Caller) (gitHubConn, error) {
	if r == nil {
		return gitHubConn{}, &connectors.Error{Kind: connectors.ErrNotConnected, Server: GitHubCredential,
			Msg: "GitHub is not configured on the orchestrator (CREDENTIAL_MASTER_KEY is unset)"}
	}
	res, err := r.Resolve(ctx, c, GitHubCredential)
	if err != nil {
		return gitHubConn{}, err
	}
	tok := strings.TrimSpace(res.Token)
	if tok == "" {
		return gitHubConn{}, &connectors.Error{Kind: connectors.ErrNotConnected, Server: GitHubCredential,
			Msg: GitHubCredential + " has no token for this run: connect it on the Connectors page"}
	}
	return gitHubConn{token: tok, connectionID: res.ConnectionID, source: res.Source}, nil
}

// connectionFailer records that an upstream refused a connection's token
// (connectors.Store).
type connectionFailer interface {
	MarkFailing(ctx context.Context, id, reason string) error
}

// failerOf returns r as a connectionFailer when it can record failures.
func failerOf(r connectors.Resolver) connectionFailer {
	if f, ok := r.(connectionFailer); ok {
		return f
	}
	return nil
}

// markGitHubFailing marks the personal or shared GitHub connection gh came
// from as failing after GitHub answered 401 to what (a REST call or a git
// service). The row on the Connectors page then shows failing even when
// only pushes and PR calls break, not MCP tools.
func markGitHubFailing(ctx context.Context, f connectionFailer, gh gitHubConn, what string) {
	if f == nil || gh.connectionID == "" {
		return
	}
	reason := fmt.Sprintf("GitHub refused the token (401 Unauthorized) on %s", what)
	// The request may be ending; the record must still be written.
	if err := f.MarkFailing(context.WithoutCancel(ctx), gh.connectionID, reason); err != nil {
		log.Printf("github: mark %s connection failing: %v", gh.source, err)
	}
}

// isNotConnected reports whether err means there is no GitHub token to use
// (as opposed to a failure reading one).
func isNotConnected(err error) bool {
	return errors.Is(err, connectors.ErrNotConnected) || errors.Is(err, connectors.ErrUnknownServer)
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

// GitHubClient calls the GitHub REST API. It holds no token: For binds it to
// a caller, and each call resolves that caller's GitHub connection. APIBase
// is configurable so tests (and GitHub Enterprise) can point it elsewhere.
type GitHubClient struct {
	resolver connectors.Resolver
	failer   connectionFailer // nil when the resolver can't record failures
	apiBase  string
	client   *http.Client
	// sharedRepo limits the shared GitHub connection; nil allows every repo.
	sharedRepo SharedRepoPolicy
}

// SetSharedRepoPolicy limits which repositories workstream GitHub calls may
// reach with the shared GitHub connection.
func (g *GitHubClient) SetSharedRepoPolicy(f SharedRepoPolicy) { g.sharedRepo = f }

func NewGitHubClient(resolver connectors.Resolver, apiBase string) *GitHubClient {
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	return &GitHubClient{resolver: resolver, failer: failerOf(resolver), apiBase: strings.TrimRight(apiBase, "/"), client: &http.Client{Timeout: 30 * time.Second}}
}

// For returns the client acting as c.
func (g *GitHubClient) For(c connectors.Caller) *GitHubAs { return &GitHubAs{g: g, caller: c} }

// ForWorkstream returns the client acting as the workstream's owner. Every
// workstream GitHub action uses the owner's token, whoever triggered it.
func (g *GitHubClient) ForWorkstream(ws *Workstream) *GitHubAs { return g.For(callerForWorkstream(ws)) }

// PRSources, PRPageSources and PROpeners are the per-workstream factories
// the PR tracker, the PR page and open_pr hold.
func (g *GitHubClient) PRSources() func(*Workstream) PRSource {
	return func(ws *Workstream) PRSource { return g.ForWorkstream(ws) }
}

func (g *GitHubClient) PRPageSources() func(*Workstream) PRPageSource {
	return func(ws *Workstream) PRPageSource { return g.ForWorkstream(ws) }
}

func (g *GitHubClient) PROpeners() func(*Workstream) PROpener {
	return func(ws *Workstream) PROpener { return g.ForWorkstream(ws) }
}

// GitHubAs is a GitHubClient bound to one caller. It implements PRSource,
// PRActor, PRPageSource, PROpener and DraftPROpener.
type GitHubAs struct {
	g      *GitHubClient
	caller connectors.Caller
}

// PROpener creates a pull request and returns its URL.
type PROpener interface {
	OpenPR(ctx context.Context, repo GitRepo, head, title, body string) (string, error)
}

func (a *GitHubAs) do(ctx context.Context, method, path string, in, out any) (int, error) {
	return a.doURL(ctx, method, a.g.apiBase+path, in, out)
}

func (a *GitHubAs) doURL(ctx context.Context, method, target string, in, out any) (int, error) {
	return a.doAccept(ctx, method, target, "application/vnd.github+json", in, out)
}

// doAccept is doURL with a chosen Accept header (the diff media type).
// When out is a *string the raw body is stored there instead of decoded.
func (a *GitHubAs) doAccept(ctx context.Context, method, target, accept string, in, out any) (int, error) {
	g := a.g
	path := strings.TrimPrefix(target, g.apiBase)
	gh, err := resolveGitHub(ctx, g.resolver, a.caller)
	if err != nil {
		return 0, err
	}
	if gh.source == connectors.SourceShared && g.sharedRepo != nil {
		if repo, ok := repoFromAPIPath(path); ok && !g.sharedRepo(a.caller.UserID, repo) {
			return http.StatusForbidden, sharedRepoRefused(repo)
		}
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
	req.Header.Set("Authorization", "Bearer "+gh.token)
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
	if resp.StatusCode == http.StatusUnauthorized {
		route, _, _ := strings.Cut(path, "?")
		markGitHubFailing(ctx, g.failer, gh, method+" "+route)
	}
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
func (a *GitHubAs) OpenPR(ctx context.Context, repo GitRepo, head, title, body string) (string, error) {
	return a.OpenPRDraft(ctx, repo, head, title, body, false)
}

// DraftPROpener can open a PR as a draft (used by the max_open_prs queue).
type DraftPROpener interface {
	OpenPRDraft(ctx context.Context, repo GitRepo, head, title, body string, draft bool) (string, error)
}

// OpenPRDraft opens a PR, as a draft when draft is true.
func (a *GitHubAs) OpenPRDraft(ctx context.Context, repo GitRepo, head, title, body string, draft bool) (string, error) {
	var info struct {
		DefaultBranch string `json:"default_branch"`
	}
	base := "/repos/" + url.PathEscape(repo.Owner) + "/" + url.PathEscape(repo.Name)
	if _, err := a.do(ctx, http.MethodGet, base, nil, &info); err != nil {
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
	_, err := a.do(ctx, http.MethodPost, base+"/pulls", req, &pr)
	if err != nil {
		return "", err
	}
	if pr.HTMLURL == "" {
		return "", errors.New("github returned no PR url")
	}
	return pr.HTMLURL, nil
}

// ---- PR state (REST + one GraphQL mutation) ----

// HasToken reports whether the caller has a GitHub token: their own
// connection or the shared one. The PR poller skips workstreams without one.
func (a *GitHubAs) HasToken() bool {
	_, err := resolveGitHubToken(context.Background(), a.g.resolver, a.caller)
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
func (a *GitHubAs) GetPR(ctx context.Context, repo GitRepo, number int) (*PRInfo, error) {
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
	if _, err := a.do(ctx, http.MethodGet, repoPath(repo)+"/pulls/"+strconv.Itoa(number), nil, &raw); err != nil {
		return nil, err
	}
	return &PRInfo{Number: raw.Number, NodeID: raw.NodeID, State: raw.State, Merged: raw.Merged, Draft: raw.Draft,
		Mergeable: raw.Mergeable, MergeableState: raw.MergeableState, HeadSHA: raw.Head.SHA}, nil
}

// maxCheckPages bounds how many pages of checks or statuses are read.
const maxCheckPages = 10

// ListChecks returns the check runs of a commit plus its legacy commit
// statuses (mapped to check runs), reading up to maxCheckPages pages of 100.
func (a *GitHubAs) ListChecks(ctx context.Context, repo GitRepo, sha string) ([]CheckRun, error) {
	base := repoPath(repo) + "/commits/" + url.PathEscape(sha)
	var runs []CheckRun
	for page := 1; page <= maxCheckPages; page++ {
		var out struct {
			CheckRuns []CheckRun `json:"check_runs"`
		}
		if _, err := a.do(ctx, http.MethodGet, fmt.Sprintf("%s/check-runs?per_page=100&page=%d", base, page), nil, &out); err != nil {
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
		if _, err := a.do(ctx, http.MethodGet, fmt.Sprintf("%s/status?per_page=100&page=%d", base, page), nil, &out); err != nil {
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
func (a *GitHubAs) ListReviews(ctx context.Context, repo GitRepo, number int) ([]PRReview, error) {
	var raw []struct {
		PRReview
		User struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if _, err := a.do(ctx, http.MethodGet, repoPath(repo)+"/pulls/"+strconv.Itoa(number)+"/reviews?per_page=100", nil, &raw); err != nil {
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
func (a *GitHubAs) Merge(ctx context.Context, repo GitRepo, number int, method string) error {
	switch method {
	case "merge", "squash", "rebase":
	default:
		return fmt.Errorf("invalid merge method %q", method)
	}
	_, err := a.do(ctx, http.MethodPut, repoPath(repo)+"/pulls/"+strconv.Itoa(number)+"/merge",
		map[string]string{"merge_method": method}, nil)
	return err
}

// UpdateBranch merges the base branch into the pull request's branch.
func (a *GitHubAs) UpdateBranch(ctx context.Context, repo GitRepo, number int) error {
	_, err := a.do(ctx, http.MethodPut, repoPath(repo)+"/pulls/"+strconv.Itoa(number)+"/update-branch", map[string]string{}, nil)
	return err
}

// ReadyForReview takes a draft pull request out of draft (GraphQL only).
func (a *GitHubAs) ReadyForReview(ctx context.Context, nodeID string) error {
	endpoint := a.g.apiBase + "/graphql"
	if strings.HasSuffix(a.g.apiBase, "/api/v3") { // GitHub Enterprise
		endpoint = strings.TrimSuffix(a.g.apiBase, "/v3") + "/graphql"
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
	if _, err := a.doURL(ctx, http.MethodPost, endpoint, in, &out); err != nil {
		return err
	}
	if len(out.Errors) > 0 {
		return fmt.Errorf("github graphql: %s", truncate(out.Errors[0].Message, 300))
	}
	return nil
}
