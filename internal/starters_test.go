package internal

import (
	"net/http"
	"strings"
	"testing"
)

func TestStartersLoadAndValidate(t *testing.T) {
	list, err := LoadStarters()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) < 6 {
		t.Fatalf("starters = %d, want at least 6", len(list))
	}
	have := map[string]bool{}
	for _, st := range list {
		have[st.ID] = true
		if len(st.GoalHints) == 0 {
			t.Errorf("%s has no goal hints", st.ID)
		}
	}
	for _, id := range []string{"self-improving", "personal-review", "non-repo"} {
		if !have[id] {
			t.Errorf("missing starter %s", id)
		}
	}
}

func TestNoRepoWorkstream(t *testing.T) {
	s, _, _ := newAuthServer(t)
	w := do(s, "POST", "/api/workstreams", "tok-a", `{"title":"acct","starter":"non-repo"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	if !strings.Contains(ErrNoRepo.Error(), "no repository") {
		t.Errorf("ErrNoRepo = %v", ErrNoRepo)
	}
}

func TestStarterValidationRejects(t *testing.T) {
	good := Starter{ID: "a", Title: "A", GoalPrompt: "p", Templates: []string{"lead"}, RoleGroup: "g"}
	if err := good.validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*Starter){
		"no id":        func(s *Starter) { s.ID = "" },
		"no prompt":    func(s *Starter) { s.GoalPrompt = "" },
		"no templates": func(s *Starter) { s.Templates = nil },
		"no group":     func(s *Starter) { s.RoleGroup = "" },
		"bad autonomy": func(s *Starter) { s.Settings = map[string]any{"autonomy": "extreme"} },
		"bad cap":      func(s *Starter) { s.Settings = map[string]any{"worker_cap": 0} },
	} {
		st := good
		mut(&st)
		if err := st.validate(); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestStartersRouteAndCreate(t *testing.T) {
	s, _, _ := newAuthServer(t)
	if c := do(s, "GET", "/api/starters", "", "").Code; c != http.StatusUnauthorized {
		t.Errorf("anonymous = %d", c)
	}
	w := do(s, "GET", "/api/starters", "tok-a", "")
	if w.Code != http.StatusOK {
		t.Fatalf("list = %d %s", w.Code, w.Body)
	}
	var list []Starter
	decodeData(t, w.Body.Bytes(), &list)
	if len(list) < 3 {
		t.Fatalf("list = %d", len(list))
	}

	// Starter defaults apply; the wizard's autonomy overrides the starter's.
	w = do(s, "POST", "/api/workstreams", "tok-a", `{"title":"x","starter":"maintenance-triage"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	var ws Workstream
	decodeData(t, w.Body.Bytes(), &ws)
	st, _ := s.workstreams.store.GetSettings(ws.ID)
	if st.Autonomy != AutonomyLow || st.WorkerCap != 3 || st.MaxOpenPRs != 3 {
		t.Errorf("settings = %+v", st)
	}
	w = do(s, "POST", "/api/workstreams", "tok-a", `{"title":"y","starter":"maintenance-triage","autonomy":"high"}`)
	decodeData(t, w.Body.Bytes(), &ws)
	st, _ = s.workstreams.store.GetSettings(ws.ID)
	if st.Autonomy != AutonomyHigh || st.MaxOpenPRs != 3 {
		t.Errorf("override settings = %+v", st)
	}

	if c := do(s, "POST", "/api/workstreams", "tok-a", `{"title":"z","starter":"nope"}`).Code; c != http.StatusBadRequest {
		t.Errorf("unknown starter = %d", c)
	}
	n := len(mustList(t, s, "tok-a"))
	if c := do(s, "POST", "/api/workstreams", "tok-a", `{"title":"z","autonomy":"extreme"}`).Code; c != http.StatusBadRequest {
		t.Errorf("bad autonomy = %d", c)
	}
	if got := len(mustList(t, s, "tok-a")); got != n {
		t.Errorf("invalid create left a workstream: %d -> %d", n, got)
	}
}

func mustList(t *testing.T, s *Server, tok string) []Workstream {
	t.Helper()
	var l []Workstream
	decodeData(t, do(s, "GET", "/api/workstreams", tok, "").Body.Bytes(), &l)
	return l
}
