package main

import (
	"encoding/hex"
	"encoding/json"
	"flag"
	"log"
	"os"
	"strings"

	"agentorbit/internal"
)

func main() {
	service  := flag.String("service", "", "Service name (required)")
	authType := flag.String("auth-type", "None", "Auth type: None, Bearer, Basic, APIKey")
	token    := flag.String("token", "", "Token/secret (leave empty for None auth type)")
	baseURL  := flag.String("base-url", "", "Upstream MCP server base URL (required)")
	tmpls    := flag.String("templates", "", "Comma-separated allowed template IDs (required)")
	flag.Parse()

	if *service == "" || *baseURL == "" || *tmpls == "" {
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

	credStore := internal.NewSQLiteCredentialStore(store.DB(), key)

	allowedTemplates := strings.Split(*tmpls, ",")
	for i, t := range allowedTemplates {
		allowedTemplates[i] = strings.TrimSpace(t)
	}

	scopes, _ := json.Marshal(map[string]string{"base_url": *baseURL})

	cred := &internal.Credential{
		ServiceName:      *service,
		AuthType:         *authType,
		Token:            []byte(*token),
		AllowedTemplates: allowedTemplates,
		Scopes:           json.RawMessage(scopes),
	}

	if err := credStore.CreateCredential(cred); err != nil {
		log.Fatalf("create credential: %v", err)
	}
	log.Printf("credential %q created (auth_type=%s, templates=%v)", *service, *authType, allowedTemplates)
}
