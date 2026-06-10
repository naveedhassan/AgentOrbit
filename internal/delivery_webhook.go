package internal

import (
	"bytes"
	"context"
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
		"execution_id":     ex.ID,
		"template_id":      ex.TemplateID,
		"state":            ex.State,
		"output":           string(output),
		"confidence":       ex.Confidence,
		"classification":   ex.Classification,
		"created_at":       ex.CreatedAt.Format(time.RFC3339),
		"completed_at":     formatTimePtr(ex.CompletedAt),
	}

	if len(ex.Artifacts) > 0 {
		payload["artifacts"] = ex.Artifacts
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal delivery payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", cfg.WebhookURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create delivery request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Execution-Id", ex.ID)

	for k, v := range cfg.WebhookHeaders {
		req.Header.Set(k, v)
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
