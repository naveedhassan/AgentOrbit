package internal

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type Verifier interface {
	Verify(source string, body []byte, signature string) error
}

type HMACVerifier struct {
	secrets map[string][]byte
}

func NewHMACVerifier(secrets map[string][]byte) *HMACVerifier {
	return &HMACVerifier{secrets: secrets}
}

func (v *HMACVerifier) Verify(source string, body []byte, signature string) error {
	if v.secrets == nil {
		return fmt.Errorf("no secrets configured")
	}
	secret, ok := v.secrets[source]
	if !ok {
		return fmt.Errorf("no secret for source: %s", source)
	}
	// The prefix names the algorithm: sha1= is HMAC-SHA1 (GitHub's legacy
	// X-Hub-Signature), sha256= or a bare hex digest is HMAC-SHA256.
	newHash := sha256.New
	sig := signature
	switch {
	case strings.HasPrefix(signature, "sha1="):
		newHash, sig = sha1.New, strings.TrimPrefix(signature, "sha1=")
	case strings.HasPrefix(signature, "sha256="):
		sig = strings.TrimPrefix(signature, "sha256=")
	}
	got, err := hex.DecodeString(sig)
	if err != nil {
		return fmt.Errorf("invalid signature format: %w", err)
	}
	mac := hmac.New(newHash, secret)
	mac.Write(body)
	if !hmac.Equal(got, mac.Sum(nil)) { // constant time
		return fmt.Errorf("signature mismatch")
	}
	return nil
}

type DBTrigger struct {
	ID              string    `json:"id"`
	Source          string    `json:"source"`
	TemplateID      string    `json:"template_id"`
	EventFilter     string    `json:"event_filter"`
	WebhookSecret   []byte    `json:"-"`
	ParamExtractors string    `json:"param_extractors"`
	CronExpr        string    `json:"cron_expr"`
	Enabled         bool      `json:"enabled"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// githubPRIgnoredOnce logs once per process that unauthenticated PR webhooks are skipped.
var githubPRIgnoredOnce sync.Once

type WebhookHandler struct {
	store       *Store
	orch        *Orchestrator
	registry    *TemplateRegistry
	mu          sync.RWMutex
	verifiers   map[string]Verifier
	secretKey   []byte
	prs         *PRTracker         // GitHub PR state; nil leaves source github on the generic path
	workstreams *WorkstreamManager // webhook automations; nil disables them
}

// SetWorkstreams lets generic deliveries fire workstream webhook automations.
func (h *WebhookHandler) SetWorkstreams(w *WorkstreamManager) {
	h.mu.Lock()
	h.workstreams = w
	h.mu.Unlock()
}

func NewWebhookHandler(store *Store, orch *Orchestrator, registry *TemplateRegistry) *WebhookHandler {
	return &WebhookHandler{
		store:     store,
		orch:      orch,
		registry:  registry,
		verifiers: make(map[string]Verifier),
	}
}

// SetPRTracker routes GitHub pull request deliveries (source "github") to the
// PR state tracker.
func (h *WebhookHandler) SetPRTracker(t *PRTracker) {
	h.mu.Lock()
	h.prs = t
	h.mu.Unlock()
}

func (h *WebhookHandler) RegisterVerifier(source string, v Verifier) {
	h.mu.Lock()
	h.verifiers[source] = v
	h.mu.Unlock()
}

// SetSecretKey sets the key (the credential master key) that encrypts webhook
// secrets at rest.
func (h *WebhookHandler) SetSecretKey(key []byte) {
	h.mu.Lock()
	h.secretKey = key
	h.mu.Unlock()
}

// SealSecret encrypts a webhook secret for storage in triggers.webhook_secret.
func (h *WebhookHandler) SealSecret(secret []byte) ([]byte, error) {
	h.mu.RLock()
	key := h.secretKey
	h.mu.RUnlock()
	if len(key) == 0 {
		return nil, fmt.Errorf("CREDENTIAL_MASTER_KEY is not configured; webhook secrets cannot be stored")
	}
	return EncryptToken(secret, key)
}

// LoadSecrets re-registers an HMAC verifier for every stored trigger secret.
// Sources whose secret cannot be decrypted get no verifier and are refused by
// verifySignature.
func (h *WebhookHandler) LoadSecrets() error {
	h.mu.RLock()
	key := h.secretKey
	h.mu.RUnlock()
	triggers, err := h.store.ListTriggers()
	if err != nil {
		return err
	}
	// ListTriggers is newest first; the newest secret per source wins, as it
	// did when registered at creation time.
	secrets := make(map[string][]byte)
	for _, t := range triggers {
		if len(t.WebhookSecret) == 0 {
			continue
		}
		if _, done := secrets[t.Source]; done {
			continue
		}
		plain, err := DecryptToken(t.WebhookSecret, key)
		if err != nil {
			log.Printf("webhook: trigger %s secret cannot be decrypted, source %q will refuse requests: %v", t.ID, t.Source, err)
			secrets[t.Source] = nil
			continue
		}
		secrets[t.Source] = plain
	}
	for source, secret := range secrets {
		if secret == nil {
			continue
		}
		h.RegisterVerifier(source, NewHMACVerifier(map[string][]byte{source: secret}))
	}
	return nil
}

func (h *WebhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 2 || parts[0] != "hooks" {
		http.NotFound(w, r)
		return
	}
	source := parts[1]

	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSONError(w, "Failed to read body", http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	// The source-wide verifier (template trigger secrets) does not gate workstream
	// webhook automations: each checks its own secret. A delivery that fails it
	// may only reach them, never the PR stream or template triggers.
	sigErr := h.verifySignature(source, body, r)
	eventType := h.extractEventType(source, r)

	h.mu.RLock()
	wsm := h.workstreams
	prs := h.prs
	_, hasVerifier := h.verifiers[source]
	h.mu.RUnlock()

	if sigErr != nil {
		fired, duplicate := 0, 0
		if wsm != nil {
			fired, _, duplicate = wsm.FireWebhookAutomations(source, eventType, body, r.Header)
		}
		if fired > 0 || duplicate > 0 {
			writeJSON(w, http.StatusOK, map[string]any{"automations_fired": fired, "duplicate": duplicate})
			return
		}
		writeJSONError(w, "Signature verification failed", http.StatusUnauthorized)
		return
	}

	if source == "github" && prs != nil {
		// PR state is only refreshed for deliveries that were actually
		// authenticated, which needs a configured github secret.
		if !hasVerifier {
			githubPRIgnoredOnce.Do(func() {
				log.Printf("webhook: github pull request deliveries are ignored until a github webhook secret is configured (the poller still updates PRs)")
			})
		}
		if h.serveGitHubPR(w, r, prs, body, hasVerifier) {
			return
		}
	}

	eventID := h.extractEventID(source, r)

	// Workstream webhook automations see the delivery after the PR stream
	// (above) and before the template triggers.
	fired, rejected, duplicate := 0, 0, 0
	if wsm != nil {
		fired, rejected, duplicate = wsm.FireWebhookAutomations(source, eventType, body, r.Header)
	}

	tmpl := h.resolveTemplate(source, eventType)
	if tmpl == nil && (fired > 0 || duplicate > 0) {
		// A repeat is answered 200 like the first delivery, so the sender
		// stops retrying it.
		writeJSON(w, http.StatusOK, map[string]any{"automations_fired": fired, "duplicate": duplicate})
		return
	}
	if tmpl == nil && rejected > 0 {
		// Automations listen on this source but the delivery was not signed
		// with any of their secrets.
		writeJSONError(w, "Signature verification failed", http.StatusUnauthorized)
		return
	}
	if tmpl == nil {
		writeJSONError(w, fmt.Sprintf("no template for source=%s event=%s", source, eventType), http.StatusNotFound)
		return
	}

	trigger := h.findTriggerConfig(tmpl, source, eventType)

	params := h.extractParams(body, trigger)

	ex := &Execution{
		ID:            uuid.New().String(),
		EventID:       eventID,
		TriggerType:   "webhook",
		TriggerSource: source,
		TemplateID:    tmpl.ID,
		State:         StateReceived,
		Attempt:       1,
		MaxAttempts:   3,
		Params:        params,
		RawEvent:      body,
		CreatedAt:     now(),
		UpdatedAt:     now(),
	}

	if err := h.orch.SubmitExecution(ex); err != nil {
		if err == ErrDuplicateEventID {
			existing, _ := h.store.GetByState(StateReceived, "event_id = ?", eventID)
			if len(existing) > 0 {
				writeJSON(w, http.StatusOK, map[string]interface{}{
					"execution_id": existing[0].ID,
					"state":        existing[0].State,
					"duplicate":    true,
				})
				return
			}
			writeJSONError(w, "Duplicate event", http.StatusConflict)
			return
		}
		log.Printf("webhook: create execution: %v", err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"execution_id": ex.ID,
		"state":        ex.State,
	})
}

func (h *WebhookHandler) verifySignature(source string, body []byte, r *http.Request) error {
	h.mu.RLock()
	verifier, ok := h.verifiers[source]
	h.mu.RUnlock()
	if !ok {
		// No verifier is only acceptable if no trigger for this source has a
		// secret; otherwise a lost verifier would silently open the endpoint.
		triggers, err := h.store.ListTriggersBySource(source)
		if err != nil {
			return fmt.Errorf("check source secrets: %w", err)
		}
		for _, t := range triggers {
			if len(t.WebhookSecret) > 0 {
				return fmt.Errorf("source %s has a secret but no verifier", source)
			}
		}
		return nil
	}

	sigHeader := r.Header.Get("X-" + titleCase(source) + "-Webhook-Signature")
	if sigHeader == "" {
		sigHeader = r.Header.Get("X-Hub-Signature-256")
	}
	if sigHeader == "" {
		sigHeader = r.Header.Get("X-Hub-Signature")
	}
	if sigHeader == "" {
		return fmt.Errorf("no signature header found")
	}

	return verifier.Verify(source, body, sigHeader)
}

func (h *WebhookHandler) extractEventID(source string, r *http.Request) string {
	genericHeader := "X-" + titleCase(source) + "-Webhook-Id"
	if id := r.Header.Get(genericHeader); id != "" {
		return id
	}
	if id := r.Header.Get("X-GitHub-Delivery"); id != "" {
		return id
	}
	if id := r.Header.Get("X-Zendesk-Webhook-Id"); id != "" {
		return id
	}
	return uuid.New().String()
}

func (h *WebhookHandler) extractEventType(source string, r *http.Request) string {
	genericHeader := "X-" + titleCase(source) + "-Webhook-Event"
	if et := r.Header.Get(genericHeader); et != "" {
		return et
	}
	if et := r.Header.Get("X-GitHub-Event"); et != "" {
		return et
	}
	if et := r.Header.Get("X-Zendesk-Webhook-Event"); et != "" {
		return et
	}
	if et := r.Header.Get("X-Event-Name"); et != "" {
		return et
	}
	return "default"
}

func (h *WebhookHandler) resolveTemplate(source string, eventType string) *AgentTemplate {
	tmpl := h.registry.Resolve(source, eventType)
	if tmpl != nil {
		return tmpl
	}

	triggers, err := h.store.ListTriggersBySource(source)
	if err != nil || len(triggers) == 0 {
		return nil
	}
	for _, t := range triggers {
		if !t.Enabled {
			continue
		}
		if t.EventFilter != "" {
			var events []string
			if json.Unmarshal([]byte(t.EventFilter), &events) == nil {
				match := false
				for _, e := range events {
					if e == eventType || e == "*" {
						match = true
						break
					}
				}
				if !match {
					continue
				}
			}
		}
		return h.registry.Get(t.TemplateID)
	}
	return nil
}

func (h *WebhookHandler) findTriggerConfig(tmpl *AgentTemplate, source, eventType string) *TriggerConfig {
	for i := range tmpl.Triggers {
		t := &tmpl.Triggers[i]
		if t.Source != source {
			continue
		}
		if len(t.EventFilter) == 0 {
			return t
		}
		for _, e := range t.EventFilter {
			if e == eventType || e == "*" {
				return t
			}
		}
	}
	return nil
}

func (h *WebhookHandler) extractParams(payload []byte, trigger *TriggerConfig) json.RawMessage {
	if trigger == nil || len(trigger.ParamExtractors) == 0 {
		return nil
	}

	var data interface{}
	if err := json.Unmarshal(payload, &data); err != nil {
		return nil
	}

	result := make(map[string]interface{})
	for param, path := range trigger.ParamExtractors {
		value := resolveJSONPath(data, path)
		if value != nil {
			result[param] = value
		}
	}

	if len(result) == 0 {
		return nil
	}

	raw, _ := json.Marshal(result)
	return raw
}

func resolveJSONPath(data interface{}, path string) interface{} {
	path = strings.TrimPrefix(path, "$.")
	parts := strings.Split(path, ".")
	current := data
	for _, part := range parts {
		m, ok := current.(map[string]interface{})
		if !ok {
			return nil
		}
		current, ok = m[part]
		if !ok {
			return nil
		}
	}
	return current
}

func titleCase(s string) string {
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func (s *Store) CreateTrigger(t *DBTrigger) error {
	_, err := s.db.Exec(
		`INSERT INTO triggers (id, source, template_id, event_filter, webhook_secret, param_extractors, cron_expr, enabled, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Source, t.TemplateID, t.EventFilter, t.WebhookSecret,
		t.ParamExtractors, t.CronExpr, boolToInt(t.Enabled),
		t.CreatedAt.Format(timeFormat), t.UpdatedAt.Format(timeFormat),
	)
	return err
}

func (s *Store) GetTrigger(id string) (*DBTrigger, error) {
	t := &DBTrigger{}
	var eventFilter, paramExtractors, cronExpr string
	var enabled int
	var createdAt, updatedAt string
	err := s.db.QueryRow(
		`SELECT id, source, template_id, event_filter, webhook_secret, param_extractors, cron_expr, enabled, created_at, updated_at
		 FROM triggers WHERE id = ?`, id,
	).Scan(&t.ID, &t.Source, &t.TemplateID, &eventFilter, &t.WebhookSecret,
		&paramExtractors, &cronExpr, &enabled, &createdAt, &updatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t.EventFilter = eventFilter
	t.ParamExtractors = paramExtractors
	t.CronExpr = cronExpr
	t.Enabled = enabled == 1
	t.CreatedAt = parseTime(createdAt)
	t.UpdatedAt = parseTime(updatedAt)
	return t, nil
}

func (s *Store) ListTriggers() ([]*DBTrigger, error) {
	rows, err := s.db.Query(
		`SELECT id, source, template_id, event_filter, webhook_secret, param_extractors, cron_expr, enabled, created_at, updated_at
		 FROM triggers ORDER BY created_at DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []*DBTrigger
	for rows.Next() {
		t := &DBTrigger{}
		var eventFilter, paramExtractors, cronExpr string
		var enabled int
		var createdAt, updatedAt string
		if err := rows.Scan(&t.ID, &t.Source, &t.TemplateID, &eventFilter, &t.WebhookSecret,
			&paramExtractors, &cronExpr, &enabled, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		t.EventFilter = eventFilter
		t.ParamExtractors = paramExtractors
		t.CronExpr = cronExpr
		t.Enabled = enabled == 1
		t.CreatedAt = parseTime(createdAt)
		t.UpdatedAt = parseTime(updatedAt)
		result = append(result, t)
	}
	return result, rows.Err()
}

func (s *Store) ListTriggersBySource(source string) ([]*DBTrigger, error) {
	rows, err := s.db.Query(
		`SELECT id, source, template_id, event_filter, webhook_secret, param_extractors, cron_expr, enabled, created_at, updated_at
		 FROM triggers WHERE source = ? ORDER BY created_at DESC`, source,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []*DBTrigger
	for rows.Next() {
		t := &DBTrigger{}
		var eventFilter, paramExtractors, cronExpr string
		var enabled int
		var createdAt, updatedAt string
		if err := rows.Scan(&t.ID, &t.Source, &t.TemplateID, &eventFilter, &t.WebhookSecret,
			&paramExtractors, &cronExpr, &enabled, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		t.EventFilter = eventFilter
		t.ParamExtractors = paramExtractors
		t.CronExpr = cronExpr
		t.Enabled = enabled == 1
		t.CreatedAt = parseTime(createdAt)
		t.UpdatedAt = parseTime(updatedAt)
		result = append(result, t)
	}
	return result, rows.Err()
}

func (s *Store) ListTriggersByTemplate(templateID string) ([]*DBTrigger, error) {
	rows, err := s.db.Query(
		`SELECT id, source, template_id, event_filter, webhook_secret, param_extractors, cron_expr, enabled, created_at, updated_at
		 FROM triggers WHERE template_id = ? ORDER BY created_at DESC`, templateID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []*DBTrigger
	for rows.Next() {
		t := &DBTrigger{}
		var eventFilter, paramExtractors, cronExpr string
		var enabled int
		var createdAt, updatedAt string
		if err := rows.Scan(&t.ID, &t.Source, &t.TemplateID, &eventFilter, &t.WebhookSecret,
			&paramExtractors, &cronExpr, &enabled, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		t.EventFilter = eventFilter
		t.ParamExtractors = paramExtractors
		t.CronExpr = cronExpr
		t.Enabled = enabled == 1
		t.CreatedAt = parseTime(createdAt)
		t.UpdatedAt = parseTime(updatedAt)
		result = append(result, t)
	}
	return result, rows.Err()
}

func (s *Store) UpdateTrigger(t *DBTrigger) error {
	_, err := s.db.Exec(
		`UPDATE triggers SET
			source = ?, template_id = ?, event_filter = ?, webhook_secret = ?,
			param_extractors = ?, cron_expr = ?, enabled = ?, updated_at = ?
		 WHERE id = ?`,
		t.Source, t.TemplateID, t.EventFilter, t.WebhookSecret,
		t.ParamExtractors, t.CronExpr, boolToInt(t.Enabled),
		t.UpdatedAt.Format(timeFormat), t.ID,
	)
	return err
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// serveGitHubPR handles ping and PR-state deliveries for source "github" and
// reports whether it answered. Other event types fall through to the generic
// trigger path. State-changing deliveries need authenticated=true (a github
// verifier is configured and the signature matched); a ping is harmless.
func (h *WebhookHandler) serveGitHubPR(w http.ResponseWriter, r *http.Request, prs *PRTracker, body []byte, authenticated bool) bool {
	event := r.Header.Get("X-GitHub-Event")
	if event == "ping" {
		writeJSON(w, http.StatusOK, map[string]any{"pong": true})
		return true
	}
	if !authenticated {
		return false // no github secret: an unsigned body must not drive PR state
	}
	switch event {
	case "pull_request", "pull_request_review", "check_suite", "check_run", "status":
	default:
		return false
	}
	var p struct {
		Number     int    `json:"number"`
		SHA        string `json:"sha"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		PullRequest struct {
			Number int `json:"number"`
		} `json:"pull_request"`
		CheckSuite struct {
			PullRequests []struct {
				Number int `json:"number"`
			} `json:"pull_requests"`
		} `json:"check_suite"`
		CheckRun struct {
			HeadSHA      string `json:"head_sha"`
			PullRequests []struct {
				Number int `json:"number"`
			} `json:"pull_requests"`
		} `json:"check_run"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		writeJSONError(w, "Invalid JSON", http.StatusBadRequest)
		return true
	}
	var nums []int
	add := func(n int) {
		if n > 0 {
			nums = append(nums, n)
		}
	}
	add(p.PullRequest.Number)
	if p.PullRequest.Number == 0 {
		add(p.Number)
	}
	for _, x := range p.CheckSuite.PullRequests {
		add(x.Number)
	}
	for _, x := range p.CheckRun.PullRequests {
		add(x.Number)
	}
	n, err := prs.HandleWebhook(r.Context(), p.Repository.FullName, nums, p.SHA)
	if err != nil {
		log.Printf("webhook: github %s: %v", event, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return true
	}
	writeJSON(w, http.StatusOK, map[string]any{"handled": n > 0, "refreshed": n})
	return true
}
