package internal

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type hookCall struct {
	body []byte
	sig  string
}

// notifyReceiver is an httptest webhook endpoint recording what it gets.
// allowPrivateNotify lets the notification webhook reach the loopback
// httptest receivers for the rest of the test.
func allowPrivateNotify(t *testing.T, v bool) {
	t.Helper()
	notifyAllowPrivate.Store(v)
	t.Cleanup(func() { notifyAllowPrivate.Store(false) })
}

func notifyReceiver(t *testing.T) (*httptest.Server, func() []hookCall) {
	t.Helper()
	var mu sync.Mutex
	var calls []hookCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, hookCall{b, r.Header.Get("X-Signature-256")})
		mu.Unlock()
	}))
	t.Cleanup(srv.Close)
	return srv, func() []hookCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]hookCall(nil), calls...)
	}
}

func notifSetup(t *testing.T, patch map[string]any) (*wsEnv, *Workstream, *Sandbox) {
	t.Helper()
	w := newWSEnv(t)
	allowPrivateNotify(t, true)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	if err := w.store.PatchSettings(ws.ID, patch); err != nil {
		t.Fatal(err)
	}
	_, worker := w.runningWorker(t, ws, lead)
	return w, ws, worker
}

func TestNotifAskUserWritesRowSSEAndSignedWebhook(t *testing.T) {
	srv, calls := notifyReceiver(t)
	w, ws, worker := notifSetup(t, map[string]any{"autonomy": "low", "notifications": map[string]any{
		"channels": []string{"in_app", "webhook"}, "webhook_url": srv.URL, "webhook_secret": "s3cret",
	}})
	ch := w.ws.Subscribe(ws.ID)
	defer w.ws.Unsubscribe(ws.ID, ch)

	if _, err := w.call(t, worker, "ask_user", `{"question":"Which logging lib?"}`); err != nil {
		t.Fatal(err)
	}
	w.ws.WaitNotify()

	list, _ := w.ws.ListNotifications(ws.ID, true)
	if len(list) != 1 || list[0].Kind != NotifyAskUser || list[0].Body != "Which logging lib?" || list[0].AckedAt != nil {
		t.Fatalf("notifications = %+v", list)
	}
	var sawSSE bool
	for len(ch) > 0 {
		if c := <-ch; c.Kind == "notifications" {
			sawSSE = true
		}
	}
	if !sawSSE {
		t.Error("no notifications change published")
	}

	got := calls()
	if len(got) != 1 {
		t.Fatalf("webhook calls = %d", len(got))
	}
	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write(got[0].body)
	if want := "sha256=" + hex.EncodeToString(mac.Sum(nil)); got[0].sig != want {
		t.Errorf("signature = %q, want %q", got[0].sig, want)
	}
	var n Notification
	if err := json.Unmarshal(got[0].body, &n); err != nil || n.Kind != NotifyAskUser || n.WorkstreamID != ws.ID {
		t.Errorf("payload = %s (%v)", got[0].body, err)
	}
}

func TestNotifDefaultsInAppOnlyAndAckFlow(t *testing.T) {
	srv, calls := notifyReceiver(t)
	// A webhook URL without the webhook channel enabled sends nothing.
	w, ws, worker := notifSetup(t, map[string]any{"notifications": map[string]any{"webhook_url": srv.URL, "webhook_secret": "x"}})
	if _, err := w.call(t, worker, "ask_lead", `{"question":"Which?"}`); err != nil {
		t.Fatal(err)
	}
	w.ws.WaitNotify()
	if len(calls()) != 0 {
		t.Error("webhook fired while disabled")
	}
	list, _ := w.ws.ListNotifications(ws.ID, true)
	if len(list) != 1 || list[0].Kind != NotifyAskLead {
		t.Fatalf("notifications = %+v", list)
	}
	if n, _ := w.ws.AckNotifications(ws.ID, list[0].ID); n != 1 {
		t.Errorf("acked = %d", n)
	}
	if left, _ := w.ws.ListNotifications(ws.ID, true); len(left) != 0 {
		t.Errorf("unacked after ack = %+v", left)
	}
	if all, _ := w.ws.ListNotifications(ws.ID, false); len(all) != 1 || all[0].AckedAt == nil {
		t.Errorf("all = %+v", all)
	}
}

func TestNotifAskLeadAtMediumDoesNotNotify(t *testing.T) {
	w, ws, worker := notifSetup(t, map[string]any{"autonomy": "medium"})
	if _, err := w.call(t, worker, "ask_lead", `{"question":"Which?"}`); err != nil {
		t.Fatal(err)
	}
	if list, _ := w.ws.ListNotifications(ws.ID, false); len(list) != 0 {
		t.Errorf("notifications = %+v", list)
	}
}

func TestNotifLevelNoneWritesNothing(t *testing.T) {
	w, ws, worker := notifSetup(t, map[string]any{"notifications": map[string]any{"level": "none"}})
	if _, err := w.call(t, worker, "ask_user", `{"question":"Q?"}`); err != nil {
		t.Fatal(err)
	}
	if list, _ := w.ws.ListNotifications(ws.ID, false); len(list) != 0 {
		t.Errorf("notifications = %+v", list)
	}
}

func TestNotifApprovalGateNotifiesButQuestionDoesNotDouble(t *testing.T) {
	w, ws, worker := notifSetup(t, map[string]any{"notifications": map[string]any{"level": "all"}})
	if _, err := w.call(t, worker, "ask_user", `{"question":"Q?"}`); err != nil {
		t.Fatal(err)
	}
	list, _ := w.ws.ListNotifications(ws.ID, false)
	if len(list) != 1 {
		t.Fatalf("question produced %d notifications", len(list))
	}
	// A tool gate: a non-question pending action entering awaiting_approval.
	ex := w.newExec(t, RoleWorker, StateExecuting)
	w.store.db.Exec(`UPDATE executions SET workstream_id = ? WHERE id = ?`, ws.ID, ex.ID)
	ex.PendingAction = &PendingAction{Tool: "bash", Title: "Run rm -rf"}
	w.ws.onExecutionTransition(ex, StateAwaitingApproval)
	list, _ = w.ws.ListNotifications(ws.ID, false)
	if len(list) != 2 || list[0].Kind != NotifyApproval || list[0].Body != "Run rm -rf" {
		t.Fatalf("notifications = %+v", list)
	}
	// "questions" level drops approvals.
	w.store.PatchSettings(ws.ID, map[string]any{"notifications": map[string]any{"level": "questions"}})
	w.ws.onExecutionTransition(ex, StateAwaitingApproval)
	if list, _ = w.ws.ListNotifications(ws.ID, false); len(list) != 2 {
		t.Errorf("approval passed the questions level: %+v", list)
	}
}

func TestNotifURLValidationAndStubs(t *testing.T) {
	w := newWSEnv(t)
	ws, _ := w.newWorkstream(t, "10.0.0.2")
	// Non-HTTP schemes and private, loopback and metadata targets are refused.
	for _, bad := range []string{"file:///etc/passwd", "ftp://example.com/x", "gopher://h/", "not a url", "http://", "//host/x",
		"http://127.0.0.1:9/x", "http://localhost/x", "http://sub.localhost/x", "http://[::1]/x", "http://10.1.2.3/x", "http://172.16.0.1/x",
		"http://192.168.1.1/x", "http://169.254.169.254/latest/meta-data", "http://[fe80::1]/x", "http://[fd00::1]/x", "http://0.0.0.0/x", "http://[::ffff:127.0.0.1]/x"} {
		if err := w.store.PatchSettings(ws.ID, map[string]any{"notifications": map[string]any{"webhook_url": bad}}); err == nil {
			t.Errorf("webhook_url %q accepted", bad)
		}
	}
	for _, ok := range []string{"http://93.184.216.34/x", "https://example.com/hook"} {
		if err := w.store.PatchSettings(ws.ID, map[string]any{"notifications": map[string]any{"webhook_url": ok}}); err != nil {
			t.Errorf("webhook_url %q rejected: %v", ok, err)
		}
	}
	for _, bad := range []map[string]any{{"channels": []string{"pager"}}, {"level": "loud"}} {
		if err := w.store.PatchSettings(ws.ID, map[string]any{"notifications": bad}); err == nil {
			t.Errorf("notifications %v accepted", bad)
		}
	}
	// The adapter itself re-checks, in case settings predate validation.
	err := webhookChannel{NewWebhookAdapter()}.Send(nil, Notification{}, NotifySettings{WebhookURL: "file:///x"})
	if err == nil {
		t.Error("webhook channel sent to file://")
	}
	for _, n := range []string{ChannelEmail, ChannelSlack} {
		if err := w.ws.notifyChannels[n].Send(nil, Notification{}, NotifySettings{}); err != ErrChannelNotImplemented {
			t.Errorf("%s stub = %v", n, err)
		}
	}
}

func TestNotifSecretNeverLoggedOrShown(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(io.Discard)
	// A dead endpoint forces an error log.
	w, ws, worker := notifSetup(t, map[string]any{"notifications": map[string]any{
		"channels": []string{"webhook"}, "webhook_url": "http://127.0.0.1:1/x", "webhook_secret": "TOPSECRET",
	}})
	if _, err := w.call(t, worker, "ask_user", `{"question":"Q?"}`); err != nil {
		t.Fatal(err)
	}
	w.ws.WaitNotify()
	if !strings.Contains(buf.String(), "channel webhook") {
		t.Fatalf("expected a logged failure, log = %q", buf.String())
	}
	if strings.Contains(buf.String(), "TOPSECRET") {
		t.Error("secret appears in logs")
	}
	st, _ := w.store.GetSettings(ws.ID)
	m := st.Notifications.masked()
	if m.WebhookSecret != "" || !m.WebhookSecretSet {
		t.Errorf("masked = %+v", m)
	}
}

func TestNotifRoutes(t *testing.T) {
	s, e, _ := newAuthServer(t)
	allowPrivateNotify(t, true)
	ws := createWS(t, s, "tok-a")
	id, err := e.store.InsertNotification(Notification{WorkstreamID: ws.ID, Kind: NotifyAskUser, Title: "t", Body: "b", CreatedAt: now()})
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/workstreams/" + ws.ID + "/notifications"
	if c := do(s, "GET", base, "tok-b", "").Code; c != http.StatusNotFound {
		t.Errorf("other user = %d, want 404", c)
	}
	if c := do(s, "POST", base+"/ack", "tok-b", "").Code; c != http.StatusNotFound {
		t.Errorf("other user ack = %d, want 404", c)
	}
	w := do(s, "GET", base+"?unacked=1", "tok-a", "")
	var list []Notification
	decodeData(t, w.Body.Bytes(), &list)
	if w.Code != http.StatusOK || len(list) != 1 || list[0].ID != id {
		t.Fatalf("GET = %d %s", w.Code, w.Body)
	}
	if c := do(s, "POST", base+"/ack/abc", "tok-a", "").Code; c != http.StatusBadRequest {
		t.Errorf("bad id = %d", c)
	}
	if c := do(s, "POST", base+"/ack/"+strconv.FormatInt(id, 10), "tok-a", "").Code; c != http.StatusOK {
		t.Errorf("ack = %d", c)
	}
	w = do(s, "GET", base+"?unacked=1", "tok-a", "")
	decodeData(t, w.Body.Bytes(), &list)
	if len(list) != 0 {
		t.Errorf("after ack = %+v", list)
	}
	// The secret is masked in the workstream view.
	pw := do(s, "PATCH", "/api/workstreams/"+ws.ID, "tok-a", `{"settings":{"notifications":{"webhook_url":"http://127.0.0.1:9/x","webhook_secret":"hush"}}}`)
	if pw.Code != http.StatusOK || strings.Contains(pw.Body.String(), "hush") || !strings.Contains(pw.Body.String(), `"webhook_secret_set":true`) {
		t.Errorf("patch = %d %s", pw.Code, pw.Body)
	}
	gw := do(s, "GET", "/api/workstreams/"+ws.ID, "tok-a", "")
	if strings.Contains(gw.Body.String(), "hush") {
		t.Error("secret leaked in GET")
	}
}

func TestNotifyPrivateWebhooksAllowedByFlag(t *testing.T) {
	w := newWSEnv(t)
	allowPrivateNotify(t, true)
	ws, _ := w.newWorkstream(t, "10.0.0.2")
	if err := w.store.PatchSettings(ws.ID, map[string]any{"notifications": map[string]any{"webhook_url": "http://10.1.2.3/x"}}); err != nil {
		t.Errorf("flag on, private URL rejected: %v", err)
	}
}

func TestNotifyDialerBlocksInternalTargets(t *testing.T) {
	srv, calls := notifyReceiver(t) // listens on 127.0.0.1
	// "localhost.localdomain"-style names are caught at dial time too: use a
	// hostname that resolves to loopback and is not caught by validation.
	hostURL := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
	cfg := NotifySettings{WebhookURL: hostURL}
	ch := webhookChannel{&WebhookAdapter{client: newNotifyHTTPClient()}}

	allowPrivateNotify(t, false)
	// Validation would refuse localhost, so call the channel's dial path directly.
	if err := ch.adapter.post(context.Background(), cfg.WebhookURL, map[string]string{"a": "b"}, nil, ""); err == nil {
		t.Fatal("dial to a loopback-resolving host succeeded")
	}
	if len(calls()) != 0 {
		t.Fatal("receiver was reached")
	}
	notifyAllowPrivate.Store(true)
	if err := ch.adapter.post(context.Background(), cfg.WebhookURL, map[string]string{"a": "b"}, nil, ""); err != nil {
		t.Fatalf("flag on: %v", err)
	}
	if len(calls()) != 1 {
		t.Errorf("calls = %d", len(calls()))
	}
}
