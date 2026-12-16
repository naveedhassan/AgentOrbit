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
	token, err := githubToken(g.creds)
	if err != nil {
		return 0, err
	}
	var rd io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.apiBase+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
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
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, fmt.Errorf("github %s %s: bad response: %w", method, path, err)
		}
	}
	return resp.StatusCode, nil
}

// OpenPR opens a PR from head into the repository's default branch.
func (g *GitHubClient) OpenPR(ctx context.Context, repo GitRepo, head, title, body string) (string, error) {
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
	_, err := g.do(ctx, http.MethodPost, base+"/pulls",
		map[string]string{"title": title, "head": head, "base": info.DefaultBranch, "body": body}, &pr)
	if err != nil {
		return "", err
	}
	if pr.HTMLURL == "" {
		return "", errors.New("github returned no PR url")
	}
	return pr.HTMLURL, nil
}
