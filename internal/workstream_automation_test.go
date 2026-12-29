package internal

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func (w *wakeEnv) autoEvents(t *testing.T) []WorkstreamEvent {
	t.Helper()
	var out []WorkstreamEvent
	evs, err := w.store.UndeliveredEvents(w.wsID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.Kind == EventAutomation {
			out = append(out, e)
		}
	}
	return out
}

func (w *wakeEnv) newCron(t *testing.T, expr, tz string) *Automation {
	t.Helper()
	a, err := w.ws.CreateAutomation(w.wsID, AutomationInput{Name: "daily", TriggerType: TriggerCron, CronExpr: expr, TZ: tz,
		MessageTemplate: "run {{name}} at {{time}}"}, true)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestSchedulerFiresCronInItsTimeZone(t *testing.T) {
	w := newWakeEnv(t)
	// 09:00 in Tokyo is 00:00 UTC.
	w.clock.t = time.Date(2030, 1, 1, 23, 50, 0, 0, time.UTC)
	w.newCron(t, "0 9 * * *", "Asia/Tokyo")
	s := NewAutomationScheduler(w.ws, w.clock, 0)

	if s.Tick() != 0 { // first sight seeds the baseline
		t.Fatal("fired at seed")
	}
	w.clock.Advance(5 * time.Minute) // 23:55 UTC
	if s.Tick() != 0 {
		t.Fatal("fired early")
	}
	w.clock.Advance(6 * time.Minute) // 00:01 UTC = 09:01 Tokyo
	if s.Tick() != 1 {
		t.Fatal("did not fire at 09:00 Tokyo")
	}
	evs := w.autoEvents(t)
	if len(evs) != 1 || !strings.Contains(evs[0].Payload, "09:01 JST") || !strings.Contains(evs[0].Payload, "run daily") {
		t.Fatalf("events = %+v", evs)
	}
	if s.Tick() != 0 { // not again until tomorrow
		t.Fatal("fired twice")
	}
	if !strings.Contains(summarizeEvents(evs), "Automation fired: daily: run daily") {
		t.Errorf("lead summary: %s", summarizeEvents(evs))
	}
}

func TestSchedulerSkipsDisabledAndUnapproved(t *testing.T) {
	w := newWakeEnv(t)
	w.clock.t = time.Date(2030, 1, 1, 10, 0, 0, 0, time.UTC)
	off := w.newCron(t, "* * * * *", "UTC")
	// A lead-proposed automation at low autonomy is unapproved.
	pending, err := w.ws.CreateAutomation(w.wsID, AutomationInput{Name: "p", TriggerType: TriggerCron, CronExpr: "* * * * *",
		MessageTemplate: "x"}, false)
	if err != nil || pending.Approved {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	f := false
	if _, err := w.ws.UpdateAutomation(w.wsID, off.ID, AutomationPatch{Enabled: &f}); err != nil {
		t.Fatal(err)
	}
	s := NewAutomationScheduler(w.ws, w.clock, 0)
	s.Tick()
	w.clock.Advance(3 * time.Minute)
	if n := s.Tick(); n != 0 || len(w.autoEvents(t)) != 0 {
		t.Fatalf("fired %d with only a disabled and an unapproved automation", n)
	}
	// Approval makes it live from that point, not retroactively.
	if _, err := w.ws.ApproveAutomation(w.wsID, pending.ID); err != nil {
		t.Fatal(err)
	}
	s.Tick()
	w.clock.Advance(time.Minute)
	if n := s.Tick(); n != 1 {
		t.Fatalf("approved automation fired %d times", n)
	}
	if err := w.ws.FireAutomation(&Automation{WorkstreamID: w.wsID}, nil); err != ErrAutomationUnapproved {
		t.Errorf("unapproved fire = %v", err)
	}
}

func TestAutomationApprovalNeededUnlessHighAutonomy(t *testing.T) {
	w := newWakeEnv(t)
	sb := w.newSandbox(t, w.lead, "10.0.0.2")
	w.setState(t, w.lead, StateExecuting, map[string]any{"sandbox_id": sb.ID})
	args := `{"name":"n","trigger_type":"cron","cron_expr":"0 9 * * 1","tz":"Europe/Berlin","message_template":"go"}`
	res, err := w.call(t, sb, "create_automation", args)
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]any)["automation"].(*Automation).Approved {
		t.Fatal("approved at low autonomy")
	}
	if ns, _ := w.ws.ListNotifications(w.wsID, true); len(ns) != 1 || ns[0].Kind != NotifyAutomation {
		t.Errorf("notifications = %+v", ns)
	}
	if err := w.store.PatchSettings(w.wsID, map[string]any{"autonomy": "high"}); err != nil {
		t.Fatal(err)
	}
	res, err = w.call(t, sb, "create_automation", args)
	if err != nil || !res.(map[string]any)["automation"].(*Automation).Approved {
		t.Fatalf("high autonomy: %v %v", res, err)
	}
	list, _ := w.call(t, sb, "list_automations", `{}`)
	if len(list.([]*Automation)) != 2 {
		t.Fatalf("list = %+v", list)
	}
	if _, err := w.call(t, sb, "create_automation", `{"name":"bad","trigger_type":"cron","cron_expr":"nope","message_template":"x"}`); err == nil {
		t.Error("invalid cron accepted")
	}
	if _, err := w.call(t, sb, "create_automation", `{"name":"bad","trigger_type":"cron","cron_expr":"* * * * *","tz":"Mars/Base","message_template":"x"}`); err == nil {
		t.Error("invalid tz accepted")
	}
	id := list.([]*Automation)[0].ID
	if _, err := w.call(t, sb, "delete_automation", `{"id":"`+id+`"}`); err != nil {
		t.Fatal(err)
	}
	if list, _ := w.call(t, sb, "list_automations", `{}`); len(list.([]*Automation)) != 1 {
		t.Error("not deleted")
	}
}

func TestAutomationGitHubTriggerMatchesPRFilter(t *testing.T) {
	w := newWakeEnv(t)
	mk := func(name string, f map[string]string) {
		if _, err := w.ws.CreateAutomation(w.wsID, AutomationInput{Name: name, TriggerType: TriggerGitHub, Filter: f,
			MessageTemplate: "PR {{pr}} {{checks}}"}, true); err != nil {
			t.Fatal(err)
		}
	}
	mk("failing", map[string]string{"checks": "failure"})
	mk("merged", map[string]string{"state": "merged"})
	mk("any", nil)
	snap := PRState{WorkstreamID: w.wsID, TaskID: "TASK-1", Number: 7, State: PROpen, Checks: "failure"}
	if n := w.ws.FireGitHubAutomations(snap, "s"); n != 2 {
		t.Fatalf("fired %d, want 2", n)
	}
	evs := w.autoEvents(t)
	if len(evs) != 2 || !strings.Contains(evs[0].Payload, "PR 7 failure") {
		t.Fatalf("events = %+v", evs)
	}
}

func signedHook(secret, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestAutomationWebhookTriggerOnGenericHook(t *testing.T) {
	w := newWakeEnv(t)
	a, err := w.ws.CreateAutomation(w.wsID, AutomationInput{Name: "deploy", TriggerType: TriggerWebhook,
		Filter: map[string]string{"source": "deploys", "event": "finished"}, MessageTemplate: "{{event}} from {{source}}: {{summary}}"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if a.NewSecret == "" || a.WebhookSecret != a.NewSecret {
		t.Fatalf("no secret generated: %+v", a)
	}
	h := NewWebhookHandler(w.store, w.o, w.tmpls)
	h.SetWorkstreams(w.ws)
	post := func(event, body, sig string) int {
		req := httptest.NewRequest("POST", "/hooks/deploys", strings.NewReader(body))
		req.Header.Set("X-Event-Name", event)
		if sig != "" {
			req.Header.Set("X-Signature-256", sig)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	body := `{"title":"v1.2 shipped"}`
	if code := post("started", body, signedHook(a.NewSecret, body)); code != http.StatusNotFound || len(w.autoEvents(t)) != 0 {
		t.Fatalf("non-matching event: code %d", code)
	}
	for name, sig := range map[string]string{"unsigned": "", "wrong secret": signedHook("other", body), "garbage": "sha256=zz"} {
		if code := post("finished", body, sig); code != http.StatusUnauthorized || len(w.autoEvents(t)) != 0 {
			t.Fatalf("%s: code %d, want 401 and no event", name, code)
		}
	}
	if code := post("finished", body, signedHook(a.NewSecret, body)); code != http.StatusOK {
		t.Fatalf("matching event: code %d", code)
	}
	if evs := w.autoEvents(t); len(evs) != 1 || !strings.Contains(evs[0].Payload, "finished from deploys: v1.2 shipped") {
		t.Fatalf("events = %+v", evs)
	}
	// A body with no summary-like field falls back to source and event.
	plain := `{}`
	if code := post("finished", plain, signedHook(a.NewSecret, plain)); code != http.StatusOK {
		t.Fatalf("plain body: code %d", code)
	}
	if evs := w.autoEvents(t); len(evs) != 2 || !strings.Contains(evs[1].Payload, "deploys finished") {
		t.Fatalf("events = %+v", evs)
	}
	// Rotating makes the old secret useless.
	rot, err := w.ws.RotateAutomationSecret(w.wsID, a.ID)
	if err != nil || rot.NewSecret == "" || rot.NewSecret == a.NewSecret {
		t.Fatalf("rotate: %+v %v", rot, err)
	}
	if code := post("finished", body, signedHook(a.NewSecret, body)); code != http.StatusUnauthorized {
		t.Fatalf("old secret after rotate: code %d", code)
	}
	fresh := `{"title":"v1.3 shipped"}`
	if code := post("finished", fresh, signedHook(rot.NewSecret, fresh)); code != http.StatusOK {
		t.Fatalf("new secret: code %d", code)
	}
}

// A sender's retry, or anyone replaying a captured signed request, must not
// fire the automation again: the signature has no timestamp and the delivery
// headers are not signed, so the body identifies a delivery. After the replay
// window the same body fires again.
func TestAutomationWebhookFiresOncePerSignedBody(t *testing.T) {
	w := newWakeEnv(t)
	a, err := w.ws.CreateAutomation(w.wsID, AutomationInput{Name: "deploy", TriggerType: TriggerWebhook,
		Filter: map[string]string{"source": "deploys"}, MessageTemplate: "{{summary}}"}, true)
	if err != nil {
		t.Fatal(err)
	}
	h := NewWebhookHandler(w.store, w.o, w.tmpls)
	h.SetWorkstreams(w.ws)
	post := func(body, deliveryID string) (int, string) {
		req := httptest.NewRequest("POST", "/hooks/deploys", strings.NewReader(body))
		req.Header.Set("X-Event-Name", "finished")
		req.Header.Set("X-Deploys-Webhook-Id", deliveryID)
		req.Header.Set("X-Signature-256", signedHook(a.NewSecret, body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	body := `{"title":"v2 shipped"}`
	if code, _ := post(body, "d-1"); code != http.StatusOK || len(w.autoEvents(t)) != 1 {
		t.Fatalf("first delivery: code %d, %d events", code, len(w.autoEvents(t)))
	}
	// Same body: a retry with the same delivery ID, and a replay under a new one.
	for _, id := range []string{"d-1", "forged-2"} {
		code, resp := post(body, id)
		if code != http.StatusOK || !strings.Contains(resp, `"duplicate":1`) {
			t.Errorf("repeat %s: code %d %s, want 200 with duplicate", id, code, resp)
		}
	}
	if n := len(w.autoEvents(t)); n != 1 {
		t.Fatalf("%d events after repeats, want 1", n)
	}
	// A different body is a new delivery.
	if code, _ := post(`{"title":"v3 shipped"}`, "d-3"); code != http.StatusOK || len(w.autoEvents(t)) != 2 {
		t.Fatalf("new body: code %d, %d events", code, len(w.autoEvents(t)))
	}
	// Once the window has passed, the old body fires again.
	w.clock.Advance(webhookReplayWindow + time.Minute)
	if code, _ := post(body, "d-4"); code != http.StatusOK || len(w.autoEvents(t)) != 3 {
		t.Fatalf("after the window: code %d, %d events", code, len(w.autoEvents(t)))
	}
}

func TestAutomationWebhookWithoutSecretNeverFires(t *testing.T) {
	w := newWakeEnv(t)
	a, err := w.ws.CreateAutomation(w.wsID, AutomationInput{Name: "old", TriggerType: TriggerWebhook,
		Filter: map[string]string{"source": "legacy"}, MessageTemplate: "m"}, true)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a row from before secrets existed.
	if err := w.store.SetAutomationSecret(w.wsID, a.ID, ""); err != nil {
		t.Fatal(err)
	}
	h := NewWebhookHandler(w.store, w.o, w.tmpls)
	h.SetWorkstreams(w.ws)
	req := httptest.NewRequest("POST", "/hooks/legacy", strings.NewReader(`{}`))
	req.Header.Set("X-Signature-256", signedHook("", `{}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || len(w.autoEvents(t)) != 0 {
		t.Fatalf("code %d, events %d", rec.Code, len(w.autoEvents(t)))
	}
}

func TestAutomationTargetExecutionResumesAgentOrFallsBackToLead(t *testing.T) {
	w := newWakeEnv(t)
	ws, _ := w.store.GetWorkstream(w.wsID)
	if _, err := w.ws.CreateAutomation(w.wsID, AutomationInput{Name: "x", TriggerType: TriggerGitHub, Target: TargetExecution,
		TargetExecutionID: "not-mine", MessageTemplate: "m"}, true); err == nil {
		t.Fatal("foreign target accepted")
	}
	a, err := w.ws.CreateAutomation(w.wsID, AutomationInput{Name: "x", TriggerType: TriggerGitHub, Target: TargetExecution,
		TargetExecutionID: ws.LeadExecutionID, MessageTemplate: "ping"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.ws.FireAutomation(a, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(w.resumer.messages()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if msgs := w.resumer.messages(); len(msgs) != 1 || !strings.Contains(msgs[0], "ping") {
		t.Fatalf("messages = %v", msgs)
	}
}

func TestAutomationRoutes(t *testing.T) {
	s, _, _ := newAuthServer(t)
	s.workstreams.resumer = &fakeResumer{}
	s.workstreams.clock = newHoldClock()
	var ws Workstream
	decodeData(t, do(s, "POST", "/api/workstreams", "tok-a", `{"title":"feat"}`).Body.Bytes(), &ws)
	base := "/api/workstreams/" + ws.ID + "/automations"

	if c := do(s, "GET", base, "tok-b", "").Code; c != http.StatusNotFound {
		t.Errorf("other user = %d", c)
	}
	if c := do(s, "POST", base, "tok-a", `{"name":"n","trigger_type":"cron","cron_expr":"bad","message_template":"m"}`).Code; c != http.StatusBadRequest {
		t.Errorf("bad cron = %d", c)
	}
	rec := do(s, "POST", base, "tok-a", `{"name":"n","trigger_type":"cron","cron_expr":"0 9 * * *","tz":"Asia/Tokyo","message_template":"m"}`)
	var a Automation
	decodeData(t, rec.Body.Bytes(), &a)
	if rec.Code != http.StatusCreated || !a.Approved || a.TZ != "Asia/Tokyo" {
		t.Fatalf("create = %d %+v", rec.Code, a)
	}
	var prev struct{ Next []string }
	rec = do(s, "GET", base+"/preview?cron_expr=0+9+*+*+*&tz=Asia/Tokyo&n=3", "tok-a", "")
	decodeData(t, rec.Body.Bytes(), &prev)
	if rec.Code != 200 || len(prev.Next) != 3 || !strings.Contains(prev.Next[0], "T00:00:00Z") {
		t.Errorf("preview = %d %s", rec.Code, rec.Body)
	}
	if c := do(s, "GET", base+"/preview?cron_expr=x", "tok-a", "").Code; c != http.StatusBadRequest {
		t.Errorf("bad preview = %d", c)
	}
	if c := do(s, "PATCH", base+"/"+a.ID, "tok-a", `{"enabled":false}`).Code; c != 200 {
		t.Errorf("patch = %d", c)
	}
	if c := do(s, "POST", base+"/"+a.ID+"/test-fire", "tok-a", "").Code; c != 200 {
		t.Errorf("test-fire = %d", c)
	}
	if evs, _ := s.workstreams.store.UndeliveredEvents(ws.ID); len(evs) == 0 {
		t.Error("test-fire wrote no event")
	}
	// A lead-proposed (unapproved) automation cannot be test-fired until approved.
	p, _ := s.workstreams.CreateAutomation(ws.ID, AutomationInput{Name: "p", TriggerType: TriggerCron, CronExpr: "* * * * *", MessageTemplate: "m"}, false)
	if c := do(s, "POST", base+"/"+p.ID+"/test-fire", "tok-a", "").Code; c != http.StatusConflict {
		t.Errorf("unapproved test-fire = %d", c)
	}
	if c := do(s, "POST", base+"/"+p.ID+"/approve", "tok-a", "").Code; c != 200 {
		t.Errorf("approve = %d", c)
	}
	if c := do(s, "POST", base+"/"+p.ID+"/test-fire", "tok-a", "").Code; c != 200 {
		t.Errorf("approved test-fire = %d", c)
	}
	if c := do(s, "DELETE", base+"/"+a.ID, "tok-a", "").Code; c != 200 {
		t.Errorf("delete = %d", c)
	}
	if c := do(s, "DELETE", base+"/"+a.ID, "tok-a", "").Code; c != http.StatusNotFound {
		t.Errorf("delete again = %d", c)
	}
}

func TestAutomationJSONRoundTrip(t *testing.T) {
	w := newWakeEnv(t)
	a := w.newCron(t, "*/5 * * * *", "")
	got, err := w.store.GetAutomation(w.wsID, a.ID)
	if err != nil || got == nil || got.TZ != "UTC" || !got.Enabled || !got.Approved {
		t.Fatalf("got = %+v, %v", got, err)
	}
	b, _ := json.Marshal(got)
	if !strings.Contains(string(b), `"trigger_type":"cron"`) {
		t.Errorf("json = %s", b)
	}
	next, err := NextFires("0 9 * * *", "America/New_York", time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), 2)
	if err != nil || len(next) != 2 || next[0].UTC().Hour() != 14 {
		t.Errorf("next = %v, %v", next, err)
	}
}

func TestAutomationFiresDespiteTemplateTriggerSecret(t *testing.T) {
	w := newWakeEnv(t)
	a, err := w.ws.CreateAutomation(w.wsID, AutomationInput{Name: "deploy", TriggerType: TriggerWebhook,
		Filter: map[string]string{"source": "deploys", "event": "finished"}, MessageTemplate: "m"}, true)
	if err != nil {
		t.Fatal(err)
	}
	h := NewWebhookHandler(w.store, w.o, w.tmpls)
	h.SetSecretKey(webhookTestKey)
	h.SetWorkstreams(w.ws)
	if rec := createSecretTrigger(t, w.testEnv, h, "deploys", "template-secret"); rec.Code != http.StatusCreated {
		t.Fatalf("create trigger = %d %s", rec.Code, rec.Body.String())
	}
	post := func(sig string) int {
		req := httptest.NewRequest("POST", "/hooks/deploys", strings.NewReader(`{}`))
		req.Header.Set("X-Event-Name", "finished")
		req.Header.Set("X-Signature-256", sig)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := post(signedHook(a.NewSecret, `{}`)); code != http.StatusOK || len(w.autoEvents(t)) != 1 {
		t.Fatalf("automation-signed delivery: code %d, events %d", code, len(w.autoEvents(t)))
	}
	if code := post(signedHook("wrong", `{}`)); code != http.StatusUnauthorized || len(w.autoEvents(t)) != 1 {
		t.Fatalf("badly signed delivery: code %d, events %d", code, len(w.autoEvents(t)))
	}
}

// Webhook automation secrets are sealed with the credential master key at
// rest, like template trigger secrets, and still verify deliveries.
func TestAutomationWebhookSecretIsSealedAtRest(t *testing.T) {
	w := newWakeEnv(t)
	// A row stored before sealing existed (plain text).
	old, err := w.ws.CreateAutomation(w.wsID, AutomationInput{Name: "old", TriggerType: TriggerWebhook,
		Filter: map[string]string{"source": "deploys"}, MessageTemplate: "m"}, true)
	if err != nil {
		t.Fatal(err)
	}
	raw := func(id string) string {
		var v string
		if err := w.store.db.QueryRow(`SELECT webhook_secret FROM automations WHERE id = ?`, id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if raw(old.ID) != old.NewSecret {
		t.Fatalf("without a key the secret is stored as is")
	}

	key := bytes.Repeat([]byte{7}, 32)
	if err := w.store.SetSecretKey(key); err != nil {
		t.Fatal(err)
	}
	if v := raw(old.ID); !strings.HasPrefix(v, sealedSecretPrefix) || strings.Contains(v, old.NewSecret) {
		t.Fatalf("plain-text secret not sealed on start: %q", v)
	}
	fresh, err := w.ws.CreateAutomation(w.wsID, AutomationInput{Name: "new", TriggerType: TriggerWebhook,
		Filter: map[string]string{"source": "builds"}, MessageTemplate: "m"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if v := raw(fresh.ID); !strings.HasPrefix(v, sealedSecretPrefix) || strings.Contains(v, fresh.NewSecret) {
		t.Fatalf("new secret stored unsealed: %q", v)
	}
	for _, a := range []*Automation{old, fresh} {
		got, err := w.store.GetAutomation(w.wsID, a.ID)
		if err != nil || got.WebhookSecret != a.NewSecret || !got.WebhookSecretSet {
			t.Errorf("%s read back = %+v, %v", a.Name, got, err)
		}
	}
	rot, err := w.ws.RotateAutomationSecret(w.wsID, fresh.ID)
	if err != nil {
		t.Fatal(err)
	}
	if v := raw(fresh.ID); !strings.HasPrefix(v, sealedSecretPrefix) || strings.Contains(v, rot.NewSecret) {
		t.Fatalf("rotated secret stored unsealed: %q", v)
	}
	// Signed deliveries still fire.
	if n, _, _ := w.ws.FireWebhookAutomations("deploys", "x", []byte(`{}`), http.Header{"X-Signature-256": {signedHook(old.NewSecret, `{}`)}}); n != 1 {
		t.Errorf("sealed secret did not verify: fired %d", n)
	}
	// Under another key the secret can't be opened, and nothing verifies.
	w.store.secretKey = bytes.Repeat([]byte{9}, 32)
	if got, _ := w.store.GetAutomation(w.wsID, old.ID); got.WebhookSecret != "" || !got.WebhookSecretSet {
		t.Errorf("wrong key read back %+v", got)
	}
}
