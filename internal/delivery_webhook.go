package internal

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

type WebhookAdapter struct {
	client *http.Client
}

func NewWebhookAdapter() *WebhookAdapter {
	return &WebhookAdapter{
		client: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

func (a *WebhookAdapter) Name() string {
	return "webhook"
}

func (a *WebhookAdapter) Deliver(ctx context.Context, ex *Execution, output json.RawMessage) error {
	if ex.Template == nil || ex.Template.Delivery == nil {
		return fmt.Errorf("no delivery config for execution %s", ex.ID)
	}

	cfg := ex.Template.Delivery
	if cfg.WebhookURL == "" {
		return fmt.Errorf("no webhook URL configured for execution %s", ex.ID)
	}

	payload := map[string]interface{}{
		"execution_id":   ex.ID,
		"template_id":    ex.TemplateID,
		"state":          ex.State,
		"output":         string(output),
		"confidence":     ex.Confidence,
		"classification": ex.Classification,
		"created_at":     ex.CreatedAt.Format(time.RFC3339),
		"completed_at":   formatTimePtr(ex.CompletedAt),
	}

	if len(ex.Artifacts) > 0 {
		payload["artifacts"] = ex.Artifacts
	}

	return a.post(ctx, cfg.WebhookURL, payload, map[string]string{"X-Execution-Id": ex.ID}, "", cfg.WebhookHeaders)
}

// post sends v as JSON to url. Extra headers (maps) are applied in order, so
// template-configured headers win. A non-empty secret adds
// X-Signature-256: sha256=<hex HMAC-SHA256 of the body>; the secret is never
// part of an error.
func (a *WebhookAdapter) post(ctx context.Context, url string, v any, headers map[string]string, secret string, more ...map[string]string) error {
	body, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal delivery payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create delivery request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, m := range more {
		for k, v := range m {
			req.Header.Set(k, v)
		}
	}
	if secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		req.Header.Set("X-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}

	resp, err := a.client.Do(req)
	if err != nil {
		return fmt.Errorf("delivery request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}

	respBody, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("delivery returned status %d: %s", resp.StatusCode, string(respBody))
}
