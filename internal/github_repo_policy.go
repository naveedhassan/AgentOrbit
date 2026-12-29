package internal

import (
	"fmt"
	"strings"
)

// SharedRepoPolicy says whether a workstream owned by userID may act on repo
// with the shared GitHub connection. The shared connection is an admin's
// token: a user who is not an admin may use it only on repositories an admin
// allowed (GITHUB_REPO_ALLOWLIST). A user's own GitHub connection is not
// limited: on GitHub it is them, and GitHub's own access is the limit.
type SharedRepoPolicy func(userID string, repo GitRepo) bool

// NewSharedRepoPolicy allows admins everything and other users the
// repositories in allow ("owner/repo" or "owner/*").
func NewSharedRepoPolicy(store *Store, allow []string) SharedRepoPolicy {
	return func(userID string, repo GitRepo) bool {
		return repoAllowed(allow, repo) || store.UserIsAdmin(userID)
	}
}

// sharedRepoRefused is the error for a shared-connection call the policy
// refuses.
func sharedRepoRefused(repo GitRepo) error {
	return fmt.Errorf("%s/%s is not one of the repositories the shared GitHub connection may be used on: connect your own GitHub account on the Connectors page, or ask an admin to allow it (GITHUB_REPO_ALLOWLIST)", repo.Owner, repo.Name)
}

// repoFromAPIPath returns the repository a GitHub REST path names
// (/repos/<owner>/<repo>/...), and false for any other path.
func repoFromAPIPath(path string) (GitRepo, bool) {
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 3 || parts[0] != "repos" || parts[1] == "" || parts[2] == "" {
		return GitRepo{}, false
	}
	return GitRepo{Owner: parts[1], Name: parts[2]}, true
}
