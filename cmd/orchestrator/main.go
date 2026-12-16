package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"agentorbit/internal"
)

func main() {
	cfg, err := internal.LoadConfig()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	store, err := internal.NewStore(cfg.DBPath)
	if err != nil {
		log.Fatalf("store: %v", err)
	}
	defer store.Close()

	if err := internal.EnsureBootstrapAdmin(store, cfg); err != nil {
		log.Fatalf("auth: %v", err)
	}

	templates := internal.NewTemplateRegistry()
	if err := templates.LoadTemplates(cfg.TemplatesDir); err != nil {
		log.Printf("templates: %v (continuing)", err)
	}

	mgr := internal.NewManager(
		cfg.SandboxImage, cfg.DockerNetwork, cfg.DataRoot, cfg.ArtifactsVolume,
		cfg.TemplatesDir, cfg.SharedTemplatesDir, cfg.SharedTemplatesVolume,
		strings.TrimRight(cfg.OrchestratorInternalURL, "/")+"/llm-proxy/openrouter", cfg.OpenRouterBaseURL, cfg.OrchestratorInternalURL,
	)
	mgr.SetLimits(internal.SandboxLimits{Memory: cfg.SandboxMemory, CPUs: cfg.SandboxCPUs, PidsLimit: cfg.SandboxPidsLimit})
	if cfg.EgressProxyAddr != "" {
		mgr.SetEgressProxy(cfg.EgressProxyURL)
	}

	workstreams := internal.NewWorkstreamManager(store, cfg)
	mgr.SetWorkstreams(cfg.WorkstreamsVolume, store.ExecutionWorkstreamID)
	if err := workstreams.RebuildMirrors(); err != nil {
		log.Printf("workstreams: rebuild mirrors: %v", err)
	}

	if cfg.SharedTemplatesDir != "" {
		mgr.InitSharedTemplates()
	}

	oc := internal.NewOpenCodeClient("")

	broker := internal.NewSSEBroker()
	broker.StartCleanupLoop()

	poolManager := internal.NewPoolManager(store, mgr, templates, cfg)
	for _, tmpl := range templates.List() {
		if tmpl.PoolSize > 0 {
			if err := poolManager.InitPool(tmpl.ID, tmpl.PoolSize); err != nil {
				log.Printf("pool init for %s: %v (continuing)", tmpl.ID, err)
			}
		}
	}
	poolManager.StartHealthCheck()

	webhookAdapter := internal.NewWebhookAdapter()
	internal.RegisterDeliveryAdapter(webhookAdapter.Name(), webhookAdapter)
	deliveryAdapters := make(map[string]internal.DeliveryAdapter)
	deliveryAdapters[webhookAdapter.Name()] = webhookAdapter

	chatRelay := internal.NewChatRelay(store, broker)

	orch := internal.NewOrchestrator(store, mgr, oc, templates, cfg, broker, poolManager, deliveryAdapters, chatRelay)

	var credStore internal.CredentialStore
	var credKey []byte
	if rawKey := cfg.CredentialMasterKey; rawKey != "" {
		key, err := hex.DecodeString(rawKey)
		if err == nil {
			credKey = key
			credStore = internal.NewSQLiteCredentialStore(store.DB(), key)
		}
	}

	redactEngine := internal.NewRedactionEngine(cfg)
	if err := internal.ValidateRedactPatterns(cfg); err != nil {
		log.Fatalf("redact patterns: %v", err)
	}

	if credStore != nil {
		seedPublicCredentials(credStore, templates)
	}

	workstreams.SetLauncher(orch, templates)
	workstreams.RecoverWakes()
	workstreams.SettleAll()

	var mcpProxy *internal.MCPProxy
	if credStore != nil {
		mcpProxy = internal.NewMCPProxy(credStore, store, redactEngine, cfg)
		orchMCP := internal.NewWorkstreamMCP(workstreams)
		orchMCP.SetPROpener(internal.NewGitHubClient(credStore, cfg.GitHubAPIURL))
		mcpProxy.RegisterBuiltin("orchestrator", orchMCP)
	} else {
		log.Printf("workstreams: CREDENTIAL_MASTER_KEY unset, the orchestrator MCP service is unavailable")
	}

	llmProxy := internal.NewLLMProxy(store, templates, cfg)

	if cfg.EgressProxyAddr != "" {
		egress := internal.NewEgressProxy(store, templates, cfg.EgressDefaultAllow)
		go func() {
			log.Printf("egress proxy listening on %s", cfg.EgressProxyAddr)
			if err := (&http.Server{Addr: cfg.EgressProxyAddr, Handler: egress}).ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Fatalf("egress proxy: %v", err)
			}
		}()
	}

	scheduler := internal.NewScheduler(orch, templates)
	templates.RegisterOnReload(scheduler.Reload)
	scheduler.Start()

	watcher := internal.NewTemplateWatcher(templates, cfg.TemplatesDir)
	templates.RegisterOnReload(func() {
		for _, tmpl := range templates.List() {
			if tmpl.Deleted {
				log.Printf("watcher: draining pool for deleted template %s", tmpl.ID)
				poolManager.DrainPool(tmpl.ID)
			}
		}
	})
	if err := watcher.Start(); err != nil {
		log.Printf("watcher: %v (continuing)", err)
	}
	defer watcher.Stop()

	webhookHandler := internal.NewWebhookHandler(store, orch, templates)
	if credKey != nil {
		webhookHandler.SetSecretKey(credKey)
	}
	if err := webhookHandler.LoadSecrets(); err != nil {
		log.Printf("webhook: load secrets: %v", err)
	}

	ctx := context.Background()
	go func() {
		if err := orch.RecoverOnStartup(ctx); err != nil {
			log.Printf("recovery: %v", err)
		}
	}()

	executor := internal.NewExecutor(orch, store, cfg, templates)
	executor.Start()

	srv := internal.NewServer(cfg, store, orch, templates, mgr, broker, mcpProxy, llmProxy, redactEngine, poolManager, webhookHandler, chatRelay)
	srv.SetWorkstreams(workstreams)
	if credStore != nil {
		srv.SetGitProxy(internal.NewGitProxy(store, credStore, cfg.GitHubBaseURL))
	}

	httpServer := &http.Server{
		Addr:    cfg.ListenAddr,
		Handler: srv,
	}

	go func() {
		log.Printf("listening on %s", cfg.ListenAddr)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("serve: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Println("shutting down...")
	scheduler.Stop()
	executor.Stop()

	ctx2, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	httpServer.Shutdown(ctx2)
}

// seedPublicCredentials registers credentials for MCP services listed in
// credentials_required that don't yet have an entry in the store. The upstream
// URL is read directly from the template's opencode.json so no manual setup is
// needed for public/open MCP servers.
func seedPublicCredentials(cs internal.CredentialStore, tmpls *internal.TemplateRegistry) {
	seen := map[string]bool{}
	for _, tmpl := range tmpls.List() {
		for _, svc := range tmpl.CredentialRequirements {
			if seen[svc] || svc == "orchestrator" { // built-in service, no credential
				continue
			}
			seen[svc] = true
			existing, err := cs.GetCredential(svc)
			if err != nil || existing != nil {
				continue
			}
			upstreamURL := readMCPServiceURL(tmpl.Path, svc)
			if upstreamURL == "" {
				log.Printf("seed credentials: no URL found for service %q in %s/opencode.json, skipping", svc, tmpl.ID)
				continue
			}
			scopes, _ := json.Marshal(map[string]string{"base_url": upstreamURL})
			cred := &internal.Credential{
				ServiceName:      svc,
				AuthType:         "None",
				Token:            []byte{},
				AllowedTemplates: []string{"*"},
				Scopes:           json.RawMessage(scopes),
			}
			if err := cs.CreateCredential(cred); err != nil {
				log.Printf("seed credentials: create %q: %v", svc, err)
			} else {
				log.Printf("seed credentials: registered %q → %s", svc, upstreamURL)
			}
		}
	}
}

func readMCPServiceURL(templatePath, service string) string {
	data, err := os.ReadFile(filepath.Join(templatePath, "opencode.json"))
	if err != nil {
		return ""
	}
	var cfg struct {
		MCP map[string]struct {
			URL string `json:"url"`
		} `json:"mcp"`
	}
	if json.Unmarshal(data, &cfg) != nil {
		return ""
	}
	if srv, ok := cfg.MCP[service]; ok {
		return srv.URL
	}
	return ""
}
