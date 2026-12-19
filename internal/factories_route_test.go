package internal

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"agentorbit/factories"
	"agentorbit/internal/factory"
)

// seedFactories seeds the built-in factories into e's store and wires them
// into ws (if given).
func seedFactories(t *testing.T, e *testEnv, ws *WorkstreamManager) *factory.Registry {
	t.Helper()
	reg, err := SetupFactories(e.store, e.cfg, e.tmpls, factories.FS)
	if err != nil {
		t.Fatal(err)
	}
	if ws != nil {
		ws.SetFactories(reg)
	}
	return reg
}

func newFactoryServer(t *testing.T) (*Server, *factory.Registry) {
	t.Helper()
	s, e, _ := newAuthServer(t)
	return s, seedFactories(t, e, s.workstreams)
}

func TestFactoriesRouteListsPublishedBuiltIns(t *testing.T) {
	s, _ := newFactoryServer(t)
	if c := do(s, "GET", "/api/factories", "", "").Code; c != http.StatusUnauthorized {
		t.Errorf("anonymous = %d", c)
	}
	w := do(s, "GET", "/api/factories", "tok-a", "")
	if w.Code != http.StatusOK {
		t.Fatalf("list = %d %s", w.Code, w.Body)
	}
	var list []FactorySummary
	decodeData(t, w.Body.Bytes(), &list)
	if len(list) != 6 {
		t.Fatalf("factories = %d, want the 6 built-ins", len(list))
	}
	have := map[string]FactorySummary{}
	for _, f := range list {
		have[f.Name] = f
		if !f.BuiltIn || f.Version != 1 || f.GoalPrompt == "" || len(f.GoalHints) == 0 || f.Title == "" {
			t.Errorf("summary = %+v", f)
		}
	}
	for _, id := range []string{"feature-work", "self-improving", "personal-review", "non-repo", "research", "maintenance-triage"} {
		if _, ok := have[id]; !ok {
			t.Errorf("missing factory %s", id)
		}
	}
	if fw := have["feature-work"]; fw.Settings["autonomy"] != "medium" || fw.Title != "Feature work" {
		t.Errorf("feature-work = %+v", fw)
	}
}

func TestFactoriesRouteWithoutFactories(t *testing.T) {
	s, _, _ := newAuthServer(t)
	w := do(s, "GET", "/api/factories", "tok-a", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "[]") {
		t.Errorf("list = %d %s", w.Code, w.Body)
	}
	if c := do(s, "POST", "/api/workstreams", "tok-a", `{"title":"x","factory":"feature-work"}`).Code; c != http.StatusBadRequest {
		t.Errorf("create with factory but none enabled = %d", c)
	}
}

func TestCreateWorkstreamFromFactory(t *testing.T) {
	s, reg := newFactoryServer(t)

	// Factory x-agentorbit settings apply; the version is pinned.
	w := do(s, "POST", "/api/workstreams", "tok-a", `{"title":"x","factory":"maintenance-triage"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	var ws Workstream
	decodeData(t, w.Body.Bytes(), &ws)
	_, v, _ := reg.Store().Published("maintenance-triage")
	if ws.FactoryVersionID != v.ID {
		t.Errorf("pinned %q, want %q", ws.FactoryVersionID, v.ID)
	}
	st, _ := s.workstreams.store.GetSettings(ws.ID)
	if st.Autonomy != AutonomyLow || st.WorkerCap != 3 || st.MaxOpenPRs != 3 {
		t.Errorf("settings = %+v", st)
	}

	// The wizard's autonomy overrides the factory's; "starter" still works.
	w = do(s, "POST", "/api/workstreams", "tok-a", `{"title":"y","starter":"maintenance-triage","autonomy":"high"}`)
	decodeData(t, w.Body.Bytes(), &ws)
	st, _ = s.workstreams.store.GetSettings(ws.ID)
	if st.Autonomy != AutonomyHigh || st.MaxOpenPRs != 3 {
		t.Errorf("override settings = %+v", st)
	}

	// No factory: the default factory, with its settings.
	w = do(s, "POST", "/api/workstreams", "tok-a", `{"title":"d"}`)
	decodeData(t, w.Body.Bytes(), &ws)
	_, fw, _ := reg.Store().Published(DefaultFactory)
	if ws.FactoryVersionID != fw.ID {
		t.Errorf("default pin = %q, want %q", ws.FactoryVersionID, fw.ID)
	}

	if c := do(s, "POST", "/api/workstreams", "tok-a", `{"title":"z","factory":"nope"}`).Code; c != http.StatusBadRequest {
		t.Errorf("unknown factory = %d", c)
	}
	n := len(mustList(t, s, "tok-a"))
	if c := do(s, "POST", "/api/workstreams", "tok-a", `{"title":"z","autonomy":"extreme"}`).Code; c != http.StatusBadRequest {
		t.Errorf("bad autonomy = %d", c)
	}
	if got := len(mustList(t, s, "tok-a")); got != n {
		t.Errorf("invalid create left a workstream: %d -> %d", n, got)
	}
}

func TestNoRepoWorkstream(t *testing.T) {
	s, _ := newFactoryServer(t)
	w := do(s, "POST", "/api/workstreams", "tok-a", `{"title":"acct","factory":"non-repo"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	if !strings.Contains(ErrNoRepo.Error(), "no repository") {
		t.Errorf("ErrNoRepo = %v", ErrNoRepo)
	}
}

func TestSetupFactoriesIsIdempotentAndPinsLegacy(t *testing.T) {
	e := newTestEnv(t)
	ws := NewWorkstreamManager(e.store, e.cfg)
	legacy, err := ws.CreateWorkstream("", "old", "", "goal")
	if err != nil {
		t.Fatal(err)
	}
	reg := seedFactories(t, e, nil)
	again := seedFactories(t, e, nil)
	list, _ := again.Store().List()
	for _, r := range list {
		if v, _ := again.Store().VersionN(r.ID, 2); v != nil {
			t.Errorf("%s: reseeding created version 2", r.Name)
		}
	}
	rec, _ := reg.Store().Get(DefaultFactory)
	v1, _ := reg.Store().VersionN(rec.ID, 1)
	got, _ := e.store.GetWorkstream(legacy.ID)
	if got.FactoryVersionID != v1.ID {
		t.Errorf("legacy workstream pinned to %q, want feature-work v1 %q", got.FactoryVersionID, v1.ID)
	}
	c, err := reg.Ensure(v1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if tmpl := e.tmpls.Get(c.TemplateID("lead")); tmpl == nil || !strings.HasPrefix(tmpl.ID, "fv-") || tmpl.Path == "" {
		t.Errorf("lead template = %+v", tmpl)
	}
}

func mustList(t *testing.T, s *Server, tok string) []Workstream {
	t.Helper()
	var l []Workstream
	decodeData(t, do(s, "GET", "/api/workstreams", tok, "").Body.Bytes(), &l)
	return l
}

func TestFactoryEditorRoutesThroughServer(t *testing.T) {
	s, _ := newFactoryServer(t)
	if c := do(s, "GET", "/api/factories?all=1", "", "").Code; c != http.StatusUnauthorized {
		t.Errorf("anonymous editor list = %d", c)
	}
	var all []factory.ListItem
	decodeData(t, do(s, "GET", "/api/factories?all=1", "tok-a", "").Body.Bytes(), &all)
	if len(all) != 6 {
		t.Fatalf("editor list = %d", len(all))
	}
	w := do(s, "POST", "/api/factories", "tok-a", `{"name":"mine","from":"feature-work"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("duplicate = %d %s", w.Code, w.Body)
	}
	// An unpublished draft is not offered by the wizard list.
	var wizard []FactorySummary
	decodeData(t, do(s, "GET", "/api/factories", "tok-a", "").Body.Bytes(), &wizard)
	if len(wizard) != 6 {
		t.Errorf("wizard list = %d, want only the 6 published", len(wizard))
	}
	if c := do(s, "POST", "/api/factories/mine/draft/publish", "tok-a", "").Code; c != http.StatusOK {
		t.Fatalf("publish = %d", c)
	}
	decodeData(t, do(s, "GET", "/api/factories", "tok-a", "").Body.Bytes(), &wizard)
	if len(wizard) != 7 {
		t.Errorf("wizard list after publish = %d", len(wizard))
	}
	if c := do(s, "PUT", "/api/factories/feature-work/draft/files/factory.yaml", "tok-a", "x").Code; c != http.StatusForbidden {
		t.Errorf("built-in edit = %d", c)
	}

	plain, _, _ := newAuthServer(t)
	if c := do(plain, "GET", "/api/factories/x", "tok-a", "").Code; c != http.StatusServiceUnavailable {
		t.Errorf("editor without factories = %d", c)
	}
}

// Publishing at runtime installs templates, which runs the template reload
// hooks. With the real scheduler hook wired (it lists templates) this used to
// deadlock: Swap held the registry's write lock while calling the hook.
func TestPublishWithSchedulerHookDoesNotDeadlock(t *testing.T) {
	s, e, _ := newAuthServer(t)
	sched := NewScheduler(e.o, e.tmpls)
	e.tmpls.RegisterOnReload(sched.Reload)
	sched.Start()
	defer sched.Stop()
	seedFactories(t, e, s.workstreams)

	done := make(chan struct{})
	go func() {
		defer close(done)
		if w := do(s, "POST", "/api/factories", "tok-a", `{"name":"mine","from":"feature-work"}`); w.Code != http.StatusCreated {
			t.Errorf("duplicate = %d %s", w.Code, w.Body)
			return
		}
		if c := do(s, "POST", "/api/factories/mine/draft/publish", "tok-a", "").Code; c != http.StatusOK {
			t.Errorf("publish = %d", c)
			return
		}
		var wizard []FactorySummary
		decodeData(t, do(s, "GET", "/api/factories", "tok-a", "").Body.Bytes(), &wizard)
		if len(wizard) != 7 {
			t.Errorf("wizard list after publish = %d", len(wizard))
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("publish + list hung (template reload hook deadlock)")
	}
}
