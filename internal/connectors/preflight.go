package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Preflight is the check the New-workstream wizard (and POST
// /api/workstreams) runs before a workstream starts: does the user have,
// directly or through a shared connection, every server the factory needs,
// and can the GitHub connection they would use reach the repository?

// Need is one server a factory lists. (internal/factory has its own Need;
// this package imports neither internal nor internal/factory.)
type Need struct {
	Name     string
	Required bool
}

// Preflight sources beyond the resolver's yours | shared | no_auth.
const (
	SourceNone         Source = "none"           // in the catalog, but neither the user nor anyone shared it
	SourceNotInCatalog Source = "not_in_catalog" // no catalog entry has this name
)

// PreflightConnector is one listed server and what it resolves to for the user.
type PreflightConnector struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
	Source   Source `json:"source"`  // yours | shared | no_auth | none | not_in_catalog
	Account  string `json:"account"` // the connection's account, "" when unknown or not connected
}

// Missing reports whether the server can't be used.
func (c PreflightConnector) Missing() bool {
	return c.Source == SourceNone || c.Source == SourceNotInCatalog
}

// RepoCheck is whether the GitHub connection the workstream would use can
// see its repository.
type RepoCheck struct {
	Repo        string `json:"repo"`         // owner/name
	CheckedWith Source `json:"checked_with"` // yours | shared | none
	Account     string `json:"account"`      // the account checked with ("@login"), "" when unknown
	OK          bool   `json:"ok"`
	Error       string `json:"error"` // why not, naming whose token was used
}

// PreflightResult answers POST /api/workstreams/preflight, and is the body of
// a 409 from POST /api/workstreams.
type PreflightResult struct {
	Connectors []PreflightConnector `json:"connectors"`
	Repo       *RepoCheck           `json:"repo"` // nil: no repository, or not a GitHub one
	CanStart   bool                 `json:"can_start"`
}

// Problem is a one-line reason the workstream can't start ("" when it can).
func (r PreflightResult) Problem() string {
	var parts []string
	for _, c := range r.Connectors {
		if !c.Required || !c.Missing() {
			continue
		}
		if c.Source == SourceNotInCatalog {
			parts = append(parts, c.Name+" is not in the connectors catalog: an admin can add it on the Connectors page")
		} else {
			parts = append(parts, c.Name+" is not connected: connect it on the Connectors page")
		}
	}
	if r.Repo != nil && !r.Repo.OK {
		parts = append(parts, r.Repo.Error)
	}
	return strings.Join(parts, "; ")
}

// Preflighter runs the check. Resolver is required; the rest have defaults.
type Preflighter struct {
	Resolver Resolver
	// GitHubAPI is the REST base (GITHUB_API_URL); https://api.github.com when empty.
	GitHubAPI string
	// GitHost is the host of repository URLs the git proxy serves
	// (GITHUB_BASE_URL's host); github.com when empty. A repository URL on
	// another host is not checked.
	GitHost string
	Client  *http.Client
}

// repoCheckTimeout bounds the repository check.
const repoCheckTimeout = 10 * time.Second

// NewPreflighter returns a Preflighter that checks repositories against the
// GitHub REST API at gitHubAPI, for repository URLs on gitBaseURL's host.
func NewPreflighter(r Resolver, gitHubAPI, gitBaseURL string, client *http.Client) *Preflighter {
	host := ""
	if u, err := url.Parse(strings.TrimSpace(gitBaseURL)); err == nil {
		host = u.Hostname()
	}
	return &Preflighter{Resolver: r, GitHubAPI: gitHubAPI, GitHost: host, Client: client}
}

// Preflight resolves each need for userID (no allowed list: this is the
// factory's own list) and, when repoURL is a GitHub repository, checks that
// the user's GitHub connection (else the shared one) can see it. A required
// server that is missing, or a repository that can't be reached, means the
// workstream can't start; a missing optional server is only reported.
// The error is for a failure to read the catalog, not for a missing server.
func (p *Preflighter) Preflight(ctx context.Context, userID string, needs []Need, repoURL string) (PreflightResult, error) {
	out := PreflightResult{Connectors: []PreflightConnector{}, CanStart: true}
	caller := Caller{UserID: userID}
	for _, n := range needs {
		row := PreflightConnector{Name: n.Name, Required: n.Required}
		res, err := p.Resolver.Resolve(ctx, caller, n.Name)
		switch {
		case err == nil:
			row.Source, row.Account = res.Source, res.Account
		case errors.Is(err, ErrUnknownServer):
			row.Source = SourceNotInCatalog
		case errors.Is(err, ErrNotConnected):
			row.Source = SourceNone
		default:
			return out, err
		}
		if row.Required && row.Missing() {
			out.CanStart = false
		}
		out.Connectors = append(out.Connectors, row)
	}
	repo, err := p.checkRepo(ctx, caller, repoURL)
	if err != nil {
		return out, err
	}
	out.Repo = repo
	if repo != nil && !repo.OK {
		out.CanStart = false
	}
	return out, nil
}

// checkRepo checks repoURL with caller's GitHub connection. nil when there
// is no repository or it is not on the git host.
func (p *Preflighter) checkRepo(ctx context.Context, caller Caller, repoURL string) (*RepoCheck, error) {
	owner, name, onHost, perr := ParseGitHubRepo(repoURL, p.GitHost)
	if !onHost {
		return nil, nil
	}
	rc := &RepoCheck{CheckedWith: SourceNone}
	if perr != nil {
		rc.Repo = strings.TrimSpace(repoURL)
		rc.Error = perr.Error()
		return rc, nil
	}
	rc.Repo = owner + "/" + name
	res, err := p.Resolver.Resolve(ctx, caller, GitHub)
	switch {
	case errors.Is(err, ErrUnknownServer), errors.Is(err, ErrNotConnected):
		rc.Error = fmt.Sprintf("No GitHub connection to reach %s with: connect GitHub on the Connectors page", rc.Repo)
		return rc, nil
	case err != nil:
		return nil, err
	}
	if res.Token == "" { // a GitHub entry edited to need no sign-in: nothing to push with
		rc.Error = fmt.Sprintf("No GitHub token to reach %s with: connect GitHub on the Connectors page", rc.Repo)
		return rc, nil
	}
	rc.CheckedWith, rc.Account = res.Source, res.Account
	rc.OK, rc.Error = p.getRepo(ctx, owner, name, res)
	return rc, nil
}

// whose names the connection a check used: "your GitHub connection (@x)".
func whose(res *Resolved) string {
	s := "your GitHub connection"
	if res.Source == SourceShared {
		s = "the shared GitHub connection"
	}
	if res.Account != "" {
		s += " (" + res.Account + ")"
	}
	return s
}

// getRepo asks GitHub for the repository with the resolved token.
func (p *Preflighter) getRepo(ctx context.Context, owner, name string, res *Resolved) (bool, string) {
	ctx, cancel := context.WithTimeout(ctx, repoCheckTimeout)
	defer cancel()
	base := strings.TrimRight(p.GitHubAPI, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: repoCheckTimeout}
	}
	repo := owner + "/" + name
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(name), nil)
	if err != nil {
		return false, fmt.Sprintf("Could not check %s: %v", repo, err)
	}
	req.Header.Set("Authorization", "Bearer "+res.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Sprintf("Could not check %s: GitHub did not answer (%v)", repo, scrub(err.Error(), res.Token))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode == http.StatusOK:
		var r struct {
			FullName string `json:"full_name"`
		}
		if json.Unmarshal(body, &r) != nil {
			return false, fmt.Sprintf("Could not check %s: GitHub's answer was not a repository", repo)
		}
		return true, ""
	case resp.StatusCode == http.StatusUnauthorized:
		return false, fmt.Sprintf("GitHub refused %s while checking %s (%s): replace the token on the Connectors page",
			whose(res), repo, scrub(statusDetail(resp.StatusCode, body), res.Token))
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden:
		return false, fmt.Sprintf("Repo %s is not reachable as %s: GitHub answered %s. Check the URL, or give the token access to the repository",
			repo, whose(res), scrub(statusDetail(resp.StatusCode, body), res.Token))
	default:
		return false, fmt.Sprintf("Could not check %s as %s: GitHub answered %s",
			repo, whose(res), scrub(statusDetail(resp.StatusCode, body), res.Token))
	}
}

func scrub(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, "[token]")
}

// ParseGitHubRepo reads owner and name from a repository URL:
// https://host/o/r(.git), git@host:o/r(.git), ssh://git@host/o/r or a bare
// o/r. onHost is false when the URL names a host other than gitHost
// (github.com when empty; "www." is ignored) or is empty: such a URL is not
// checked. err is set when the URL is on the host but is not owner/repo.
func ParseGitHubRepo(repoURL, gitHost string) (owner, name string, onHost bool, err error) {
	s := strings.TrimSpace(repoURL)
	if s == "" {
		return "", "", false, nil
	}
	if gitHost == "" {
		gitHost = "github.com"
	}
	var host, path string
	switch {
	case strings.Contains(s, "://"):
		u, perr := url.Parse(s)
		if perr != nil {
			return "", "", true, fmt.Errorf("%q is not a repository URL (https://%s/owner/repo)", s, gitHost)
		}
		host, path = u.Hostname(), u.Path
	case strings.Contains(s, ":"): // scp-like git@host:o/r.git
		i := strings.Index(s, ":")
		host, path = s[:i], s[i+1:]
		if at := strings.LastIndex(host, "@"); at >= 0 {
			host = host[at+1:]
		}
	default:
		path = s
	}
	norm := func(h string) string { return strings.TrimPrefix(strings.ToLower(h), "www.") }
	if host != "" && norm(host) != norm(gitHost) {
		return "", "", false, nil
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	parts := strings.Split(path, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", true, fmt.Errorf("%q is not a repository URL (https://%s/owner/repo)", s, gitHost)
	}
	return parts[0], parts[1], true, nil
}
