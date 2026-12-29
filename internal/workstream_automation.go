package internal

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
)

// Workstream automations: rows owned by a workstream that message the lead (or
// one of its agents) on a schedule, on a GitHub PR change, or on a generic
// webhook. They are separate from the template triggers (scheduler.go,
// webhook.go), which stay as they are.

// EventAutomation is the inbox kind written when an automation fires.
const EventAutomation = "automation_fired"

// NotifyAutomation asks the human to approve an automation the lead proposed.
const NotifyAutomation = "automation_approval"

// Automation trigger types and targets.
const (
	TriggerCron    = "cron"
	TriggerGitHub  = "github"
	TriggerWebhook = "webhook"

	TargetLead      = "lead"
	TargetExecution = "execution"
)

// maxAutomationsPerWorkstream bounds what the lead can create.
const maxAutomationsPerWorkstream = 50

// Automation is one workstream automation.
//
// Filter keys by trigger type (all optional, values compared as strings):
//
//	github:  state, checks, review_state, mergeable, task_id (against the new PR snapshot)
//	webhook: source (the /hooks/<source> path segment, required), event (the event header)
type Automation struct {
	ID                string            `json:"id"`
	WorkstreamID      string            `json:"workstream_id"`
	Name              string            `json:"name"`
	TriggerType       string            `json:"trigger_type"`
	CronExpr          string            `json:"cron_expr"`
	TZ                string            `json:"tz"`
	Filter            map[string]string `json:"filter"`
	Target            string            `json:"target"`
	TargetExecutionID string            `json:"target_execution_id,omitempty"`
	MessageTemplate   string            `json:"message_template"`
	Enabled           bool              `json:"enabled"`
	Approved          bool              `json:"approved"`
	// WebhookSecret is the HMAC key a webhook automation's deliveries must be
	// signed with. It is stored, never returned; NewSecret carries it once, in
	// the response to the human who created or rotated it.
	WebhookSecret    string    `json:"-"`
	WebhookSecretSet bool      `json:"webhook_secret_set"`
	NewSecret        string    `json:"webhook_secret,omitempty"`
	LastFiredAt      time.Time `json:"last_fired_at"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// Validate checks the fields that must hold before a row is stored.
func (a *Automation) Validate() error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrInvalidWorkstream, fmt.Sprintf(format, args...))
	}
	if strings.TrimSpace(a.Name) == "" {
		return bad("name is required")
	}
	if strings.TrimSpace(a.MessageTemplate) == "" {
		return bad("message_template is required")
	}
	switch a.Target {
	case TargetLead:
	case TargetExecution:
		if a.TargetExecutionID == "" {
			return bad("target_execution_id is required when target is execution")
		}
	default:
		return bad("target must be lead or execution")
	}
	switch a.TriggerType {
	case TriggerCron:
		if _, err := ParseAutomationSchedule(a.CronExpr, a.TZ); err != nil {
			return bad("%v", err)
		}
	case TriggerGitHub:
	case TriggerWebhook:
		if strings.TrimSpace(a.Filter["source"]) == "" {
			return bad("a webhook automation needs filter.source")
		}
	default:
		return bad("trigger_type must be cron, github or webhook")
	}
	return nil
}

// ParseAutomationSchedule parses a standard 5-field cron expression in the
// named IANA time zone (empty means UTC). Descriptors such as @daily work.
func ParseAutomationSchedule(expr, tz string) (cron.Schedule, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return nil, errors.New("cron_expr is required")
	}
	if strings.HasPrefix(expr, "CRON_TZ=") || strings.HasPrefix(expr, "TZ=") {
		return nil, errors.New("put the time zone in tz, not in cron_expr")
	}
	if tz == "" {
		tz = "UTC"
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return nil, fmt.Errorf("unknown time zone %q", tz)
	}
	sched, err := cron.ParseStandard("CRON_TZ=" + tz + " " + expr)
	if err != nil {
		return nil, fmt.Errorf("invalid cron_expr: %v", err)
	}
	return sched, nil
}

// NextFires returns the next n fire times after from.
func NextFires(expr, tz string, from time.Time, n int) ([]time.Time, error) {
	sched, err := ParseAutomationSchedule(expr, tz)
	if err != nil {
		return nil, err
	}
	var out []time.Time
	t := from
	for i := 0; i < n; i++ {
		t = sched.Next(t)
		if t.IsZero() {
			break
		}
		out = append(out, t)
	}
	return out, nil
}

// ---- store ----

const automationCols = `id, workstream_id, name, trigger_type, cron_expr, tz, filter, target, target_execution_id,
	message_template, enabled, approved, last_fired_at, created_at, updated_at, webhook_secret`

func (s *Store) migrateAutomations() error {
	_, err := s.db.Exec(`
	CREATE TABLE IF NOT EXISTS automations (
		id                  TEXT PRIMARY KEY,
		workstream_id       TEXT NOT NULL REFERENCES workstreams(id) ON DELETE CASCADE,
		name                TEXT NOT NULL,
		trigger_type        TEXT NOT NULL,
		cron_expr           TEXT NOT NULL DEFAULT '',
		tz                  TEXT NOT NULL DEFAULT 'UTC',
		filter              TEXT NOT NULL DEFAULT '{}',
		target              TEXT NOT NULL DEFAULT 'lead',
		target_execution_id TEXT NOT NULL DEFAULT '',
		message_template    TEXT NOT NULL DEFAULT '',
		enabled             INTEGER NOT NULL DEFAULT 1,
		approved            INTEGER NOT NULL DEFAULT 0,
		last_fired_at       TEXT NOT NULL DEFAULT '',
		created_at          TEXT NOT NULL,
		updated_at          TEXT NOT NULL,
		webhook_secret      TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS idx_automations_ws ON automations(workstream_id);`)
	if err != nil {
		return fmt.Errorf("automations table: %w", err)
	}
	var n int
	s.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('automations') WHERE name='webhook_secret'").Scan(&n)
	if n == 0 {
		if _, err := s.db.Exec("ALTER TABLE automations ADD COLUMN webhook_secret TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("automations.webhook_secret: %w", err)
		}
	}
	// Signed webhook bodies each automation has fired on recently, so a
	// redelivered or replayed body fires it once (see claimAutomationDelivery).
	if _, err := s.db.Exec(`
	CREATE TABLE IF NOT EXISTS automation_deliveries (
		automation_id TEXT NOT NULL REFERENCES automations(id) ON DELETE CASCADE,
		digest        TEXT NOT NULL,
		seen_at       TEXT NOT NULL,
		PRIMARY KEY (automation_id, digest)
	)`); err != nil {
		return fmt.Errorf("automation_deliveries table: %w", err)
	}
	return nil
}

// webhookReplayWindow is how long a signed body is remembered per automation.
// The signature covers only the body (no timestamp, and delivery-ID headers
// are not signed), so the body itself is what identifies a delivery.
const webhookReplayWindow = 24 * time.Hour

// claimAutomationDelivery records that automation id is firing on a body with
// this digest. It reports false when the same body already fired it within
// webhookReplayWindow: a sender's retry or a replay of a captured request.
func (s *Store) claimAutomationDelivery(id, digest string, now time.Time) (bool, error) {
	cutoff := now.Add(-webhookReplayWindow).UTC().Format(timeFormat)
	if _, err := s.db.Exec(`DELETE FROM automation_deliveries WHERE automation_id = ? AND seen_at < ?`, id, cutoff); err != nil {
		return false, err
	}
	res, err := s.db.Exec(`INSERT OR IGNORE INTO automation_deliveries (automation_id, digest, seen_at) VALUES (?, ?, ?)`,
		id, digest, now.UTC().Format(timeFormat))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// releaseAutomationDelivery forgets a claim whose fire failed, so the
// sender's retry can fire it.
func (s *Store) releaseAutomationDelivery(id, digest string) {
	if _, err := s.db.Exec(`DELETE FROM automation_deliveries WHERE automation_id = ? AND digest = ?`, id, digest); err != nil {
		log.Printf("automation %s: release delivery: %v", id, err)
	}
}

// sealedSecretPrefix marks a secret stored encrypted (EncryptToken, base64).
// A value without it is plain text: a row from before secrets were sealed,
// or one written without a master key.
const sealedSecretPrefix = "v1:"

// SetSecretKey sets the credential master key that seals automation webhook
// secrets at rest, and seals any stored as plain text.
func (s *Store) SetSecretKey(key []byte) error {
	s.secretKey = key
	if len(key) == 0 {
		return nil
	}
	rows, err := s.db.Query(`SELECT id, webhook_secret FROM automations WHERE webhook_secret != '' AND webhook_secret NOT LIKE ?`, sealedSecretPrefix+"%")
	if err != nil {
		return err
	}
	plain := map[string]string{}
	for rows.Next() {
		var id, secret string
		if err := rows.Scan(&id, &secret); err != nil {
			rows.Close()
			return err
		}
		plain[id] = secret
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for id, secret := range plain {
		sealed, err := s.sealSecret(secret)
		if err != nil {
			return err
		}
		if _, err := s.db.Exec(`UPDATE automations SET webhook_secret = ? WHERE id = ?`, sealed, id); err != nil {
			return err
		}
	}
	if len(plain) > 0 {
		log.Printf("automations: sealed %d webhook secrets stored as plain text", len(plain))
	}
	return nil
}

// sealSecret encrypts secret for storage, or returns it as is without a key.
func (s *Store) sealSecret(secret string) (string, error) {
	if secret == "" || len(s.secretKey) == 0 {
		return secret, nil
	}
	ct, err := EncryptToken([]byte(secret), s.secretKey)
	if err != nil {
		return "", err
	}
	return sealedSecretPrefix + base64.StdEncoding.EncodeToString(ct), nil
}

// openSecret reverses sealSecret. A sealed value that cannot be opened (no
// key, or another key) yields "", so its automation never verifies.
func (s *Store) openSecret(stored string) string {
	if !strings.HasPrefix(stored, sealedSecretPrefix) {
		return stored
	}
	ct, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, sealedSecretPrefix))
	if err != nil || len(s.secretKey) == 0 {
		return ""
	}
	plain, err := DecryptToken(ct, s.secretKey)
	if err != nil {
		return ""
	}
	return string(plain)
}

// scanAutomation reads a row; the store opens its sealed secret.
func (s *Store) scanAutomation(sc interface{ Scan(...any) error }) (*Automation, error) {
	a, err := scanAutomationRow(sc)
	if err != nil {
		return nil, err
	}
	a.WebhookSecret = s.openSecret(a.WebhookSecret)
	return a, nil
}

func scanAutomationRow(sc interface{ Scan(...any) error }) (*Automation, error) {
	a := &Automation{}
	var filter, fired, created, updated string
	var enabled, approved int
	if err := sc.Scan(&a.ID, &a.WorkstreamID, &a.Name, &a.TriggerType, &a.CronExpr, &a.TZ, &filter, &a.Target,
		&a.TargetExecutionID, &a.MessageTemplate, &enabled, &approved, &fired, &created, &updated, &a.WebhookSecret); err != nil {
		return nil, err
	}
	a.WebhookSecretSet = a.WebhookSecret != ""
	a.Filter = map[string]string{}
	json.Unmarshal([]byte(filter), &a.Filter)
	if a.Filter == nil {
		a.Filter = map[string]string{}
	}
	a.Enabled, a.Approved = enabled != 0, approved != 0
	if fired != "" {
		a.LastFiredAt = parseTime(fired)
	}
	a.CreatedAt, a.UpdatedAt = parseTime(created), parseTime(updated)
	return a, nil
}

func (s *Store) InsertAutomation(a *Automation) error {
	filter, _ := json.Marshal(a.Filter)
	secret, err := s.sealSecret(a.WebhookSecret)
	if err != nil {
		return fmt.Errorf("seal webhook secret: %w", err)
	}
	_, err = s.db.Exec(`INSERT INTO automations (`+automationCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		a.ID, a.WorkstreamID, a.Name, a.TriggerType, a.CronExpr, a.TZ, string(filter), a.Target, a.TargetExecutionID,
		a.MessageTemplate, boolToInt(a.Enabled), boolToInt(a.Approved), "",
		a.CreatedAt.Format(timeFormat), a.UpdatedAt.Format(timeFormat), secret)
	return err
}

// SetAutomationSecret replaces a webhook automation's signing secret.
func (s *Store) SetAutomationSecret(wsID, id, secret string) error {
	sealed, err := s.sealSecret(secret)
	if err != nil {
		return fmt.Errorf("seal webhook secret: %w", err)
	}
	_, err = s.db.Exec(`UPDATE automations SET webhook_secret=? WHERE workstream_id=? AND id=?`, sealed, wsID, id)
	return err
}

// GetAutomation returns nil when absent in that workstream.
func (s *Store) GetAutomation(wsID, id string) (*Automation, error) {
	a, err := s.scanAutomation(s.db.QueryRow(`SELECT `+automationCols+` FROM automations WHERE workstream_id = ? AND id = ?`, wsID, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return a, err
}

func (s *Store) queryAutomations(where string, args ...any) ([]*Automation, error) {
	rows, err := s.db.Query(`SELECT `+automationCols+` FROM automations `+where+` ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Automation
	for rows.Next() {
		a, err := s.scanAutomation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) ListAutomations(wsID string) ([]*Automation, error) {
	return s.queryAutomations(`WHERE workstream_id = ?`, wsID)
}

// ListAutomationsByTrigger returns every automation of a trigger type (all
// workstreams) that is enabled and approved: the only ones that may fire.
func (s *Store) ListFirableAutomations(triggerType string) ([]*Automation, error) {
	return s.queryAutomations(`WHERE trigger_type = ? AND enabled = 1 AND approved = 1`, triggerType)
}

func (s *Store) UpdateAutomation(a *Automation) error {
	filter, _ := json.Marshal(a.Filter)
	_, err := s.db.Exec(`UPDATE automations SET name=?, trigger_type=?, cron_expr=?, tz=?, filter=?, target=?,
		target_execution_id=?, message_template=?, enabled=?, approved=?, updated_at=? WHERE workstream_id=? AND id=?`,
		a.Name, a.TriggerType, a.CronExpr, a.TZ, string(filter), a.Target, a.TargetExecutionID, a.MessageTemplate,
		boolToInt(a.Enabled), boolToInt(a.Approved), a.UpdatedAt.Format(timeFormat), a.WorkstreamID, a.ID)
	return err
}

func (s *Store) MarkAutomationFired(id string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE automations SET last_fired_at = ? WHERE id = ?`, at.Format(timeFormat), id)
	return err
}

func (s *Store) DeleteAutomation(wsID, id string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM automations WHERE workstream_id = ? AND id = ?`, wsID, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ---- manager ----

var (
	ErrAutomationNotFound = errors.New("automation not found")
	// ErrAutomationUnapproved is returned when an unapproved automation is asked to fire.
	ErrAutomationUnapproved = errors.New("automation is not approved")
)

// AutomationInput is the settable part of an automation.
type AutomationInput struct {
	Name              string
	TriggerType       string
	CronExpr          string
	TZ                string
	Filter            map[string]string
	Target            string
	TargetExecutionID string
	MessageTemplate   string
}

// CreateAutomation stores an automation. A human creator (approved true)
// makes it live at once; the lead's automations are approved only at high
// autonomy, otherwise the human is notified and must approve.
func (w *WorkstreamManager) CreateAutomation(wsID string, in AutomationInput, byHuman bool) (*Automation, error) {
	if in.Target == "" {
		in.Target = TargetLead
	}
	if in.TZ == "" {
		in.TZ = "UTC"
	}
	if in.Filter == nil {
		in.Filter = map[string]string{}
	}
	now := w.clock.Now().UTC()
	a := &Automation{ID: uuid.New().String(), WorkstreamID: wsID, Name: strings.TrimSpace(in.Name), TriggerType: in.TriggerType,
		CronExpr: strings.TrimSpace(in.CronExpr), TZ: in.TZ, Filter: in.Filter, Target: in.Target,
		TargetExecutionID: in.TargetExecutionID, MessageTemplate: in.MessageTemplate, Enabled: true,
		CreatedAt: now, UpdatedAt: now}
	if a.TriggerType != TriggerCron {
		a.CronExpr = ""
	}
	if err := a.Validate(); err != nil {
		return nil, err
	}
	if err := w.checkAutomationTarget(a); err != nil {
		return nil, err
	}
	if a.TriggerType == TriggerWebhook {
		secret, err := newAutomationSecret()
		if err != nil {
			return nil, err
		}
		a.WebhookSecret, a.WebhookSecretSet, a.NewSecret = secret, true, secret
	}
	existing, err := w.store.ListAutomations(wsID)
	if err != nil {
		return nil, err
	}
	if len(existing) >= maxAutomationsPerWorkstream {
		return nil, fmt.Errorf("%w: at most %d automations per workstream", ErrInvalidWorkstream, maxAutomationsPerWorkstream)
	}
	if byHuman {
		a.Approved = true
	} else {
		st, err := w.store.GetSettings(wsID)
		if err != nil {
			return nil, err
		}
		a.Approved = st.Autonomy == AutonomyHigh
	}
	if err := w.store.InsertAutomation(a); err != nil {
		return nil, err
	}
	w.publish(wsID, WorkstreamChange{Kind: "automations", ID: a.ID})
	if !a.Approved {
		w.notify(wsID, NotifyAutomation, "Automation needs approval: "+a.Name, automationBrief(a), "")
	}
	return a, nil
}

func automationBrief(a *Automation) string {
	when := a.CronExpr + " " + a.TZ
	if a.TriggerType != TriggerCron {
		when = a.TriggerType + " trigger"
	}
	return fmt.Sprintf("%s (%s): %s", a.Name, when, a.MessageTemplate)
}

// checkAutomationTarget makes sure a target execution belongs to the workstream.
func (w *WorkstreamManager) checkAutomationTarget(a *Automation) error {
	if a.Target != TargetExecution {
		a.TargetExecutionID = ""
		return nil
	}
	if _, wsID := w.store.ExecutionRoleWorkstream(a.TargetExecutionID); wsID != a.WorkstreamID {
		return fmt.Errorf("%w: target_execution_id is not an agent of this workstream", ErrInvalidWorkstream)
	}
	return nil
}

// AutomationPatch is a partial update; nil fields are unchanged.
type AutomationPatch struct {
	Name            *string
	CronExpr        *string
	TZ              *string
	Filter          map[string]string
	Target          *string
	TargetExecution *string
	MessageTemplate *string
	Enabled         *bool
}

// UpdateAutomation applies a human edit. Changing what fires (schedule,
// filter, target or message) does not revoke approval: only humans edit.
func (w *WorkstreamManager) UpdateAutomation(wsID, id string, p AutomationPatch) (*Automation, error) {
	a, err := w.store.GetAutomation(wsID, id)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, ErrAutomationNotFound
	}
	if p.Name != nil {
		a.Name = strings.TrimSpace(*p.Name)
	}
	if p.CronExpr != nil {
		a.CronExpr = strings.TrimSpace(*p.CronExpr)
	}
	if p.TZ != nil {
		a.TZ = *p.TZ
	}
	if p.Filter != nil {
		a.Filter = p.Filter
	}
	if p.Target != nil {
		a.Target = *p.Target
	}
	if p.TargetExecution != nil {
		a.TargetExecutionID = *p.TargetExecution
	}
	if p.MessageTemplate != nil {
		a.MessageTemplate = *p.MessageTemplate
	}
	if p.Enabled != nil {
		a.Enabled = *p.Enabled
	}
	if err := a.Validate(); err != nil {
		return nil, err
	}
	if err := w.checkAutomationTarget(a); err != nil {
		return nil, err
	}
	a.UpdatedAt = w.clock.Now().UTC()
	if err := w.store.UpdateAutomation(a); err != nil {
		return nil, err
	}
	w.publish(wsID, WorkstreamChange{Kind: "automations", ID: id})
	return a, nil
}

// ApproveAutomation is the human approval of a proposed automation.
func (w *WorkstreamManager) ApproveAutomation(wsID, id string) (*Automation, error) {
	a, err := w.store.GetAutomation(wsID, id)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, ErrAutomationNotFound
	}
	a.Approved = true
	a.UpdatedAt = w.clock.Now().UTC()
	if err := w.store.UpdateAutomation(a); err != nil {
		return nil, err
	}
	w.publish(wsID, WorkstreamChange{Kind: "automations", ID: id})
	return a, nil
}

func (w *WorkstreamManager) DeleteAutomation(wsID, id string) error {
	ok, err := w.store.DeleteAutomation(wsID, id)
	if err != nil {
		return err
	}
	if !ok {
		return ErrAutomationNotFound
	}
	w.publish(wsID, WorkstreamChange{Kind: "automations", ID: id})
	return nil
}

// automationVars are the placeholders a message template may use.
type automationVars map[string]string

func renderAutomation(tmpl string, a *Automation, at time.Time, extra automationVars) string {
	loc, err := time.LoadLocation(a.TZ)
	if err != nil {
		loc = time.UTC
	}
	pairs := []string{"{{name}}", a.Name, "{{time}}", at.In(loc).Format("2006-01-02 15:04 MST"), "{{trigger}}", a.TriggerType}
	for k, v := range extra {
		pairs = append(pairs, "{{"+k+"}}", v)
	}
	return strings.NewReplacer(pairs...).Replace(tmpl)
}

// FireAutomation delivers the automation's message: an automation_fired event
// to the lead's inbox, or a message to a completed target agent (falling back
// to the lead when that agent cannot take one). Unapproved automations never
// fire, whatever the caller.
func (w *WorkstreamManager) FireAutomation(a *Automation, extra automationVars) error {
	if !a.Approved {
		return ErrAutomationUnapproved
	}
	ws, err := w.store.GetWorkstream(a.WorkstreamID)
	if err != nil {
		return err
	}
	if ws == nil || ws.State == WorkstreamArchived {
		return ErrWorkstreamNotFound
	}
	at := w.clock.Now().UTC()
	text := renderAutomation(a.MessageTemplate, a, at, extra)
	summary := fmt.Sprintf("%s: %s", a.Name, text)
	if a.Target == TargetExecution {
		if w.resumeAutomationTarget(a, text) {
			w.store.InsertActivity(Activity{WorkstreamID: a.WorkstreamID, ExecutionID: a.TargetExecutionID, Kind: ActivityEvent,
				Name: EventAutomation, Summary: truncateActivity(summary), CreatedAt: at})
			w.publish(a.WorkstreamID, WorkstreamChange{Kind: "activity"})
			w.store.MarkAutomationFired(a.ID, at)
			return nil
		}
		summary += " (target agent could not take a message, sent to the lead)"
	}
	if err := w.onEvent(a.WorkstreamID, EventAutomation, eventPayload{Summary: summary, Text: a.Name}); err != nil {
		return err
	}
	w.store.MarkAutomationFired(a.ID, at)
	return nil
}

// resumeAutomationTarget messages a completed agent with a saved session.
func (w *WorkstreamManager) resumeAutomationTarget(a *Automation, text string) bool {
	if w.resumer == nil {
		return false
	}
	ex, err := w.store.GetExecution(a.TargetExecutionID)
	if err != nil || ex == nil || ex.State != StateCompleted || ex.SessionPath == "" {
		return false
	}
	msg := fmt.Sprintf("Automation %q: %s", a.Name, text)
	go func() {
		if _, err := w.resumer.resumeExecution(context.Background(), ex, msg); err != nil {
			log.Printf("automation %s: resume %s: %v", a.ID, ex.ID, err)
		}
	}()
	return true
}

// FireGitHubAutomations runs the workstream's enabled, approved github
// automations whose filter matches the new PR snapshot. It runs on the
// pr_event stream, before the generic hook handler sees anything.
func (w *WorkstreamManager) FireGitHubAutomations(snap PRState, summary string) int {
	list, err := w.store.ListFirableAutomations(TriggerGitHub)
	if err != nil {
		log.Printf("automations: list github: %v", err)
		return 0
	}
	n := 0
	for _, a := range list {
		if a.WorkstreamID != snap.WorkstreamID || !matchPRFilter(a.Filter, snap) {
			continue
		}
		vars := automationVars{"pr": fmt.Sprint(snap.Number), "task": snap.TaskID, "state": string(snap.State),
			"checks": snap.Checks, "review": snap.ReviewState, "summary": summary, "event": EventPR}
		if err := w.FireAutomation(a, vars); err != nil {
			log.Printf("automation %s: %v", a.ID, err)
			continue
		}
		n++
	}
	return n
}

func matchPRFilter(f map[string]string, snap PRState) bool {
	for k, want := range f {
		if want == "" {
			continue
		}
		var got string
		switch k {
		case "state":
			got = string(snap.State)
		case "checks":
			got = snap.Checks
		case "review_state":
			got = snap.ReviewState
		case "mergeable":
			got = snap.Mergeable
		case "task_id":
			got = snap.TaskID
		default:
			continue
		}
		if got != want {
			return false
		}
	}
	return true
}

// newAutomationSecret returns a random 256-bit HMAC key, hex encoded.
func newAutomationSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// RotateAutomationSecret gives a webhook automation a new signing secret and
// returns it once. The old secret stops working at once.
func (w *WorkstreamManager) RotateAutomationSecret(wsID, id string) (*Automation, error) {
	a, err := w.store.GetAutomation(wsID, id)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, ErrAutomationNotFound
	}
	if a.TriggerType != TriggerWebhook {
		return nil, fmt.Errorf("%w: only webhook automations have a secret", ErrInvalidWorkstream)
	}
	secret, err := newAutomationSecret()
	if err != nil {
		return nil, err
	}
	if err := w.store.SetAutomationSecret(wsID, id, secret); err != nil {
		return nil, err
	}
	a.WebhookSecret, a.WebhookSecretSet, a.NewSecret = secret, true, secret
	w.publish(wsID, WorkstreamChange{Kind: "automations", ID: id})
	return a, nil
}

// webhookSignatureOK checks the delivery's HMAC (sha256=<hex>, or a bare hex
// digest) against the automation's secret. An automation with no secret
// (created before secrets existed) never accepts a delivery.
func webhookSignatureOK(secret, source string, body []byte, hdr http.Header) bool {
	if secret == "" {
		return false
	}
	sig := hdr.Get("X-Signature-256")
	if sig == "" {
		sig = hdr.Get("X-Hub-Signature-256")
	}
	if sig == "" {
		sig = hdr.Get("X-" + titleCase(source) + "-Webhook-Signature")
	}
	sig = strings.TrimPrefix(sig, "sha256=")
	got, err := hex.DecodeString(sig)
	if err != nil || len(got) == 0 {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

// webhookSummary describes a delivery for {{summary}}: a string "summary",
// "title", "message" or "action" field of a JSON object body, else the source
// and event.
func webhookSummary(source, event string, body []byte) string {
	var obj map[string]any
	if json.Unmarshal(body, &obj) == nil {
		for _, k := range []string{"summary", "title", "message", "action"} {
			if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
				return truncate(strings.TrimSpace(v), 300)
			}
		}
	}
	return source + " " + event
}

// FireWebhookAutomations runs webhook automations matching a /hooks/<source>
// delivery (event is the event header, "default" when absent). Each matching
// automation checks the delivery's signature against its own secret; those
// that fail are counted as rejected and do not fire.
func (w *WorkstreamManager) FireWebhookAutomations(source, event string, body []byte, hdr http.Header) (fired, rejected, duplicate int) {
	list, err := w.store.ListFirableAutomations(TriggerWebhook)
	if err != nil {
		log.Printf("automations: list webhook: %v", err)
		return 0, 0, 0
	}
	summary := webhookSummary(source, event, body)
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	for _, a := range list {
		if a.Filter["source"] != source {
			continue
		}
		if want := a.Filter["event"]; want != "" && want != "*" && want != event {
			continue
		}
		if !webhookSignatureOK(a.WebhookSecret, source, body, hdr) {
			rejected++
			continue
		}
		claimed, err := w.store.claimAutomationDelivery(a.ID, digest, w.clock.Now())
		if err != nil {
			log.Printf("automation %s: claim delivery: %v", a.ID, err)
			continue
		}
		if !claimed {
			log.Printf("automation %s: ignored a repeat of a delivery it already fired on", a.ID)
			duplicate++
			continue
		}
		if err := w.FireAutomation(a, automationVars{"source": source, "event": event, "summary": summary}); err != nil {
			log.Printf("automation %s: %v", a.ID, err)
			w.store.releaseAutomationDelivery(a.ID, digest)
			continue
		}
		fired++
	}
	return fired, rejected, duplicate
}

// ---- scheduler ----

// AutomationScheduler fires cron automations read from the automations
// table. The clock is injectable; Tick is the unit of work and Run just
// calls it on an interval. A schedule never backfills: an automation first
// seen at time T fires for fire times after T, and a missed stretch (restart)
// fires once at most.
type AutomationScheduler struct {
	ws       *WorkstreamManager
	clock    Clock
	interval time.Duration
	mu       sync.Mutex
	last     map[string]time.Time // automation id -> baseline for the next fire time
}

// DefaultAutomationTick is how often cron automations are checked.
const DefaultAutomationTick = 15 * time.Second

func NewAutomationScheduler(ws *WorkstreamManager, clock Clock, interval time.Duration) *AutomationScheduler {
	if clock == nil {
		clock = realClock{}
	}
	if interval <= 0 {
		interval = DefaultAutomationTick
	}
	return &AutomationScheduler{ws: ws, clock: clock, interval: interval, last: map[string]time.Time{}}
}

// Run ticks until ctx ends.
func (s *AutomationScheduler) Run(ctx context.Context) {
	for ctx.Err() == nil {
		s.Tick()
		select {
		case <-ctx.Done():
			return
		case <-s.clock.After(s.interval):
		}
	}
}

// Tick fires every enabled, approved cron automation whose next fire time
// (in its own time zone) has passed. It returns how many fired.
func (s *AutomationScheduler) Tick() int {
	list, err := s.ws.store.ListFirableAutomations(TriggerCron)
	if err != nil {
		log.Printf("automation scheduler: %v", err)
		return 0
	}
	now := s.clock.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	fired := 0
	for _, a := range list {
		seen[a.ID] = true
		base, ok := s.last[a.ID]
		if !ok {
			// First sight (start, approval or re-enable): nothing before now fires.
			s.last[a.ID] = now
			if a.LastFiredAt.After(now) {
				s.last[a.ID] = a.LastFiredAt
			}
			continue
		}
		sched, err := ParseAutomationSchedule(a.CronExpr, a.TZ)
		if err != nil {
			log.Printf("automation %s: %v", a.ID, err)
			continue
		}
		next := sched.Next(base)
		if next.IsZero() || next.After(now) {
			continue
		}
		s.last[a.ID] = now
		if err := s.ws.FireAutomation(a, automationVars{"event": "cron"}); err != nil {
			log.Printf("automation %s: %v", a.ID, err)
			continue
		}
		fired++
	}
	// Automations that stopped being firable restart from "now" if they return.
	for id := range s.last {
		if !seen[id] {
			delete(s.last, id)
		}
	}
	return fired
}
