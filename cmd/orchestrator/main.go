package main

import (
	"context"
	"encoding/hex"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"agentorbit/factories"
	"agentorbit/internal"
	"agentorbit/internal/connectors"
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
	mgr.SetBindMounts(cfg.HostBindMounts)
	mgr.SetWorkstreams(cfg.WorkstreamsVolume, store.ExecutionWorkstreamID)
	mgr.SetWorkspaces(cfg.WorkspacesVolume, store.ExecutionWorkspace)
	mgr.SetAgentConfigSource(store.GetExecutionAgentConfig)
	if err := workstreams.RebuildMirrors(); err != nil {
		log.Printf("workstreams: rebuild mirrors: %v", err)
	}

	if cfg.SharedTemplatesDir != "" {
		mgr.InitSharedTemplates()
	}

	oc := internal.NewOpenCodeClient("")

	broker := internal.NewSSEBroker()
	broker.StartCleanupLoop()

	mgr.SetSandboxLookup(store.GetSandboxByContainerIP)
	var credStore internal.CredentialStore
	var credKey []byte
	var conns *connectors.Store
	if rawKey := cfg.CredentialMasterKey; rawKey != "" {
		key, err := hex.DecodeString(rawKey)
		if err == nil {
			credKey = key
			credStore = internal.NewSQLiteCredentialStore(store.DB(), key)
			conns = connectors.NewStore(store.DB(), key)
		}
	}

	// MCP connectors (tables created by NewStore): move MCP credentials into
	// the catalog as shared connections, then seed the built-in servers and
	// the public servers old-style templates name.
	if credKey != nil {
		if n, err := connectors.ImportCredentials(context.Background(), store.DB(), credKey); err != nil {
			log.Printf("connectors: import credentials: %v (continuing)", err)
		} else if n > 0 {
			log.Printf("connectors: imported %d credentials as shared connections", n)
		}
	}
	if err := connectors.SeedBuiltins(context.Background(), store.DB()); err != nil {
		log.Printf("connectors: seed built-ins: %v", err)
	}
	seedPublicConnectors(store, templates)

	// Runners: a factory worker's image, size and setup commands.
	sandboxSpec := func(templateID string) *internal.SandboxSpec {
		if t := templates.Get(templateID); t != nil {
			return t.Sandbox
		}
		return nil
	}
	maxLimits := internal.SandboxLimits{CPUs: cfg.MaxSandboxCPUs, Memory: cfg.MaxSandboxMemory}
	registryAuth := internal.CredentialRegistryAuth(credStore)
	mgr.SetSandboxSpecs(sandboxSpec, maxLimits, cfg.ToolboxVolume, registryAuth)

	// Hosts: the local Docker daemon plus any remote Docker hosts, behind one
	// runtime-agnostic router. Everything below uses rt, not mgr.
	hostScheduler := internal.NewHostScheduler(store)
	var identitySecret []byte
	if credKey != nil {
		identitySecret = internal.HostIdentitySecret(credKey)
	}
	hostRegistry := internal.NewHostRegistry(store, mgr, internal.NewRemoteDockerFactory(credStore, internal.RemoteDockerDeps{
		Image:        cfg.SandboxImage,
		Limits:       internal.SandboxLimits{Memory: cfg.SandboxMemory, CPUs: cfg.SandboxCPUs, PidsLimit: cfg.SandboxPidsLimit},
		LLMBaseURL:   cfg.OpenRouterBaseURL,
		DataRoot:     cfg.DataRoot,
		TemplatesDir: cfg.TemplatesDir,
		// Compiled factory templates; SetupFactories below writes them here.
		FactoryTemplatesDir: internal.FactoryTemplatesDir(cfg),
		IdentitySecret:      identitySecret,
		Tunnel:              internal.OptionsTunnel{},
		AgentConfigFor:      store.GetExecutionAgentConfig,
		LookupSandbox:       store.GetSandboxByContainerID,
		WorkspaceFor:        store.ExecutionWorkspace,
		SpecFor:             sandboxSpec,
		MaxLimits:           maxLimits,
		ToolboxVolume:       cfg.ToolboxVolume,
		RegistryAuth:        registryAuth,
	}))
	rt := internal.NewHostRouter(hostRegistry, store)
	store.SetIdentifier(rt.Identify)
	go hostRegistry.RunHealth(context.Background(), 30*time.Second)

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

	orch := internal.NewOrchestrator(store, rt, oc, templates, cfg, broker, poolManager, deliveryAdapters, chatRelay)

	redactEngine := internal.NewRedactionEngine(cfg)
	if err := internal.ValidateRedactPatterns(cfg); err != nil {
		log.Fatalf("redact patterns: %v", err)
	}

	// Factories: seed the built-ins, pin pre-factory workstreams to
	// feature-work v1, and compile every published or pinned version into
	// fv-* templates (written to the shared templates dir).
	factoryRegistry, err := internal.SetupFactories(store, cfg, templates, factories.FS)
	if err != nil {
		log.Fatalf("factories: %v", err)
	}
	workstreams.SetFactories(factoryRegistry)
	workstreams.SetLauncher(orch, templates)
	workstreams.RecoverWakes()
	workstreams.SettleAll()

	var mcpProxy *internal.MCPProxy
	var prTracker *internal.PRTracker
	var ghClient *internal.GitHubClient
	if credStore != nil && conns != nil {
		mcpProxy = internal.NewMCPProxy(credStore, conns, templates, store, redactEngine, cfg)
		orchMCP := internal.NewWorkstreamMCP(workstreams)
		// GitHub calls resolve the "github" connector per workstream owner:
		// their connection, else the shared one.
		ghClient = internal.NewGitHubClient(conns, cfg.GitHubAPIURL)
		ghClient.SetSharedRepoPolicy(internal.NewSharedRepoPolicy(store, cfg.GitHubRepoAllowlist))
		orchMCP.SetPROpener(ghClient.PROpeners())
		prTracker = internal.NewPRTracker(workstreams, ghClient.PRSources(), nil, 0)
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
		if err := store.SetSecretKey(credKey); err != nil {
			log.Printf("automations: seal webhook secrets: %v", err)
		}
	}
	if err := webhookHandler.LoadSecrets(); err != nil {
		log.Printf("webhook: load secrets: %v", err)
	}
	webhookHandler.SetWorkstreams(workstreams)
	go internal.NewAutomationScheduler(workstreams, nil, 0).Run(context.Background())
	if prTracker != nil {
		webhookHandler.SetPRTracker(prTracker)
		go prTracker.Run(context.Background()) // skips workstreams without a github connection
	}

	ctx := context.Background()
	go func() {
		if err := orch.RecoverOnStartup(ctx); err != nil {
			log.Printf("recovery: %v", err)
		}
	}()

	executor := internal.NewExecutor(orch, store, cfg, templates)
	executor.SetHostScheduler(hostScheduler)
	executor.Start()

	srv := internal.NewServer(cfg, store, orch, templates, rt, broker, mcpProxy, llmProxy, redactEngine, poolManager, webhookHandler, chatRelay)
	srv.SetWorkstreams(workstreams)
	srv.SetHosts(internal.NewHostService(store, credStore, hostRegistry, hostScheduler))
	if conns != nil {
		// Users connect their own servers on the Connectors page; each token
		// is tested (MCP handshake, GitHub GET /user) before it is stored.
		srv.SetConnectors(conns, connectors.NewTester(cfg.GitHubAPIURL, nil))
	}
	if ghClient != nil {
		srv.SetPRPage(ghClient.PRPageSources(), prTracker)
		gitProxy := internal.NewGitProxy(store, conns, cfg.GitHubBaseURL)
		gitProxy.SetSharedRepoPolicy(internal.NewSharedRepoPolicy(store, cfg.GitHubRepoAllowlist))
		srv.SetGitProxy(gitProxy)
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

// seedPublicConnectors adds a catalog entry without sign-in for each remote
// MCP server an old-style template names that isn't in the catalog yet, with
// the URL from its opencode.json, so public servers keep working without
// admin setup. Factory templates are not seeded: their servers must be in
// the catalog.
func seedPublicConnectors(store *internal.Store, tmpls *internal.TemplateRegistry) {
	for _, tmpl := range tmpls.List() {
		servers := internal.RemoteMCPServers(tmpl.Path)
		for _, name := range tmpl.Connectors {
			added, err := connectors.SeedPublic(context.Background(), store.DB(), name, servers[name])
			if err != nil {
				log.Printf("connectors: seed %q from %s: %v", name, tmpl.ID, err)
			} else if added {
				log.Printf("connectors: registered %q → %s (no sign-in)", name, servers[name])
			}
		}
	}
}
