package internal

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// Notification kinds: something is waiting on the human.
const (
	NotifyAskUser  = "ask_user"
	NotifyAskLead  = "ask_lead" // ask_lead routed to the human (low autonomy)
	NotifyApproval = "approval" // tool approval gate
	NotifyPRReady  = "pr_ready" // written by the PR phases
)

// Channel names for NotifySettings.Channels.
const (
	ChannelInApp   = "in_app"
	ChannelWebhook = "webhook"
	ChannelEmail   = "email"
	ChannelSlack   = "slack"
)

// Notification levels: all kinds, only questions to the human, or nothing.
const (
	NotifyLevelAll       = "all"
	NotifyLevelQuestions = "questions"
	NotifyLevelNone      = "none"
)

// NotifySettings is the notifications part of the workstream settings.
// Email and Slack are accepted channel names but off by default and not
// implemented beyond the stub adapters.
type NotifySettings struct {
	Channels      []string `json:"channels,omitempty"` // default [in_app]
	Level         string   `json:"level,omitempty"`    // default all
	WebhookURL    string   `json:"webhook_url,omitempty"`
	WebhookSecret string   `json:"webhook_secret,omitempty"` // HMAC key; never logged, masked in API views
	// WebhookSecretSet is only filled in API views, where the secret is masked.
	WebhookSecretSet bool `json:"webhook_secret_set,omitempty"`
}

func (n NotifySettings) level() string {
	if n.Level == "" {
		return NotifyLevelAll
	}
	return n.Level
}

func (n NotifySettings) enabled(ch string) bool {
	if len(n.Channels) == 0 {
		return ch == ChannelInApp
	}
	for _, c := range n.Channels {
		if c == ch {
			return true
		}
	}
	return false
}

// allows reports whether the level lets a notification of kind through.
func (n NotifySettings) allows(kind string) bool {
	switch n.level() {
	case NotifyLevelNone:
		return false
	case NotifyLevelQuestions:
		return kind == NotifyAskUser || kind == NotifyAskLead
	}
	return true
}

func (n NotifySettings) validate() error {
	for _, c := range n.Channels {
		switch c {
		case ChannelInApp, ChannelWebhook, ChannelEmail, ChannelSlack:
		default:
			return fmt.Errorf("notifications.channels: unknown channel %q", c)
		}
	}
	switch n.level() {
	case NotifyLevelAll, NotifyLevelQuestions, NotifyLevelNone:
	default:
		return errors.New("notifications.level must be all, questions or none")
	}
	if n.WebhookURL != "" {
		if err := validateNotifyURL(n.WebhookURL); err != nil {
			return err
		}
	}
	return nil
}

// notifyAllowPrivate is NOTIFY_ALLOW_PRIVATE_WEBHOOKS: when true, the
// notification webhook may target loopback, private and link-local addresses.
// It is process-wide because settings validation has no config to hand.
var notifyAllowPrivate atomic.Bool

// validateNotifyURL accepts absolute http and https URLs whose host is not
// localhost or a literal loopback, private, link-local or unspecified address
// (unless NOTIFY_ALLOW_PRIVATE_WEBHOOKS is set). Hostnames that resolve to such
// addresses are refused at send time by the safe dialer.
func validateNotifyURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("notifications.webhook_url must be an absolute http or https URL")
	}
	if notifyAllowPrivate.Load() {
		return nil
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return errNotifyPrivate
	}
	if ip := net.ParseIP(host); ip != nil && blockedNotifyIP(ip) {
		return errNotifyPrivate
	}
	return nil
}

var errNotifyPrivate = errors.New("notifications.webhook_url must not point at a loopback, private or link-local address (set NOTIFY_ALLOW_PRIVATE_WEBHOOKS=true to allow it)")

// blockedNotifyIP reports loopback, private (RFC1918, fc00::/7), link-local
// (including 169.254.169.254), unspecified, shared-address and multicast targets.
func blockedNotifyIP(ip net.IP) bool {
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
		if ip4[0] == 0 || (ip4[0] == 100 && ip4[1]&0xc0 == 64) { // 0.0.0.0/8, 100.64.0.0/10
			return true
		}
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified()
}

// newNotifyHTTPClient is the client for notification webhooks. Its dialer
// checks the address actually being connected to (after DNS), so a hostname
// resolving to an internal address, a redirect, or DNS rebinding cannot reach
// one. Proxies are not used.
func newNotifyHTTPClient() *http.Client {
	d := &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(network, address string, _ syscall.RawConn) error {
			if notifyAllowPrivate.Load() {
				return nil
			}
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if ip := net.ParseIP(host); ip == nil || blockedNotifyIP(ip) {
				return errors.New("webhook target is a loopback, private or link-local address")
			}
			return nil
		},
	}
	return &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{DialContext: d.DialContext, TLSHandshakeTimeout: 10 * time.Second},
	}
}

// masked returns the settings safe to show in an API response.
func (n NotifySettings) masked() NotifySettings {
	n.WebhookSecretSet = n.WebhookSecret != ""
	n.WebhookSecret = ""
	return n
}

// Notification is one row of the notifications table.
type Notification struct {
	ID           int64      `json:"id"`
	WorkstreamID string     `json:"workstream_id"`
	Kind         string     `json:"kind"`
	Title        string     `json:"title"`
	Body         string     `json:"body"`
	ExecutionID  string     `json:"execution_id,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	AckedAt      *time.Time `json:"acked_at,omitempty"`
}

// NotifyChannel delivers one notification outward. In-app delivery is the
// notifications row plus the SSE change, handled by the manager; everything
// else sits behind this interface.
type NotifyChannel interface {
	Name() string
	Send(ctx context.Context, n Notification, cfg NotifySettings) error
}

// ErrChannelNotImplemented is returned by the Email and Slack stubs.
var ErrChannelNotImplemented = errors.New("notification channel not implemented")

type stubChannel struct{ name string }

func (c stubChannel) Name() string { return c.name }
func (c stubChannel) Send(context.Context, Notification, NotifySettings) error {
	return ErrChannelNotImplemented
}

// webhookChannel posts the notification as signed JSON through the
// WebhookAdapter that also serves execution delivery.
type webhookChannel struct{ adapter *WebhookAdapter }

func (c webhookChannel) Name() string { return ChannelWebhook }
func (c webhookChannel) Send(ctx context.Context, n Notification, cfg NotifySettings) error {
	if cfg.WebhookURL == "" {
		return errors.New("no notification webhook URL configured")
	}
	if err := validateNotifyURL(cfg.WebhookURL); err != nil {
		return err
	}
	return c.adapter.post(ctx, cfg.WebhookURL, n, map[string]string{"X-Notification-Id": fmt.Sprint(n.ID)}, cfg.WebhookSecret)
}

func defaultNotifyChannels() map[string]NotifyChannel {
	return map[string]NotifyChannel{
		ChannelWebhook: webhookChannel{&WebhookAdapter{client: newNotifyHTTPClient()}},
		ChannelEmail:   stubChannel{ChannelEmail},
		ChannelSlack:   stubChannel{ChannelSlack},
	}
}

// ---- store ----

func (s *Store) InsertNotification(n Notification) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO notifications (workstream_id, kind, title, body, execution_id, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		n.WorkstreamID, n.Kind, n.Title, n.Body, n.ExecutionID, n.CreatedAt.Format(timeFormat))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListNotifications returns the workstream's notifications, newest first.
func (s *Store) ListNotifications(wsID string, unackedOnly bool, limit int) ([]Notification, error) {
	q := `SELECT id, workstream_id, kind, title, body, execution_id, created_at, acked_at FROM notifications WHERE workstream_id = ?`
	if unackedOnly {
		q += ` AND acked_at IS NULL`
	}
	q += ` ORDER BY id DESC LIMIT ?`
	rows, err := s.db.Query(q, wsID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Notification{}
	for rows.Next() {
		var n Notification
		var created string
		var acked sql.NullString
		if err := rows.Scan(&n.ID, &n.WorkstreamID, &n.Kind, &n.Title, &n.Body, &n.ExecutionID, &created, &acked); err != nil {
			return nil, err
		}
		n.CreatedAt = parseTime(created)
		if acked.Valid {
			t := parseTime(acked.String)
			n.AckedAt = &t
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// AckNotifications acknowledges one notification (id > 0) or all of the
// workstream's; it returns how many rows changed.
func (s *Store) AckNotifications(wsID string, id int64, at time.Time) (int64, error) {
	q := `UPDATE notifications SET acked_at = ? WHERE workstream_id = ? AND acked_at IS NULL`
	args := []any{at.Format(timeFormat), wsID}
	if id > 0 {
		q += ` AND id = ?`
		args = append(args, id)
	}
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ---- manager ----

// notify records that something is waiting on the human and fans it out.
// Failures are logged, never returned: a broken channel must not fail the
// agent's tool call. Outbound channels run in the background.
func (w *WorkstreamManager) notify(wsID, kind, title, body, execID string) {
	st, err := w.store.GetSettings(wsID)
	if err != nil {
		log.Printf("notify %s: settings: %v", wsID, err)
		return
	}
	cfg := st.Notifications
	if !cfg.allows(kind) {
		return
	}
	n := Notification{WorkstreamID: wsID, Kind: kind, Title: title, Body: truncate(body, 500), ExecutionID: execID, CreatedAt: w.clock.Now()}
	id, err := w.store.InsertNotification(n)
	if err != nil {
		log.Printf("notify %s: %v", wsID, err)
		return
	}
	n.ID = id
	if cfg.enabled(ChannelInApp) {
		w.publish(wsID, WorkstreamChange{Kind: "notifications", ID: fmt.Sprint(id)})
	}
	for name, ch := range w.notifyChannels {
		if !cfg.enabled(name) {
			continue
		}
		w.notifyWG.Add(1)
		go func(name string, ch NotifyChannel) {
			defer w.notifyWG.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := ch.Send(ctx, n, cfg); err != nil {
				// The error text never contains the secret; it is not part of any request URL or body.
				log.Printf("notify %s: channel %s: %v", wsID, name, err)
			}
		}(name, ch)
	}
}

// WaitNotify blocks until in-flight outbound notifications finish (tests, shutdown).
func (w *WorkstreamManager) WaitNotify() { w.notifyWG.Wait() }

func (w *WorkstreamManager) ListNotifications(wsID string, unackedOnly bool) ([]Notification, error) {
	return w.store.ListNotifications(wsID, unackedOnly, 100)
}

func (w *WorkstreamManager) AckNotifications(wsID string, id int64) (int64, error) {
	n, err := w.store.AckNotifications(wsID, id, w.clock.Now())
	if err == nil && n > 0 {
		w.publish(wsID, WorkstreamChange{Kind: "notifications"})
	}
	return n, err
}
