package connectors

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// hostCredentialPrefix marks remote Docker host secrets in the credentials
// table (internal.HostCredentialService). They are never imported.
const hostCredentialPrefix = "host:"

// AuthTypeFromLegacy maps a credentials-table auth_type (None, Bearer,
// Basic, APIKey) to a catalog auth type. Anything else was sent as Bearer.
func AuthTypeFromLegacy(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "none":
		return AuthNone
	case "basic":
		return AuthBasic
	case "apikey", "api_key":
		return AuthAPIKey
	default:
		return AuthBearer
	}
}

type legacyCredential struct {
	name, authType, scopes string
	encrypted              []byte
}

// ImportCredentials turns MCP credentials into catalog entries with a shared
// connection, so upgrades keep working. A credentials row is an MCP
// credential when its scopes carry a base_url, or when it is named "github"
// (which gets the built-in catalog URL). Each imported row is deleted.
//
// Untouched: host:* rows (remote host secrets) and rows without a base_url,
// such as runner registry secrets read by internal.CredentialRegistryAuth.
// Running it again imports nothing new. It returns how many rows it imported;
// rows that fail (for example a token that won't decrypt) are left in place
// and reported in the error.
func ImportCredentials(ctx context.Context, db *sql.DB, key []byte) (int, error) {
	now := nowStamp()
	if err := seedBuiltins(ctx, db, now); err != nil {
		return 0, err
	}

	rows, err := db.QueryContext(ctx,
		`SELECT service_name, auth_type, encrypted_token, COALESCE(scopes, '') FROM credentials WHERE service_name NOT LIKE ?`,
		hostCredentialPrefix+"%")
	if err != nil {
		return 0, fmt.Errorf("read credentials: %w", err)
	}
	var creds []legacyCredential
	for rows.Next() {
		var c legacyCredential
		if err := rows.Scan(&c.name, &c.authType, &c.encrypted, &c.scopes); err != nil {
			rows.Close()
			return 0, fmt.Errorf("read credentials: %w", err)
		}
		creds = append(creds, c)
	}
	rows.Close() // before writing: the orchestrator's DB has one connection
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("read credentials: %w", err)
	}

	var errs []error
	n := 0
	for _, c := range creds {
		ok, err := importOne(ctx, db, key, c, now)
		if err != nil {
			errs = append(errs, fmt.Errorf("import credential %s: %w", c.name, err))
			continue
		}
		if ok {
			n++
		}
	}
	return n, errors.Join(errs...)
}

func importOne(ctx context.Context, db *sql.DB, key []byte, c legacyCredential, now string) (bool, error) {
	var scopes struct {
		BaseURL string `json:"base_url"`
	}
	if c.scopes != "" {
		_ = json.Unmarshal([]byte(c.scopes), &scopes)
	}
	baseURL := strings.TrimSpace(scopes.BaseURL)
	if baseURL == "" && c.name != GitHub {
		return false, nil // a non-MCP secret (registry credential): stays
	}
	token, err := DecryptToken(c.encrypted, key)
	if err != nil {
		return false, fmt.Errorf("decrypt: %w", err)
	}
	tok := strings.TrimSpace(string(token))

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// github is seeded above, so ensureServer keeps its built-in URL when
	// the old row had no base_url, and keeps it bearer.
	if err := ensureServer(ctx, tx, c.name, baseURL, AuthTypeFromLegacy(c.authType), now); err != nil {
		return false, err
	}
	if tok != "" {
		if _, err := putConnection(ctx, tx, key, c.name, "", tok, "", now); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM credentials WHERE service_name = ?`, c.name); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
