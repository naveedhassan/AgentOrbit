package internal

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The shared GitHub connection is an admin's token: with it, a user who is
// not an admin reaches only allowlisted repositories, in the git proxy and in
// GitHub API calls. Their own connection, and admins, are not limited.
func TestSharedGitHubConnectionLimitedToAllowlistForNonAdmins(t *testing.T) {
	g := newGitEnv(t) // repo o/r, shared connection = testGitToken
	ctx := context.Background()
	alice := newTestAccount(t, g.store, "alice", "tok-a", false)
	bob := newTestAccount(t, g.store, "bob", "tok-b", false)
	root := newTestAccount(t, g.store, "root", "tok-root", true)
	if _, err := g.conns.PutConnection(ctx, GitHubCredential, alice.ID, testGitToken, "@alice"); err != nil {
		t.Fatal(err)
	}
	allow := []string{"other/*"}
	px := NewGitProxy(g.store, g.conns, g.gh.srv.URL)
	px.SetSharedRepoPolicy(NewSharedRepoPolicy(g.store, allow))
	srv := httptest.NewServer(px)
	t.Cleanup(srv.Close)
	fetchAs := func(userID string) (int, string) {
		if _, err := g.store.DB().Exec(`UPDATE sandboxes SET user_id = ? WHERE id = ?`, userID, g.worker.ID); err != nil {
			t.Fatal(err)
		}
		resp, err := http.Get(srv.URL + "/git-proxy/" + g.ws.ID + "/o/r/info/refs?service=git-upload-pack")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, string(b)
	}
	if code, body := fetchAs(bob.ID); code != http.StatusForbidden || !strings.Contains(body, "GITHUB_REPO_ALLOWLIST") {
		t.Errorf("non-admin on the shared connection = %d %q, want 403", code, body)
	}
	if code, _ := fetchAs(alice.ID); code != http.StatusOK {
		t.Errorf("non-admin with their own connection = %d, want 200", code)
	}
	if code, _ := fetchAs(root.ID); code != http.StatusOK {
		t.Errorf("admin on the shared connection = %d, want 200", code)
	}

	api := newFakeGitHubAPI(t)
	api.pulls = map[int]map[string]any{7: {"number": 7, "state": "open", "head": map[string]string{"sha": "s"}}}
	gh := NewGitHubClient(g.conns, api.srv.URL)
	gh.SetSharedRepoPolicy(NewSharedRepoPolicy(g.store, allow))
	getAs := func(owner string) error {
		_, err := gh.ForWorkstream(&Workstream{UserID: owner}).GetPR(ctx, GitRepo{"o", "r"}, 7)
		return err
	}
	if err := getAs(bob.ID); err == nil || !strings.Contains(err.Error(), "shared GitHub connection") {
		t.Errorf("API as non-admin on the shared connection: err = %v, want refused", err)
	}
	if err := getAs(alice.ID); err != nil {
		t.Errorf("API with own connection: %v", err)
	}
	if err := getAs(root.ID); err != nil {
		t.Errorf("API as admin: %v", err)
	}
	gh.SetSharedRepoPolicy(NewSharedRepoPolicy(g.store, []string{"o/r"}))
	if err := getAs(bob.ID); err != nil {
		t.Errorf("API on an allowlisted repo: %v", err)
	}
}

func TestRepoFromAPIPath(t *testing.T) {
	for path, want := range map[string]string{
		"/repos/o/r/pulls/7":    "o/r",
		"/repos/o/r":            "o/r",
		"/repos/o/r?per_page=1": "o/r",
		"/graphql":              "",
		"/repos/o":              "",
		"/user":                 "",
	} {
		got := ""
		if r, ok := repoFromAPIPath(path); ok {
			got = r.Owner + "/" + r.Name
		}
		if got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
}

// A user with their own GitHub connection may start a workstream on a repo
// outside the allowlist: the workstream acts as them on GitHub.
func TestCreateWorkstreamOwnGitHubConnectionSkipsAllowlist(t *testing.T) {
	s, e, users := newAuthServer(t) // test config allows o/*
	conns := newGitHubConns(t, e.store, "shared-tok")
	s.conns = conns
	body := `{"title":"T","repo_url":"https://github.com/acme/app"}`
	if w := do(s, "POST", "/api/workstreams", "tok-a", body); w.Code != http.StatusForbidden {
		t.Fatalf("shared connection only = %d %s, want 403", w.Code, w.Body)
	}
	if _, err := conns.PutConnection(context.Background(), GitHubCredential, users["a"].ID, "alice-tok", "@alice"); err != nil {
		t.Fatal(err)
	}
	if w := do(s, "POST", "/api/workstreams", "tok-a", body); w.Code != http.StatusCreated {
		t.Errorf("own connection = %d %s, want 201", w.Code, w.Body)
	}
	if w := do(s, "POST", "/api/workstreams", "tok-b", body); w.Code != http.StatusForbidden {
		t.Errorf("another user without a connection = %d, want 403", w.Code)
	}
}
