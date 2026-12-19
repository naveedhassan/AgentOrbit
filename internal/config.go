package internal

import (
	"encoding/hex"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	BaseDomain                 string
	Scheme                     string
	ExternalPort               string
	AdminUsername              string
	AdminPassword              string
	ListenAddr                 string
	DBPath                     string
	SandboxImage               string
	DockerNetwork              string
	OpenRouterAPIKey           string
	OpenRouterBaseURL          string
	TemplatesDir               string
	SharedTemplatesDir         string
	SharedTemplatesVolume      string
	DataRoot                   string
	ExecutionTimeout           time.Duration
	IdleTimeout                time.Duration
	GCInterval                 time.Duration
	MaxConcurrentProvisions    int
	MaxAttempts                int
	InitialBackoff             time.Duration
	MaxBackoff                 time.Duration
	BackoffMultiplier          float64
	CredentialMasterKey        string
	SSEEnabled                 bool
	PoolDefaultSize            int
	RedactStripFields          string
	RedactPatterns             string
	LLMProviderBaseURL         string
	ArtifactsVolume            string
	WorkerCap                  int    // default parallel workers per workstream
	NotifyAllowPrivateWebhooks bool   // NOTIFY_ALLOW_PRIVATE_WEBHOOKS: notification webhooks may target private addresses
	HostBindMounts             bool   // host-run mode: bind-mount DataRoot/{artifacts,workstreams} instead of named volumes
	WorkstreamsVolume          string // docker volume holding per-workstream shared folders (mounted at DataRoot/workstreams)
	WorkspacesVolume           string // docker volume holding per-execution working trees (mounted at DataRoot/workspaces)
	ToolboxVolume              string // docker volume with /opt/agentorbit (opencode, jq, gosu, entrypoint) for runner images
	MaxSandboxCPUs             string // cap on a runner's instanceShape.vcpus
	MaxSandboxMemory           string // cap on a runner's instanceShape.memoryGb
	// MaxIdleTimeout caps a template's idle keep-alive (MAX_IDLE_TIMEOUT,
	// minutes or a Go duration). 0 means only the schema bound (240m); a
	// negative value turns idle keep-alive off.
	MaxIdleTimeout           time.Duration
	ArtifactMaxDownloadSize  int64
	ArtifactRetentionDefault string
	SessionRetention         string
	PoolAcquireTimeout       time.Duration
	OrchestratorInternalURL  string
	GitHubBaseURL            string   // git host the git proxy forwards to
	GitHubAPIURL             string   // GitHub REST API base used by open_pr
	EgressProxyAddr          string   // listen address of the CONNECT proxy; empty disables it
	EgressProxyURL           string   // proxy URL as seen from inside a sandbox
	EgressDefaultAllow       []string // domains allowed for every template
	SandboxMemory            string
	SandboxCPUs              string
	SandboxPidsLimit         int

	// GitHubRepoAllowlist (GITHUB_REPO_ALLOWLIST, comma-separated "owner/repo"
	// or "owner/*") lists the repositories users who are not admins may start
	// workstreams on. Workstream git and PR calls use the orchestrator's GitHub
	// token, so without an entry only admins may use a repository.
	GitHubRepoAllowlist []string
}

func (c *Config) SandboxURL(subdomain string) string {
	url := c.Scheme + "://" + subdomain + "." + c.BaseDomain
	if c.ExternalPort != "80" && c.ExternalPort != "443" {
		url += ":" + c.ExternalPort
	}
	return url
}

func LoadConfig() (*Config, error) {
	cfg := &Config{
		BaseDomain:               os.Getenv("BASE_DOMAIN"),
		Scheme:                   getEnv("SCHEME", "http"),
		ExternalPort:             getEnv("EXTERNAL_PORT", "8080"),
		AdminUsername:            getEnv("ADMIN_USERNAME", "admin"),
		AdminPassword:            getEnv("ADMIN_PASSWORD", os.Getenv("SHARED_PASSWORD")),
		ListenAddr:               getEnv("LISTEN_ADDR", ":8080"),
		DBPath:                   getEnv("DB_PATH", "/data/orchestrator.db"),
		SandboxImage:             getEnv("SANDBOX_IMAGE", "af-sandbox:latest"),
		DockerNetwork:            getEnv("DOCKER_NETWORK", "af-network"),
		OpenRouterAPIKey:         os.Getenv("OPENROUTER_API_KEY"),
		OpenRouterBaseURL:        getEnv("OPENROUTER_BASE_URL", "https://openrouter.ai/api/v1"),
		TemplatesDir:             getEnv("TEMPLATES_DIR", "/data/templates"),
		SharedTemplatesDir:       getEnv("SHARED_TEMPLATES_DIR", ""),
		SharedTemplatesVolume:    getEnv("SHARED_TEMPLATES_VOLUME", ""),
		DataRoot:                 getEnv("DATA_ROOT", "/data"),
		ExecutionTimeout:         15 * time.Minute,
		IdleTimeout:              30 * time.Minute,
		GCInterval:               60 * time.Second,
		MaxConcurrentProvisions:  5,
		MaxAttempts:              3,
		InitialBackoff:           5 * time.Second,
		MaxBackoff:               5 * time.Minute,
		BackoffMultiplier:        3.0,
		CredentialMasterKey:      os.Getenv("CREDENTIAL_MASTER_KEY"),
		SSEEnabled:               getEnv("SSE_ENABLED", "true") == "true",
		PoolDefaultSize:          0,
		RedactStripFields:        getEnv("REDACT_STRIP_FIELDS", ""),
		RedactPatterns:           getEnv("REDACT_PATTERNS", ""),
		LLMProviderBaseURL:       getEnv("LLM_PROVIDER_BASE_URL", "https://openrouter.ai/api/v1"),
		ArtifactsVolume:          getEnv("ARTIFACTS_VOLUME", "agentorbit_artifacts"),
		WorkstreamsVolume:        getEnv("WORKSTREAMS_VOLUME", "agentorbit_workstreams"),
		WorkspacesVolume:         getEnv("WORKSPACES_VOLUME", "agentorbit_workspaces"),
		ToolboxVolume:            getEnv("TOOLBOX_VOLUME", "agentorbit_toolbox"),
		MaxSandboxCPUs:           getEnv("MAX_SANDBOX_CPUS", "8"),
		MaxSandboxMemory:         getEnv("MAX_SANDBOX_MEMORY", "16g"),
		ArtifactMaxDownloadSize:  50 * 1024 * 1024,
		ArtifactRetentionDefault: getEnv("ARTIFACT_RETENTION_DEFAULT", "720h"),
		SessionRetention:         getEnv("SESSION_RETENTION", "720h"),
		PoolAcquireTimeout:       5 * time.Second,
		OrchestratorInternalURL:  getEnv("ORCHESTRATOR_INTERNAL_URL", "http://orchestrator:8080"),
		GitHubBaseURL:            getEnv("GITHUB_BASE_URL", "https://github.com"),
		GitHubAPIURL:             getEnv("GITHUB_API_URL", "https://api.github.com"),
		EgressProxyAddr:          getEnv("EGRESS_PROXY_ADDR", ":3128"),
		EgressProxyURL:           getEnv("EGRESS_PROXY_URL", "http://orchestrator:3128"),
		EgressDefaultAllow:       append([]string{"models.opencode.ai", "registry.npmjs.org"}, splitList(os.Getenv("EGRESS_DEFAULT_ALLOW"))...), // OpenCode needs its model catalogue and installs its provider package at first use
		SandboxMemory:            getEnv("SANDBOX_MEMORY", DefaultSandboxLimits.Memory),
		SandboxCPUs:              getEnv("SANDBOX_CPUS", DefaultSandboxLimits.CPUs),
		SandboxPidsLimit:         DefaultSandboxLimits.PidsLimit,

		GitHubRepoAllowlist: splitList(os.Getenv("GITHUB_REPO_ALLOWLIST")),
	}

	cfg.HostBindMounts, _ = strconv.ParseBool(os.Getenv("HOST_BIND_MOUNTS"))
	cfg.NotifyAllowPrivateWebhooks, _ = strconv.ParseBool(os.Getenv("NOTIFY_ALLOW_PRIVATE_WEBHOOKS"))

	if v := os.Getenv("SANDBOX_PIDS_LIMIT"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("SANDBOX_PIDS_LIMIT must be a positive integer")
		}
		cfg.SandboxPidsLimit = n
	}

	if v := os.Getenv("MAX_IDLE_TIMEOUT"); v != "" {
		d, err := parseMinutes(v)
		if err != nil || d < 0 {
			return nil, fmt.Errorf("MAX_IDLE_TIMEOUT must be minutes (e.g. 30) or a duration (e.g. 2h)")
		}
		if d == 0 {
			d = -1 // 0 turns idle keep-alive off
		}
		cfg.MaxIdleTimeout = d
	}

	cfg.WorkerCap = DefaultWorkerCap
	if v := os.Getenv("WORKSTREAM_WORKER_CAP"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("WORKSTREAM_WORKER_CAP must be a positive integer")
		}
		cfg.WorkerCap = n
	}

	if cfg.BaseDomain == "" {
		return nil, fmt.Errorf("BASE_DOMAIN is required")
	}
	if cfg.AdminPassword == "" {
		return nil, fmt.Errorf("ADMIN_PASSWORD is required (SHARED_PASSWORD is accepted as a fallback)")
	}
	if len(cfg.AdminPassword) < minPasswordLen {
		return nil, fmt.Errorf("ADMIN_PASSWORD must be at least %d characters", minPasswordLen)
	}
	if cfg.CredentialMasterKey != "" {
		if len(cfg.CredentialMasterKey) != 64 {
			return nil, fmt.Errorf("CREDENTIAL_MASTER_KEY must be 64 hex characters (32 bytes)")
		}
		if _, err := hex.DecodeString(cfg.CredentialMasterKey); err != nil {
			return nil, fmt.Errorf("CREDENTIAL_MASTER_KEY: invalid hex: %w", err)
		}
	}

	return cfg, nil
}

// parseMinutes reads a bare integer as minutes, anything else as a Go duration.
func parseMinutes(v string) (time.Duration, error) {
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
		return time.Duration(n) * time.Minute, nil
	}
	return time.ParseDuration(strings.TrimSpace(v))
}

func splitList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
