package internal

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Autonomy levels for a workstream.
const (
	AutonomyLow    = "low"
	AutonomyMedium = "medium"
	AutonomyHigh   = "high"
)

// WorkstreamSettings is the typed view of workstreams.settings. Later phases
// add fields; keys this struct does not know are preserved in the stored JSON.
type WorkstreamSettings struct {
	Autonomy  string `json:"autonomy"` // low | medium | high, default low
	WorkerCap int    `json:"worker_cap"`
	// Usage pricing (Phase 6). Prices are USD per 1M tokens by model name;
	// PriceModel names the model that agents in this workstream run (the
	// metrics table records tokens, not models). USD is computed, never stored.
	Prices     map[string]ModelPrice `json:"prices,omitempty"`
	PriceModel string                `json:"price_model,omitempty"`
	// BudgetUSD blocks start_worker once spend reaches it; 0 means no budget.
	BudgetUSD float64 `json:"budget_usd,omitempty"`
	// Notifications (Phase 8): enabled channels, level and the signed webhook.
	Notifications NotifySettings `json:"notifications"`
	// PR policy (Phase 11).
	PRAutoFix  PRAutoFix     `json:"pr_auto_fix"`
	MaxOpenPRs int           `json:"max_open_prs"` // 0 = no limit; extra PRs open as drafts
	AutoMerge  AutoMergeConf `json:"auto_merge"`
	// AgentAllow lists the model, skill and MCP overrides start_worker may
	// request (Phase 13). Empty (the default) allows no override.
	AgentAllow AgentAllow `json:"agent_allow"`
	// HostLabels restricts this workstream's sandboxes to hosts whose labels
	// include every pair (Phase 17). Empty means any host.
	HostLabels map[string]string `json:"host_labels,omitempty"`
}

// PRAutoFix chooses which PR problems are sent back to the owning worker, and
// how many times per PR (UpdateLimit) before the lead takes over.
type PRAutoFix struct {
	CI          bool `json:"ci"`
	Comments    bool `json:"comments"`
	Conflicts   bool `json:"conflicts"`
	UpdateLimit int  `json:"update_limit"`
}

// AutoMergeConf allows merging small approved green PRs without a human click.
// It only takes effect at high autonomy (AutoMergeEligible).
type AutoMergeConf struct {
	Enabled  bool `json:"enabled"`
	MaxFiles int  `json:"max_files"`
}

// ModelPrice is USD per 1M input and output tokens.
type ModelPrice struct {
	In  float64 `json:"in"`
	Out float64 `json:"out"`
}

func defaultSettings() WorkstreamSettings {
	return WorkstreamSettings{Autonomy: AutonomyLow, WorkerCap: DefaultWorkerCap,
		PRAutoFix: PRAutoFix{CI: true, Comments: true, Conflicts: true, UpdateLimit: 3},
		AutoMerge: AutoMergeConf{MaxFiles: 5}}
}

func validAutonomy(a string) bool {
	return a == AutonomyLow || a == AutonomyMedium || a == AutonomyHigh
}

func (s *Store) rawSettings(wsID string) (map[string]any, error) {
	var raw string
	if err := s.db.QueryRow(`SELECT settings FROM workstreams WHERE id = ?`, wsID).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrWorkstreamNotFound
		}
		return nil, err
	}
	m := map[string]any{}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return nil, fmt.Errorf("workstream settings: %w", err)
		}
	}
	return m, nil
}

func settingsFromMap(m map[string]any) (WorkstreamSettings, error) {
	st := defaultSettings()
	b, err := json.Marshal(m)
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return st, fmt.Errorf("%w: %v", ErrInvalidWorkstream, err)
	}
	if !validAutonomy(st.Autonomy) {
		return st, fmt.Errorf("%w: autonomy must be low, medium or high", ErrInvalidWorkstream)
	}
	if st.WorkerCap < 1 {
		return st, fmt.Errorf("%w: worker_cap must be at least 1", ErrInvalidWorkstream)
	}
	if err := st.Notifications.validate(); err != nil {
		return st, fmt.Errorf("%w: %v", ErrInvalidWorkstream, err)
	}
	if st.PRAutoFix.UpdateLimit < 0 {
		return st, fmt.Errorf("%w: pr_auto_fix.update_limit must not be negative", ErrInvalidWorkstream)
	}
	if st.MaxOpenPRs < 0 {
		return st, fmt.Errorf("%w: max_open_prs must not be negative", ErrInvalidWorkstream)
	}
	if st.AutoMerge.MaxFiles < 1 {
		return st, fmt.Errorf("%w: auto_merge.max_files must be at least 1", ErrInvalidWorkstream)
	}
	if err := st.AgentAllow.validate(); err != nil {
		return st, fmt.Errorf("%w: %v", ErrInvalidWorkstream, err)
	}
	if err := validateHostLabels(st.HostLabels); err != nil {
		return st, fmt.Errorf("%w: host_labels: %v", ErrInvalidWorkstream, err)
	}
	if st.BudgetUSD < 0 {
		return st, fmt.Errorf("%w: budget_usd must not be negative", ErrInvalidWorkstream)
	}
	for model, p := range st.Prices {
		if strings.TrimSpace(model) == "" || p.In < 0 || p.Out < 0 {
			return st, fmt.Errorf("%w: prices need a model name and non-negative in/out", ErrInvalidWorkstream)
		}
	}
	return st, nil
}

// GetSettings returns the workstream's settings with defaults filled in.
func (s *Store) GetSettings(wsID string) (WorkstreamSettings, error) {
	m, err := s.rawSettings(wsID)
	if err != nil {
		return defaultSettings(), err
	}
	return settingsFromMap(m)
}

// PatchSettings merges patch into the stored settings (null deletes a key).
// Unknown keys are kept. The merged result must validate.
func (s *Store) PatchSettings(wsID string, patch map[string]any) error {
	m, err := s.rawSettings(wsID)
	if err != nil {
		return err
	}
	for k, v := range patch {
		switch {
		case v == nil:
			delete(m, k)
		case k == "notifications":
			m[k] = mergeNotifications(m[k], v)
		default:
			m[k] = v
		}
	}
	st, err := settingsFromMap(m)
	if err != nil {
		return err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if _, err = s.db.Exec(`UPDATE workstreams SET settings = ?, updated_at = ? WHERE id = ?`,
		string(b), now().Format(timeFormat), wsID); err != nil {
		return err
	}
	if _, touched := patch["worker_cap"]; touched {
		// The scheduler reads the worker_cap column, not the settings JSON, so
		// a changed cap must reach both or it has no effect.
		_, err = s.db.Exec(`UPDATE workstreams SET worker_cap = ? WHERE id = ?`, st.WorkerCap, wsID)
	}
	return err
}

// mergeNotifications merges a notifications patch one level deep into the
// stored object, so changing the level does not wipe the webhook secret. An
// absent or empty webhook_secret keeps the stored one; an explicit null clears
// it. The view-only webhook_secret_set is never stored.
func mergeNotifications(stored, patch any) any {
	p, ok := patch.(map[string]any)
	if !ok {
		return patch // invalid shape: let validation report it
	}
	out := map[string]any{}
	if old, ok := stored.(map[string]any); ok {
		for k, v := range old {
			out[k] = v
		}
	}
	for k, v := range p {
		switch {
		case v == nil:
			delete(out, k)
		case k == "webhook_secret" && v == "":
			// keep the stored secret
		default:
			out[k] = v
		}
	}
	delete(out, "webhook_secret_set")
	return out
}

// UpdateWorkstreamMeta sets the title and/or pinned flag when non-nil.
func (s *Store) UpdateWorkstreamMeta(wsID string, title *string, pinned *bool) error {
	if title != nil {
		if _, err := s.db.Exec(`UPDATE workstreams SET title = ?, updated_at = ? WHERE id = ?`,
			*title, now().Format(timeFormat), wsID); err != nil {
			return err
		}
	}
	if pinned != nil {
		p := 0
		if *pinned {
			p = 1
		}
		if _, err := s.db.Exec(`UPDATE workstreams SET pinned = ?, updated_at = ? WHERE id = ?`,
			p, now().Format(timeFormat), wsID); err != nil {
			return err
		}
	}
	return nil
}

// UpdateWorkstream applies a PATCH for a workstream u may access.
func (w *WorkstreamManager) UpdateWorkstream(u *User, id string, title *string, pinned *bool, settings map[string]any) (*Workstream, error) {
	ws, err := w.Get(u, id)
	if err != nil {
		return nil, err
	}
	if title != nil {
		t := strings.TrimSpace(*title)
		if t == "" {
			return nil, fmt.Errorf("%w: title is required", ErrInvalidWorkstream)
		}
		title = &t
	}
	if len(settings) > 0 {
		if err := w.store.PatchSettings(ws.ID, settings); err != nil {
			return nil, err
		}
	}
	if err := w.store.UpdateWorkstreamMeta(ws.ID, title, pinned); err != nil {
		return nil, err
	}
	w.publish(ws.ID, WorkstreamChange{Kind: "workstream", ID: ws.ID})
	return w.store.GetWorkstream(ws.ID)
}

// SetStateFor changes state for a workstream u may access; only active,
// paused and archived are allowed from the API.
func (w *WorkstreamManager) SetStateFor(u *User, id, state string) (*Workstream, error) {
	ws, err := w.Get(u, id)
	if err != nil {
		return nil, err
	}
	switch state {
	case WorkstreamActive, WorkstreamPaused, WorkstreamArchived:
	default:
		return nil, fmt.Errorf("%w: state must be active, paused or archived", ErrInvalidWorkstream)
	}
	// A failed workstream has no lead to resume: Retry starts one.
	if ws.State == WorkstreamFailed && state != WorkstreamArchived {
		return nil, fmt.Errorf("%w: the lead failed; use Retry to start a new one", ErrInvalidWorkstream)
	}
	if err := w.SetState(ws.ID, state); err != nil {
		return nil, err
	}
	return w.store.GetWorkstream(ws.ID)
}
