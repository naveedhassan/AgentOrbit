package internal

import (
	"strings"
	"testing"
)

// askLeadAt runs ask_lead from a running worker at the given autonomy and
// returns the worker execution, the tool result and the lead's undelivered events.
func askLeadAt(t *testing.T, level string) (*wsEnv, *Workstream, *Execution, map[string]any, []WorkstreamEvent) {
	t.Helper()
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	if err := w.store.PatchSettings(ws.ID, map[string]any{"autonomy": level}); err != nil {
		t.Fatal(err)
	}
	ex, worker := w.runningWorker(t, ws, lead)
	res, err := w.call(t, worker, "ask_lead", `{"question":"Which logging lib?"}`)
	if err != nil {
		t.Fatal(err)
	}
	events, _ := w.store.UndeliveredEvents(ws.ID)
	return w, ws, ex, res.(map[string]any), events
}

func TestAskLeadLowGoesToHuman(t *testing.T) {
	w, _, ex, res, events := askLeadAt(t, AutonomyLow)
	if res["status"] != "waiting_for_user" {
		t.Errorf("result = %v", res)
	}
	for _, e := range events {
		if e.Kind == EventAgentQuestion {
			t.Errorf("low autonomy must not route to the lead: %+v", e)
		}
	}
	got := w.get(t, ex.ID)
	if got.State != StateAwaitingApproval || got.PendingAction == nil || got.PendingAction.Question != "Which logging lib?" {
		t.Errorf("worker = %s %+v", got.State, got.PendingAction)
	}
}

func TestAskLeadMediumAndHighGoToLead(t *testing.T) {
	for _, level := range []string{AutonomyMedium, AutonomyHigh} {
		w, _, ex, res, events := askLeadAt(t, level)
		if res["status"] != "waiting_for_lead" {
			t.Errorf("%s: result = %v", level, res)
		}
		if len(events) != 1 || events[0].Kind != EventAgentQuestion || !strings.Contains(events[0].Payload, ex.ID) {
			t.Fatalf("%s: events = %+v", level, events)
		}
		if got := w.get(t, ex.ID); got.State == StateAwaitingApproval {
			t.Errorf("%s: worker must not wait on the human", level)
		}
		if msg := summarizeEvents(events); !strings.Contains(msg, "agent_question") || !strings.Contains(msg, "Which logging lib?") {
			t.Errorf("%s: summary = %s", level, msg)
		}
	}
}

func TestAskLeadIsWorkerOnlyAndNeedsQuestion(t *testing.T) {
	w := newWSEnv(t)
	ws, lead := w.newWorkstream(t, "10.0.0.2")
	if _, err := w.call(t, lead, "ask_lead", `{"question":"x"}`); err == nil {
		t.Error("lead may not call ask_lead")
	}
	_, worker := w.runningWorker(t, ws, lead)
	if _, err := w.call(t, worker, "ask_lead", `{"question":"  "}`); err == nil {
		t.Error("empty question must fail")
	}
}

func TestAutonomyTextInLeadPromptAndAutoMerge(t *testing.T) {
	ws := &Workstream{Title: "T", Goal: "g"}
	for level, want := range map[string]string{AutonomyLow: "Autonomy: low", AutonomyMedium: "Autonomy: medium", AutonomyHigh: "Autonomy: high"} {
		if p := leadPrompt(ws, level); !strings.Contains(p, want) {
			t.Errorf("%s prompt lacks %q: %s", level, want, p)
		}
	}
	if AutoMergeEligible(WorkstreamSettings{Autonomy: AutonomyMedium}) || !AutoMergeEligible(WorkstreamSettings{Autonomy: AutonomyHigh}) {
		t.Error("only high autonomy is auto-merge eligible")
	}
}

func TestAutonomyLeadStartedWithConfiguredLevel(t *testing.T) {
	w := newWSEnv(t)
	ws, err := w.ws.CreateWorkstream("", "Two", "https://github.com/o/r", "goal")
	if err != nil {
		t.Fatal(err)
	}
	// New workstreams default to low; the prompt says so.
	if p := string(w.get(t, ws.LeadExecutionID).Params); !strings.Contains(p, "Autonomy: low") {
		t.Errorf("lead prompt = %s", p)
	}
}
