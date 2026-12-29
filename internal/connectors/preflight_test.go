package connectors

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// preflightEnv is a catalog with github (token), sentry (token) and docs
// (no sign-in), users alice and bob, and a fake GitHub REST API that knows
// o/r for every token and o/private only for alice's.
type preflightEnv struct {
	s    *Store
	p    *Preflighter
	seen []string // Authorization headers GitHub received
}

func newPreflightEnv(t *testing.T) *preflightEnv {
	t.Helper()
	s, db := newTestStore(t)
	e := &preflightEnv{s: s}
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		e.seen = append(e.seen, auth)
		switch {
		case auth == "Bearer revoked":
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"message":"Bad credentials"}`)
		case r.URL.Path == "/repos/o/r", r.URL.Path == "/repos/o/private" && auth == "Bearer alice-tok":
			io.WriteString(w, `{"full_name":"`+strings.TrimPrefix(r.URL.Path, "/repos/")+`"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"Not Found"}`)
		}
	}))
	t.Cleanup(gh.Close)
	addServer(t, s, GitHub, AuthBearer)
	addServer(t, s, "sentry", AuthBearer)
	addServer(t, s, "docs", AuthNone)
	addUser(t, db, "alice")
	addUser(t, db, "bob")
	e.p = NewPreflighter(s, gh.URL, "https://github.com", nil)
	return e
}

func (e *preflightEnv) connect(t *testing.T, server, user, token, account string) {
	t.Helper()
	if _, err := e.s.PutConnection(context.Background(), server, user, token, account); err != nil {
		t.Fatal(err)
	}
}

func (e *preflightEnv) run(t *testing.T, user string, needs []Need, repo string) PreflightResult {
	t.Helper()
	res, err := e.p.Preflight(context.Background(), user, needs, repo)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func sources(r PreflightResult) map[string]Source {
	m := map[string]Source{}
	for _, c := range r.Connectors {
		m[c.Name] = c.Source
	}
	return m
}

func TestPreflightRequiredMissingBlocks(t *testing.T) {
	e := newPreflightEnv(t)
	res := e.run(t, "bob", []Need{{Name: GitHub, Required: true}, {Name: "docs"}}, "")
	if res.CanStart {
		t.Fatalf("required github missing: can_start = true (%+v)", res)
	}
	if got := sources(res); got[GitHub] != SourceNone || got["docs"] != SourceNoAuth {
		t.Errorf("sources = %v", got)
	}
	if res.Repo != nil {
		t.Errorf("no repository: repo = %+v", res.Repo)
	}
	if p := res.Problem(); !strings.Contains(p, "github is not connected") || !strings.Contains(p, "Connectors page") {
		t.Errorf("problem = %q", p)
	}
}

func TestPreflightOptionalMissingWarnsOnly(t *testing.T) {
	e := newPreflightEnv(t)
	res := e.run(t, "bob", []Need{{Name: "sentry"}, {Name: "linear"}}, "")
	if !res.CanStart {
		t.Fatalf("only optional servers missing: can_start = false (%+v)", res)
	}
	if got := sources(res); got["sentry"] != SourceNone || got["linear"] != SourceNotInCatalog {
		t.Errorf("sources = %v", got)
	}
	if res.Problem() != "" {
		t.Errorf("problem = %q", res.Problem())
	}
}

func TestPreflightRequiredNotInCatalogBlocks(t *testing.T) {
	e := newPreflightEnv(t)
	res := e.run(t, "alice", []Need{{Name: "linear", Required: true}}, "")
	if res.CanStart || sources(res)["linear"] != SourceNotInCatalog {
		t.Fatalf("got %+v", res)
	}
	if !strings.Contains(res.Problem(), "not in the connectors catalog") {
		t.Errorf("problem = %q", res.Problem())
	}
}

func TestPreflightSharedAndOwnSatisfy(t *testing.T) {
	e := newPreflightEnv(t)
	e.connect(t, GitHub, "", "shared-tok", "@bot")
	e.connect(t, GitHub, "alice", "alice-tok", "@alice")
	needs := []Need{{Name: GitHub, Required: true}}

	bob := e.run(t, "bob", needs, "https://github.com/o/r")
	if !bob.CanStart || bob.Connectors[0].Source != SourceShared || bob.Connectors[0].Account != "@bot" {
		t.Errorf("bob = %+v", bob)
	}
	if bob.Repo == nil || !bob.Repo.OK || bob.Repo.CheckedWith != SourceShared || bob.Repo.Account != "@bot" || bob.Repo.Repo != "o/r" {
		t.Errorf("bob repo = %+v", bob.Repo)
	}

	alice := e.run(t, "alice", needs, "git@github.com:o/private.git")
	if !alice.CanStart || alice.Connectors[0].Source != SourceYours || alice.Repo.CheckedWith != SourceYours || !alice.Repo.OK {
		t.Errorf("alice = %+v / %+v", alice, alice.Repo)
	}
	if e.seen[len(e.seen)-1] != "Bearer alice-tok" {
		t.Errorf("GitHub saw %q, want alice's token", e.seen[len(e.seen)-1])
	}
}

func TestPreflightRepoNotReachableBlocksAndNamesToken(t *testing.T) {
	e := newPreflightEnv(t)
	e.connect(t, GitHub, "", "shared-tok", "@bot")
	// No connector needs at all: the repository alone decides.
	res := e.run(t, "bob", nil, "https://github.com/o/private")
	if res.CanStart || res.Repo == nil || res.Repo.OK {
		t.Fatalf("got %+v / %+v", res, res.Repo)
	}
	if res.Repo.CheckedWith != SourceShared {
		t.Errorf("checked_with = %q", res.Repo.CheckedWith)
	}
	for _, want := range []string{"o/private", "not reachable", "shared GitHub connection (@bot)", "404"} {
		if !strings.Contains(res.Repo.Error, want) {
			t.Errorf("error %q lacks %q", res.Repo.Error, want)
		}
	}
	if !strings.Contains(res.Problem(), "not reachable") {
		t.Errorf("problem = %q", res.Problem())
	}

	// A revoked token says to replace it, and never echoes the token.
	e.connect(t, GitHub, "bob", "revoked", "@bob")
	res = e.run(t, "bob", nil, "https://github.com/o/r")
	if res.CanStart || res.Repo.CheckedWith != SourceYours || !strings.Contains(res.Repo.Error, "your GitHub connection (@bob)") ||
		!strings.Contains(res.Repo.Error, "replace the token") || strings.Contains(res.Repo.Error, "revoked") {
		t.Errorf("revoked: %+v", res.Repo)
	}
}

func TestPreflightRepoWithoutGitHubToken(t *testing.T) {
	e := newPreflightEnv(t)
	res := e.run(t, "bob", nil, "https://github.com/o/r")
	if res.CanStart || res.Repo == nil || res.Repo.OK || res.Repo.CheckedWith != SourceNone ||
		!strings.Contains(res.Repo.Error, "No GitHub connection") {
		t.Fatalf("got %+v / %+v", res, res.Repo)
	}
	if len(e.seen) != 0 {
		t.Errorf("GitHub was called without a token: %v", e.seen)
	}
}

func TestPreflightOtherHostOrBadURL(t *testing.T) {
	e := newPreflightEnv(t)
	if res := e.run(t, "bob", nil, "https://gitlab.com/o/r"); !res.CanStart || res.Repo != nil {
		t.Errorf("other host: %+v", res)
	}
	res := e.run(t, "bob", nil, "https://github.com/o")
	if res.CanStart || res.Repo == nil || !strings.Contains(res.Repo.Error, "not a repository URL") {
		t.Errorf("bad url: %+v / %+v", res, res.Repo)
	}
}

func TestParseGitHubRepo(t *testing.T) {
	cases := []struct {
		in, host          string
		owner, name       string
		onHost, wantError bool
	}{
		{"https://github.com/o/r", "", "o", "r", true, false},
		{"https://github.com/o/r.git", "github.com", "o", "r", true, false},
		{"https://www.github.com/o/r/", "", "o", "r", true, false},
		{"git@github.com:o/r.git", "", "o", "r", true, false},
		{"ssh://git@github.com/o/r.git", "", "o", "r", true, false},
		{"o/r", "", "o", "r", true, false},
		{"https://ghe.corp/o/r", "ghe.corp", "o", "r", true, false},
		{"https://github.com/o/r", "ghe.corp", "", "", false, false},
		{"https://gitlab.com/o/r", "", "", "", false, false},
		{"", "", "", "", false, false},
		{"https://github.com/o/r/tree/main", "", "", "", true, true},
		{"repo", "", "", "", true, true},
	}
	for _, c := range cases {
		o, n, on, err := ParseGitHubRepo(c.in, c.host)
		if o != c.owner || n != c.name || on != c.onHost || (err != nil) != c.wantError {
			t.Errorf("%q on %q = %q %q %v %v", c.in, c.host, o, n, on, err)
		}
	}
}
