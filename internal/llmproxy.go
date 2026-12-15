package internal

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"
)

type LLMProxy struct {
	store       *Store
	registry    *TemplateRegistry
	cfg         *Config
	rateLimiter *RateLimiter
	keyRings    map[string]*KeyRing
}

type RateLimiter struct {
	buckets map[string]*tokenBucket
	mu      sync.Mutex
}

type tokenBucket struct {
	tokens     float64
	capacity   float64
	refillRate float64
	lastRefill time.Time
}

type KeyRing struct {
	keys     []string
	current  int
	degraded map[int]time.Time
	mu       sync.Mutex
	cooldown time.Duration
}

func NewLLMProxy(store *Store, registry *TemplateRegistry, cfg *Config) *LLMProxy {
	p := &LLMProxy{
		store:       store,
		registry:    registry,
		cfg:         cfg,
		rateLimiter: NewRateLimiter(),
		keyRings:    make(map[string]*KeyRing),
	}

	if cfg.OpenRouterAPIKey != "" {
		ring := &KeyRing{
			keys:     []string{cfg.OpenRouterAPIKey},
			degraded: make(map[int]time.Time),
			cooldown: 5 * time.Minute,
		}
		p.keyRings["openrouter"] = ring
	}

	return p
}

func NewRateLimiter() *RateLimiter {
	return &RateLimiter{
		buckets: make(map[string]*tokenBucket),
	}
}

func (rl *RateLimiter) getBucket(templateID string, rpd, burst int) *tokenBucket {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if b, ok := rl.buckets[templateID]; ok {
		return b
	}

	cap := float64(burst)
	if cap <= 0 {
		cap = float64(rpd)
		if cap <= 0 {
			cap = 60
		}
	}

	refillRate := float64(rpd) / 86400.0
	if rpd <= 0 {
		refillRate = math.MaxFloat64
		cap = math.MaxFloat64
	}

	b := &tokenBucket{
		tokens:     cap,
		capacity:   cap,
		refillRate: refillRate,
		lastRefill: time.Now(),
	}
	rl.buckets[templateID] = b
	return b
}

func (b *tokenBucket) allow() bool {
	now := time.Now()
	elapsed := now.Sub(b.lastRefill).Seconds()
	b.tokens = math.Min(b.capacity, b.tokens+elapsed*b.refillRate)
	b.lastRefill = now
	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	return false
}

func (k *KeyRing) Next() (string, int, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.keys) == 0 {
		return "", 0, false
	}
	start := k.current
	for {
		idx := k.current
		key := k.keys[idx]
		if until, degraded := k.degraded[idx]; !degraded || time.Now().After(until) {
			delete(k.degraded, idx)
			k.current = (idx + 1) % len(k.keys)
			return key, idx, true
		}
		k.current = (k.current + 1) % len(k.keys)
		if k.current == start {
			break
		}
	}
	return "", 0, false
}

func (k *KeyRing) Degrade(idx int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.degraded[idx] = time.Now().Add(k.cooldown)
}

func (p *LLMProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sb, err := p.store.ResolveSandboxFromRequest(r)
	if err != nil || sb == nil {
		log.Printf("llm proxy: resolve sandbox: %v", err)
		writeJSONError(w, "sandbox resolution failed", http.StatusBadGateway)
		return
	}

	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if subtle.ConstantTimeCompare([]byte(token), []byte(LLMProxyToken(sb.Password))) != 1 {
		log.Printf("llm proxy: rejected request from sandbox %s: bad token", sb.ID)
		writeJSONError(w, "invalid sandbox token", http.StatusUnauthorized)
		return
	}

	tmpl := p.registry.Get(sb.TemplateID)
	if tmpl == nil {
		log.Printf("llm proxy: template %s not found", sb.TemplateID)
		writeJSONError(w, "template not found", http.StatusBadGateway)
		return
	}

	llmCfg := tmpl.LLMConfig
	if llmCfg == nil {
		llmCfg = &LLMConfig{
			Provider: "openrouter",
			RateLimit: &RateLimitConfig{
				RPD:   10000,
				Burst: 100,
			},
		}
	}

	rpd := 10000
	burst := 100
	if llmCfg.RateLimit != nil {
		if llmCfg.RateLimit.RPD > 0 {
			rpd = llmCfg.RateLimit.RPD
		}
		if llmCfg.RateLimit.Burst > 0 {
			burst = llmCfg.RateLimit.Burst
		}
	}

	bucket := p.rateLimiter.getBucket(sb.TemplateID, rpd, burst)
	if !bucket.allow() {
		log.Printf("llm proxy: rate limit exceeded for template %s", sb.TemplateID)
		writeJSONError(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}

	ringName := llmCfg.Provider
	if ringName == "" {
		ringName = "openrouter"
	}

	ring, ok := p.keyRings[ringName]
	if !ok {
		ring, ok = p.keyRings["openrouter"]
	}
	if !ok || ring == nil {
		log.Printf("llm proxy: no key ring for provider %s", ringName)
		writeJSONError(w, "no API keys configured", http.StatusBadGateway)
		return
	}

	key, keyIdx, ok := ring.Next()
	if !ok {
		log.Printf("llm proxy: all keys degraded for provider %s", ringName)
		writeJSONError(w, "all API keys degraded", http.StatusServiceUnavailable)
		return
	}

	targetURL, err := url.Parse(p.cfg.LLMProviderBaseURL)
	if err != nil {
		log.Printf("llm proxy: invalid provider URL: %v", err)
		writeJSONError(w, "invalid provider URL", http.StatusInternalServerError)
		return
	}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			suffix := strings.TrimPrefix(pr.In.URL.Path, "/llm-proxy")
			pathParts := strings.SplitN(suffix, "/", 3)
			upstreamPath := targetURL.Path
			if len(pathParts) >= 3 {
				upstreamPath = strings.TrimRight(targetURL.Path, "/") + "/" + pathParts[2]
			}
			pr.Out.URL = &url.URL{
				Scheme:   targetURL.Scheme,
				Host:     targetURL.Host,
				Path:     upstreamPath,
				RawQuery: pr.In.URL.RawQuery,
			}
			pr.Out.Host = targetURL.Host
			pr.Out.Header.Set("Authorization", "Bearer "+key)
		},
		ModifyResponse: func(resp *http.Response) error {
			return p.handleResponse(resp, sb.ID, sb.TemplateID, keyIdx, ring)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("llm proxy: upstream error: %v", err)
			writeJSONError(w, "upstream error", http.StatusBadGateway)
		},
	}

	proxy.ServeHTTP(w, r)
}

func (p *LLMProxy) handleResponse(resp *http.Response, sandboxID, templateID string, keyIdx int, ring *KeyRing) error {
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusUnauthorized {
		if ring != nil {
			ring.Degrade(keyIdx)
		}
	}

	if resp.StatusCode != http.StatusOK {
		p.trackRequest(sandboxID, templateID)
		return nil
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response body: %w", err)
	}
	resp.Body.Close()

	var promptTokens, completionTokens int
	estimated := false

	ct := resp.Header.Get("Content-Type")
	if strings.Contains(ct, "application/json") {
		var usageResp struct {
			Usage *struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(body, &usageResp) == nil && usageResp.Usage != nil && (usageResp.Usage.PromptTokens > 0 || usageResp.Usage.CompletionTokens > 0) {
			promptTokens = usageResp.Usage.PromptTokens
			completionTokens = usageResp.Usage.CompletionTokens
		}
	}

	if promptTokens == 0 && completionTokens == 0 {
		estimated = true
		totalChars := len(body)
		estimatedTokens := totalChars / 4
		if estimatedTokens < 1 {
			estimatedTokens = 1
		}
		promptTokens = estimatedTokens / 3
		if promptTokens < 1 {
			promptTokens = 1
		}
		completionTokens = estimatedTokens - promptTokens
	}

	execID := p.resolveExecutionID(sandboxID)
	p.trackUsage(execID, templateID, promptTokens, completionTokens, estimated)

	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", fmt.Sprintf("%d", len(body)))
	return nil
}

func (p *LLMProxy) trackUsage(executionID, templateID string, promptTokens, completionTokens int, estimated bool) {
	now := now().Format(timeFormat)

	suffix := ""
	if estimated {
		suffix = "_estimated"
	}

	p.store.db.Exec(
		`INSERT INTO metrics (execution_id, template_id, metric_name, metric_value, recorded_at) VALUES (?, ?, ?, ?, ?)`,
		executionID, templateID, "llm_tokens_prompt"+suffix, float64(promptTokens), now,
	)
	p.store.db.Exec(
		`INSERT INTO metrics (execution_id, template_id, metric_name, metric_value, recorded_at) VALUES (?, ?, ?, ?, ?)`,
		executionID, templateID, "llm_tokens_completion"+suffix, float64(completionTokens), now,
	)
}

func (p *LLMProxy) trackRequest(sandboxID, templateID string) {
	now := now().Format(timeFormat)
	execID := p.resolveExecutionID(sandboxID)
	p.store.db.Exec(
		`INSERT INTO metrics (execution_id, template_id, metric_name, metric_value, recorded_at) VALUES (?, ?, ?, ?, ?)`,
		execID, templateID, "llm_requests", 1, now,
	)
}

func (p *LLMProxy) resolveExecutionID(sandboxID string) string {
	var execID string
	err := p.store.db.QueryRow(
		`SELECT id FROM executions WHERE sandbox_id = ? AND state NOT IN ('completed', 'failed', 'rejected', 'dead_letter') LIMIT 1`,
		sandboxID,
	).Scan(&execID)
	if err != nil {
		return ""
	}
	return execID
}
