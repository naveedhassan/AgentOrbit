package internal

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"agentorbit/factories"
	"agentorbit/internal/connectors"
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

// publishFactory stores files as a new user factory's published version.
func publishFactory(t *testing.T, reg *factory.Registry, name string, files map[string][]byte) {
	t.Helper()
	rec, err := reg.Store().Create(name, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Store().SaveDraft(rec.ID, files); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Store().Publish(rec.ID); err != nil {
		t.Fatal(err)
	}
}

// connectorsFactoryFiles lists github (in the catalog), datadog (not) and a
// legacy remote mcpServers entry, wiki (not in the catalog either).
func connectorsFactoryFiles() map[string][]byte {
	return map[string][]byte{
		"factory.yaml": []byte(`schemaVersion: "0.2.0"
name: Mine
repositories: []
workerDefaults:
  model: m1
  mcpServers:
    wiki: {url: "https://wiki.example/mcp", headers: {X-Token: nope}}
x-agentorbit:
  connectors:
    github: required
    datadog: required
    sentry: optional
`),
		"workers/lead/worker.md":   []byte("---\nworkerRole: foreman\n---\nLead.\n"),
		"workers/worker/worker.md": []byte("---\nx-agentorbit:\n  connectors: [github]\n---\nWorker.\n"),
	}
}

func TestFactoriesRouteShowsConnectorsAndWarnings(t *testing.T) {
	c := newConnectorsAPI(t)
	reg := seedFactories(t, c.e, c.s.workstreams)
	publishFactory(t, reg, "mine", connectorsFactoryFiles())

	var list []FactorySummary
	decodeData(t, do(c.s, "GET", "/api/factories", "tok-a", "").Body.Bytes(), &list)
	have := map[string]FactorySummary{}
	for _, f := range list {
		have[f.Name] = f
	}
	// Built-ins: the four that push and open PRs need GitHub; the others nothing.
	for _, id := range []string{"feature-work", "maintenance-triage", "personal-review", "self-improving"} {
		f := have[id]
		if len(f.Connectors) != 1 || f.Connectors[0] != (factory.Need{Name: "github", Required: true}) ||
			len(f.UnknownConnectors) != 0 || len(f.LegacyMCPWarnings) != 0 {
			t.Errorf("%s connectors = %+v", id, f.FactoryConnectors)
		}
	}
	for _, id := range []string{"research", "non-repo"} {
		if f := have[id]; f.Connectors == nil || len(f.Connectors) != 0 || f.UnknownConnectors == nil {
			t.Errorf("%s connectors = %+v, want empty lists", id, f.FactoryConnectors)
		}
	}
	mine := have["mine"]
	want := []factory.Need{{Name: "datadog", Required: true}, {Name: "github", Required: true}, {Name: "sentry"}, {Name: "wiki"}}
	if !reflect.DeepEqual(mine.Connectors, want) {
		t.Errorf("mine connectors = %+v", mine.Connectors)
	}
	if !reflect.DeepEqual(mine.UnknownConnectors, []string{"datadog", "wiki"}) {
		t.Errorf("mine unknown = %v", mine.UnknownConnectors)
	}
	if len(mine.LegacyMCPWarnings) != 1 || !strings.Contains(mine.LegacyMCPWarnings[0], "mcpServers.wiki: its url and headers are ignored") {
		t.Errorf("mine legacy warnings = %v", mine.LegacyMCPWarnings)
	}

	// The editor's version view says the same.
	var vv factory.VersionView
	decodeData(t, do(c.s, "GET", "/api/factories/mine/versions/current", "tok-a", "").Body.Bytes(), &vv)
	if !reflect.DeepEqual(vv.Connectors, want) || !reflect.DeepEqual(vv.UnknownConnectors, []string{"datadog", "wiki"}) || len(vv.LegacyMCPWarnings) != 1 {
		t.Errorf("version view = %+v %v %v", vv.Connectors, vv.UnknownConnectors, vv.LegacyMCPWarnings)
	}

	// Catalog membership is read when shown: adding datadog clears it.
	ctx := context.Background()
	if err := c.conns.PutServer(ctx, connectors.Server{Name: "datadog", URL: "https://dd.example/mcp", AuthType: connectors.AuthBearer}); err != nil {
		t.Fatal(err)
	}
	decodeData(t, do(c.s, "GET", "/api/factories/mine/versions/current", "tok-a", "").Body.Bytes(), &vv)
	if !reflect.DeepEqual(vv.UnknownConnectors, []string{"wiki"}) {
		t.Errorf("unknown after adding datadog = %v", vv.UnknownConnectors)
	}
}

func TestConnectorsRoutesNameFactories(t *testing.T) {
	c := newConnectorsAPI(t)
	reg := seedFactories(t, c.e, c.s.workstreams)
	publishFactory(t, reg, "mine", connectorsFactoryFiles())

	views, _, _ := c.list(t, "tok-a")
	var gh []string
	for _, n := range views["github"].NeededBy {
		if !n.Required {
			t.Errorf("github needed_by %+v: want required", n)
		}
		gh = append(gh, n.Factory)
	}
	if strings.Join(gh, ",") != "feature-work,maintenance-triage,mine,personal-review,self-improving" {
		t.Errorf("github needed_by = %v", gh)
	}
	if nb := views["sentry"].NeededBy; len(nb) != 1 || nb[0] != (neededByView{Factory: "mine", Required: false}) {
		t.Errorf("sentry needed_by = %+v", nb)
	}
	if nb := views["docs"].NeededBy; nb == nil || len(nb) != 0 {
		t.Errorf("docs needed_by = %#v, want []", nb)
	}

	// Admins: factories naming servers missing from the catalog.
	if w := do(c.s, "GET", "/api/connectors/unknown", "tok-a", ""); w.Code != http.StatusForbidden {
		t.Errorf("non-admin unknown = %d", w.Code)
	}
	w := do(c.s, "GET", "/api/connectors/unknown", "tok-admin", "")
	if w.Code != http.StatusOK {
		t.Fatalf("unknown = %d %s", w.Code, w.Body)
	}
	var unknown []unknownConnectorView
	decodeData(t, w.Body.Bytes(), &unknown)
	if !reflect.DeepEqual(unknown, []unknownConnectorView{{Factory: "mine", Name: "datadog", Required: true}, {Factory: "mine", Name: "wiki"}}) {
		t.Errorf("unknown = %+v", unknown)
	}

	// Removing a server names the factories that list it.
	w = do(c.s, "DELETE", "/api/connectors/sentry", "tok-admin", "")
	var res removeResult
	decodeData(t, w.Body.Bytes(), &res)
	if w.Code != http.StatusOK || !reflect.DeepEqual(res.Factories, []string{"mine"}) {
		t.Errorf("remove sentry = %d %+v", w.Code, res)
	}
	decodeData(t, do(c.s, "GET", "/api/connectors/unknown", "tok-admin", "").Body.Bytes(), &unknown)
	if len(unknown) != 3 || unknown[2] != (unknownConnectorView{Factory: "mine", Name: "wiki"}) || unknown[1].Name != "sentry" {
		t.Errorf("unknown after removing sentry = %+v", unknown)
	}
}
