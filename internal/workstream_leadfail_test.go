package internal

import (
	"errors"
	"strings"
	"testing"
)

// newRunnerWorkstream publishes a factory whose foreman runs on a runner
// image and creates a workstream pinned to it.
func newRunnerWorkstream(t *testing.T, w *wsEnv) (*Workstream, string) {
	t.Helper()
	fs := w.ws.Factories().Store()
	rec, err := fs.Create("nogit", "", false)
	if err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		"factory.yaml":           "schemaVersion: \"0.2.0\"\nname: NoGit\nrepositories: []\nworkerDefaults: {model: m, runner: plain}\n",
		"workers/boss/worker.md": "---\nworkerRole: foreman\n---\nLead.\n",
		"runners/plain.yaml":     "platform:\n  os: linux\n  linux: {dockerImage: \"ubuntu:24.04\"}\n",
	} {
		if _, err := fs.SaveFile(rec.ID, path, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	v, err := fs.Publish(rec.ID)
	if err != nil {
		t.Fatalf("publish: %v %v", err, v.Problems)
	}
	ws, err := w.ws.CreateWorkstreamFrom("", "No git", "", "build it", v.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ws, rec.ID
}

func TestLeadFailureMarksWorkstreamFailedAndRetryStartsANewLead(t *testing.T) {
	w := newWSEnv(t)
	ws, factoryID := newRunnerWorkstream(t, w)
	lead := w.get(t, ws.LeadExecutionID)

	// The entrypoint exits 42: not retryable, the lead fails at startup.
	w.o.handleExecutionError(lead, &SandboxSetupError{Code: ExitPreflight, Detail: "agentorbit: image lacks: git."})

	got, _ := w.store.GetWorkstream(ws.ID)
	if got.State != WorkstreamFailed {
		t.Fatalf("workstream state = %q, want failed", got.State)
	}
	acts, err := w.store.ListActivity(ws.ID, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	var card *Activity
	for i := range acts {
		if acts[i].Name == ActivityLeadFailed {
			card = &acts[i]
		}
	}
	if card == nil {
		t.Fatalf("no lead_failed activity in %+v", acts)
	}
	for _, want := range []string{"The lead couldn't start", "runner plain", "image ubuntu:24.04", "image lacks: git"} {
		if !strings.Contains(card.Summary, want) {
			t.Errorf("card %q lacks %q", card.Summary, want)
		}
	}
	agents, _ := w.ws.ListAgents(ws.ID)
	if len(agents) != 1 || !strings.Contains(agents[0].Error, "image lacks: git") {
		t.Errorf("agents = %+v, want the lead's error", agents)
	}

	// Resume or pause cannot bring back a lead that is gone; archive can.
	admin := &User{ID: "admin", IsAdmin: true}
	if _, err := w.ws.SetStateFor(admin, ws.ID, WorkstreamActive); err == nil || !strings.Contains(err.Error(), "Retry") {
		t.Errorf("setting a failed workstream active: err = %v, want the Retry hint", err)
	}
	if _, err := w.ws.SetStateFor(admin, ws.ID, WorkstreamPaused); err == nil {
		t.Error("pausing a failed workstream: want an error")
	}

	// A newer published version is offered, and only that one is accepted.
	fs := w.ws.Factories().Store()
	if _, err := fs.SaveFile(factoryID, "runners/plain.yaml", []byte("platform:\n  os: linux\n  linux: {dockerImage: \"ubuntu:24.04\"}\nx-agentorbit:\n  bootstrapCommands: [\"apt-get install -y git\"]\n")); err != nil {
		t.Fatal(err)
	}
	v2, err := fs.Publish(factoryID)
	if err != nil {
		t.Fatal(err)
	}
	pinned, newer := w.ws.PinnedAndNewer(got)
	if pinned == nil || pinned.N != 1 || newer == nil || newer.ID != v2.ID || newer.N != 2 {
		t.Fatalf("pinned %+v newer %+v", pinned, newer)
	}
	if _, err := w.ws.RetryLead(ws.ID, "not-a-version"); !errors.Is(err, ErrInvalidWorkstream) {
		t.Errorf("retry on an unknown version: err = %v", err)
	}
	re, err := w.ws.RetryLead(ws.ID, v2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if re.State != WorkstreamActive || re.FactoryVersionID != v2.ID || re.LeadExecutionID == lead.ID {
		t.Errorf("after retry: %+v", re)
	}
	if _, err := w.ws.RetryLead(ws.ID, ""); !errors.Is(err, ErrNotFailed) {
		t.Errorf("second retry: err = %v, want ErrNotFailed", err)
	}
	// The new lead runs the new version's runner with its bootstrap.
	c, _ := w.ws.Factories().Ensure(v2.ID)
	if r := c.Workers[c.Foreman].Runner; r == nil || len(r.BootstrapCommands) != 1 {
		t.Errorf("v2 foreman runner = %+v", r)
	}

	// The old lead failing again later changes nothing: it was replaced.
	w.ws.onLeadFailed(ws.ID, lead)
	if again, _ := w.store.GetWorkstream(ws.ID); again.State != WorkstreamActive {
		t.Errorf("stale lead failure moved the workstream to %q", again.State)
	}
}

func TestRunnerBootstrapCommandsReachTheContainer(t *testing.T) {
	spec := &SandboxSpec{Image: "ubuntu:24.04", BootstrapCommands: []string{"apt-get install -y git"}}
	r := resolveSandbox(spec, "af-sandbox:latest", SandboxLimits{}, SandboxLimits{}, true)
	if !r.Toolbox || !r.Setup {
		t.Errorf("bootstrap-only runner must start as root with the toolbox: %+v", r)
	}
	var env string
	for _, e := range r.Env {
		if strings.HasPrefix(e, "BOOTSTRAP_COMMANDS=") {
			env = e
		}
		if strings.HasPrefix(e, "SETUP_COMMANDS=") {
			t.Errorf("no setup commands were given: %s", e)
		}
	}
	if env != `BOOTSTRAP_COMMANDS=["apt-get install -y git"]` {
		t.Errorf("env = %q", env)
	}
}

func TestSettleAllMarksWorkstreamsWhoseLeadAlreadyFailed(t *testing.T) {
	w := newWSEnv(t)
	ws, _ := newRunnerWorkstream(t, w)
	lead := w.get(t, ws.LeadExecutionID)
	// Failed with no hook (as before lead failures were tracked).
	w.setState(t, lead, StateFailed, map[string]any{"error": "image lacks: git"})
	w.ws.SettleAll()
	if got, _ := w.store.GetWorkstream(ws.ID); got.State != WorkstreamFailed {
		t.Errorf("state = %q, want failed", got.State)
	}
}

func TestLeadFailureTextSaysFailedOnceTheLeadHadASession(t *testing.T) {
	w := newWSEnv(t)
	ws, _ := newRunnerWorkstream(t, w)
	lead := w.get(t, ws.LeadExecutionID)
	lead.SessionID = "ses_1"
	lead.Error = "boom"
	if got := w.ws.leadFailureText(ws, lead); !strings.HasPrefix(got, "The lead failed (runner plain, image ubuntu:24.04): boom") {
		t.Errorf("text = %q", got)
	}
}
