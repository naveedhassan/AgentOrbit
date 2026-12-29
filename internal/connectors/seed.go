package connectors

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// GitHub is the catalog name of the built-in GitHub server. Git pushes and
// PRs depend on it, so it can be edited but not removed.
const GitHub = "github"

// GitHubServer is the built-in GitHub catalog entry: GitHub's remote MCP
// server with a token, limited by default to the toolsets agents need.
func GitHubServer() Server {
	return Server{
		Name:        GitHub,
		DisplayName: "GitHub",
		URL:         "https://api.githubcopilot.com/mcp/",
		AuthType:    AuthBearer,
		Headers:     map[string]string{"X-MCP-Toolsets": "repos,issues,pull_requests,context"},
		TokenHelp: TokenHelp{
			URL:    "https://github.com/settings/personal-access-tokens/new",
			Scopes: []string{"repo", "read:org"},
		},
		BuiltIn: true,
	}
}

func nowStamp() string { return time.Now().UTC().Format(timeFormat) }

// SeedBuiltins adds the built-in servers (GitHub) when absent. An existing
// entry keeps an admin's edits and is only marked built in.
func SeedBuiltins(ctx context.Context, db *sql.DB) error {
	return seedBuiltins(ctx, db, nowStamp())
}

func seedBuiltins(ctx context.Context, q queryer, now string) error {
	gh := GitHubServer()
	if _, err := insertServerIfAbsent(ctx, q, gh, now); err != nil {
		return fmt.Errorf("seed %s: %w", gh.Name, err)
	}
	if _, err := q.ExecContext(ctx, `UPDATE mcp_servers SET built_in = 1 WHERE name = ? AND built_in = 0`, gh.Name); err != nil {
		return fmt.Errorf("seed %s: %w", gh.Name, err)
	}
	return nil
}

// SeedPublic adds a server without sign-in for a remote MCP entry of an
// old-style template, so public servers keep working without admin setup.
// Nothing changes when the name is already in the catalog. It reports
// whether it added the entry.
func SeedPublic(ctx context.Context, db *sql.DB, name, url string) (bool, error) {
	if name == "" || url == "" {
		return false, nil
	}
	if strings.Contains(url, "/mcp-proxy/") {
		// Already pointed at the orchestrator's proxy: not an upstream.
		return false, nil
	}
	return insertServerIfAbsent(ctx, db, Server{Name: name, DisplayName: name, URL: url, AuthType: AuthNone}, nowStamp())
}
