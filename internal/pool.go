package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type PoolSandbox struct {
	ContainerID string
	SandboxID   string
	Subdomain   string
	Password    string
	TemplateID  string
	CreatedAt   time.Time
}

type TemplatePool struct {
	sandboxes []*PoolSandbox
	semaphore chan struct{}
	mu        sync.Mutex
	seq       int
}

type PoolManager struct {
	pools     map[string]*TemplatePool
	mu        sync.RWMutex
	store     *Store
	manager   ContainerRuntime
	templates *TemplateRegistry
	cfg       *Config
}

func NewPoolManager(store *Store, manager ContainerRuntime, templates *TemplateRegistry, cfg *Config) *PoolManager {
	return &PoolManager{
		pools:     make(map[string]*TemplatePool),
		store:     store,
		manager:   manager,
		templates: templates,
		cfg:       cfg,
	}
}

func (pm *PoolManager) InitPool(templateID string, poolSize int) error {
	if poolSize <= 0 {
		return fmt.Errorf("pool size must be > 0")
	}
	tmpl := pm.templates.Get(templateID)
	if tmpl == nil {
		return fmt.Errorf("template not found: %s", templateID)
	}

	pool := &TemplatePool{
		sandboxes: make([]*PoolSandbox, 0, poolSize),
		semaphore: make(chan struct{}, poolSize),
	}

	pm.mu.Lock()
	pm.pools[templateID] = pool
	pm.mu.Unlock()

	for i := 0; i < poolSize; i++ {
		ps, err := pm.provisionPoolSandbox(templateID)
		if err != nil {
			pm.DrainPool(templateID)
			return fmt.Errorf("provision sandbox %d: %w", i, err)
		}
		pool.sandboxes = append(pool.sandboxes, ps)
		pool.semaphore <- struct{}{}
	}

	log.Printf("pool initialized for template %s with %d containers", templateID, poolSize)
	return nil
}

func (pm *PoolManager) provisionPoolSandbox(templateID string) (*PoolSandbox, error) {
	tmpl := pm.templates.Get(templateID)
	if tmpl == nil {
		return nil, fmt.Errorf("template not found: %s", templateID)
	}

	pm.mu.RLock()
	pool, ok := pm.pools[templateID]
	pm.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("pool not initialized for template: %s", templateID)
	}

	pool.mu.Lock()
	pool.seq++
	seq := pool.seq
	pool.mu.Unlock()

	containerName := fmt.Sprintf("pool-%s-%d", templateID, seq)
	sandboxID := uuid.New().String()[:8]
	password := uuid.New().String()

	if pm.manager.ContainerExists(containerName) {
		pm.manager.ForceRemoveContainer(containerName)
	}

	_, containerIP, err := pm.manager.CreateContainer(containerName, password, "", templateID, tmpl.DataSources)
	if err != nil {
		return nil, fmt.Errorf("create container: %w", err)
	}

	if err := pm.rewriteMCPURLs(containerName, templateID); err != nil {
		log.Printf("pool: mcp url rewrite for %s: %v", containerName, err)
	}

	subdomain := fmt.Sprintf("pool-%s-%d", templateID, seq)

	sb := &Sandbox{
		ID:          sandboxID,
		Subdomain:   subdomain,
		ContainerID: containerName,
		ContainerIP: containerIP,
		TemplateID:  templateID,
		Password:    password,
		Status:      "pooled",
		LastActive:  now(),
		CreatedAt:   now(),
	}
	if err := pm.store.CreateSandbox(sb); err != nil {
		pm.manager.StopContainer(containerName)
		return nil, fmt.Errorf("save sandbox: %w", err)
	}

	return &PoolSandbox{
		ContainerID: containerName,
		SandboxID:   sandboxID,
		Subdomain:   subdomain,
		Password:    password,
		TemplateID:  templateID,
		CreatedAt:   now(),
	}, nil
}

func (pm *PoolManager) rewriteMCPURLs(containerName, templateID string) error {
	tmpl := pm.templates.Get(templateID)
	if tmpl == nil {
		return nil
	}

	data, err := os.ReadFile(filepath.Join(tmpl.Path, "opencode.json"))
	if err != nil {
		return nil
	}

	var cfg map[string]json.RawMessage
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("parse opencode.json: %w", err)
	}

	rawServers, ok := cfg["mcp"]
	if !ok {
		return nil
	}
	var servers map[string]struct {
		Type string `json:"type"`
		URL  string `json:"url"`
	}
	if err := json.Unmarshal(rawServers, &servers); err != nil || len(servers) == 0 {
		return nil
	}

	proxyBase := "http://orchestrator:8080"
	for svc, srv := range servers {
		if srv.URL != "" {
			srv.URL = proxyBase + "/mcp-proxy/" + svc + "/sse"
			servers[svc] = srv
		}
	}

	rewritten, err := json.Marshal(servers)
	if err != nil {
		return fmt.Errorf("marshal mcpServers: %w", err)
	}
	cfg["mcp"] = json.RawMessage(rewritten)

	modified, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}

	if out, err := pm.manager.Exec(context.Background(), containerName,
		[]string{"sh", "-c", "cat > /home/agent/.config/opencode/opencode.json"},
		ExecOpts{Stdin: bytes.NewReader(modified)}); err != nil {
		return fmt.Errorf("docker exec: %s: %w", strings.TrimSpace(string(out)), err)
	}

	return nil
}

func (pm *PoolManager) Acquire(templateID string, executionID ...string) (*PoolSandbox, error) {
	pm.mu.RLock()
	pool, ok := pm.pools[templateID]
	pm.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("pool not initialized for template: %s", templateID)
	}

	timeout := pm.cfg.PoolAcquireTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}

	select {
	case <-pool.semaphore:
	case <-time.After(timeout):
		return nil, fmt.Errorf("pool acquire timeout for template %s after %v", templateID, timeout)
	}

	pool.mu.Lock()
	if len(pool.sandboxes) == 0 {
		pool.mu.Unlock()
		return nil, fmt.Errorf("pool exhausted for template %s", templateID)
	}
	ps := pool.sandboxes[len(pool.sandboxes)-1]
	pool.sandboxes = pool.sandboxes[:len(pool.sandboxes)-1]
	pool.mu.Unlock()

	if err := pm.store.UpdateSandboxStatus(ps.SandboxID, "running"); err != nil {
		log.Printf("pool: update sandbox status: %v", err)
	}

	go func() {
		repl, err := pm.provisionPoolSandbox(templateID)
		if err != nil {
			log.Printf("pool: replenish for %s failed: %v", templateID, err)
			return
		}
		pool.mu.Lock()
		pool.sandboxes = append(pool.sandboxes, repl)
		pool.mu.Unlock()
		pool.semaphore <- struct{}{}
	}()

	if len(executionID) > 0 && executionID[0] != "" {
		log.Printf("pool acquire for template %s (exec=%s): success", templateID, executionID[0])
	}

	return ps, nil
}

func (pm *PoolManager) Release(ps *PoolSandbox) {
	pm.mu.RLock()
	pool, ok := pm.pools[ps.TemplateID]
	pm.mu.RUnlock()
	if !ok {
		pm.manager.StopContainer(ps.ContainerID)
		pm.store.DeleteSandbox(ps.SandboxID)
		return
	}

	pool.mu.Lock()
	defer pool.mu.Unlock()

	if len(pool.sandboxes) < cap(pool.semaphore) {
		ps.CreatedAt = now()
		pool.sandboxes = append(pool.sandboxes, ps)
		pool.semaphore <- struct{}{}
		if err := pm.store.UpdateSandboxStatus(ps.SandboxID, "pooled"); err != nil {
			log.Printf("pool: update sandbox status: %v", err)
		}
	} else {
		pm.manager.StopContainer(ps.ContainerID)
		pm.store.DeleteSandbox(ps.SandboxID)
	}
}

func (pm *PoolManager) DrainPool(templateID string) {
	pm.mu.Lock()
	pool, ok := pm.pools[templateID]
	if !ok {
		pm.mu.Unlock()
		return
	}
	delete(pm.pools, templateID)
	pm.mu.Unlock()

	pool.mu.Lock()
	sandboxes := pool.sandboxes
	pool.sandboxes = nil
	pool.mu.Unlock()

	for _, ps := range sandboxes {
		pm.manager.StopContainer(ps.ContainerID)
		pm.store.DeleteSandbox(ps.SandboxID)
	}

	for {
		select {
		case <-pool.semaphore:
		default:
			return
		}
	}
}

func (pm *PoolManager) HealthCheck() {
	pm.mu.RLock()
	pools := make(map[string]*TemplatePool, len(pm.pools))
	for k, v := range pm.pools {
		pools[k] = v
	}
	pm.mu.RUnlock()

	for templateID, pool := range pools {
		pm.checkPool(templateID, pool)
	}
}

func (pm *PoolManager) checkPool(templateID string, pool *TemplatePool) {
	pool.mu.Lock()
	var live []*PoolSandbox
	for _, ps := range pool.sandboxes {
		if pm.manager.IsRunning(ps.ContainerID) {
			live = append(live, ps)
		} else {
			log.Printf("pool health: removing dead container %s for template %s", ps.ContainerID[:12], templateID)
			pm.store.DeleteSandbox(ps.SandboxID)
			select {
			case <-pool.semaphore:
			default:
			}
		}
	}
	dead := len(pool.sandboxes) - len(live)
	pool.sandboxes = live
	pool.mu.Unlock()

	for i := 0; i < dead; i++ {
		go func() {
			repl, err := pm.provisionPoolSandbox(templateID)
			if err != nil {
				log.Printf("pool health: replenish for %s failed: %v", templateID, err)
				return
			}
			pool.mu.Lock()
			pool.sandboxes = append(pool.sandboxes, repl)
			pool.mu.Unlock()
			pool.semaphore <- struct{}{}
		}()
	}
}

func (pm *PoolManager) StartHealthCheck() {
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			pm.HealthCheck()
		}
	}()
	log.Println("pool health check started (60s interval)")
}
