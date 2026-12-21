// Command seed-credential stores a secret in the orchestrator's database.
//
// With -base-url, or for a server already in the connectors catalog (such as
// the built-in github), it writes a catalog entry plus its shared connection:
// the token every run without its owner's own connection uses. Otherwise it
// writes a plain credential, e.g. a runner registry secret.
package main

import (
	"context"
	"encoding/hex"
	"flag"
	"log"
	"os"

	"agentorbit/internal"
	"agentorbit/internal/connectors"
)

func main() {
	service := flag.String("service", "", "Service name (required): the MCP server's catalog name, or the credential name")
	authType := flag.String("auth-type", "None", "Auth type: None, Bearer, Basic, APIKey")
	token := flag.String("token", "", "Token/secret (leave empty for None auth type)")
	baseURL := flag.String("base-url", "", "Upstream MCP server URL: makes (or updates) a connectors catalog entry")
	flag.String("templates", "", "Deprecated and ignored: agents get MCP servers from their factory or template")
	flag.Parse()

	if *service == "" {
		flag.Usage()
		os.Exit(1)
	}

	dbPath := os.Getenv("DB_PATH")
	if dbPath == "" {
		dbPath = "/data/orchestrator.db"
	}
	rawKey := os.Getenv("CREDENTIAL_MASTER_KEY")
	if rawKey == "" {
		log.Fatal("CREDENTIAL_MASTER_KEY env var is required")
	}
	key, err := hex.DecodeString(rawKey)
	if err != nil {
		log.Fatalf("CREDENTIAL_MASTER_KEY: invalid hex: %v", err)
	}

	store, err := internal.NewStore(dbPath)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	if err := connectors.SeedBuiltins(ctx, store.DB()); err != nil {
		log.Fatalf("seed built-in connectors: %v", err)
	}
	conns := connectors.NewStore(store.DB(), key)
	existing, err := conns.GetServer(ctx, *service)
	if err != nil {
		log.Fatalf("read connectors catalog: %v", err)
	}

	if *baseURL != "" || existing != nil {
		// An existing entry keeps its auth type unless -auth-type is given.
		auth := connectors.AuthTypeFromLegacy(*authType)
		if existing != nil && !flagSet("auth-type") {
			auth = ""
		}
		if err := conns.EnsureServer(ctx, *service, *baseURL, auth); err != nil {
			log.Fatalf("catalog entry %q: %v", *service, err)
		}
		if *token == "" {
			log.Printf("connector %q saved (no token: no shared connection)", *service)
			return
		}
		if _, err := conns.PutConnection(ctx, *service, "", *token, ""); err != nil {
			log.Fatalf("shared connection %q: %v", *service, err)
		}
		log.Printf("connector %q saved with a shared connection", *service)
		return
	}

	credStore := internal.NewSQLiteCredentialStore(store.DB(), key)
	cred := &internal.Credential{
		ServiceName:      *service,
		AuthType:         *authType,
		Token:            []byte(*token),
		AllowedTemplates: []string{},
	}
	if err := credStore.CreateCredential(cred); err != nil {
		log.Fatalf("create credential: %v", err)
	}
	log.Printf("credential %q created (auth_type=%s)", *service, *authType)
}

func flagSet(name string) bool {
	set := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}
