package factory

import (
	"reflect"
	"testing"
)

func fullGraph(t *testing.T) (*Factory, *StageGraph) {
	t.Helper()
	f, problems := Parse(mustRead(t, "testdata/valid/full"))
	if len(problems) > 0 {
		t.Fatalf("parse: %v", problems)
	}
	g := NewStageGraph(f)
	if g == nil {
		t.Fatal("no graph")
	}
	return f, g
}

func TestStageGraphFlattensNestedScopes(t *testing.T) {
	f, g := fullGraph(t)
	if want := []string{"triage", "work/implement", "work/review"}; !reflect.DeepEqual(g.Order, want) {
		t.Fatalf("stages = %v, want %v", g.Order, want)
	}
	if g.Foreman != "lead" || !g.Stage("triage").Inline || g.Stage("work/implement").Inline {
		t.Errorf("inline: foreman %q, triage %v, implement %v", g.Foreman, g.Stage("triage").Inline, g.Stage("work/implement").Inline)
	}
	if g.Stage("work") != nil {
		t.Error("a nested scope stage is not runnable")
	}
	if got := f.StagePrompt(g.Stage("work/implement")); got != "Implement the change." {
		t.Errorf("file prompt = %q", got)
	}
	if got := f.StagePrompt(g.Stage("triage")); got != "Decide what to do." {
		t.Errorf("inline prompt = %q", got)
	}
	if gates := g.Stage("work/review").Gates; len(gates) != 1 || gates[0].Name != "approve" {
		t.Errorf("review gates = %+v", gates)
	}
}

func TestStageGraphEdges(t *testing.T) {
	_, g := fullGraph(t)
	if got := g.Edges(""); !reflect.DeepEqual(got, []StageEdge{{Stage: "triage"}}) {
		t.Errorf("start = %+v", got)
	}
	if g.First() != "triage" {
		t.Errorf("first = %q", g.First())
	}
	// Entering the nested scope "work" enters its start target.
	want := []StageEdge{{Stage: "work/implement", When: "the request is actionable"}, {Stage: StageEnd, When: "nothing to do"}}
	if got := g.Edges("triage"); !reflect.DeepEqual(got, want) {
		t.Errorf("triage edges = %+v, want %+v", got, want)
	}
	if got := g.Edges("work/implement"); !reflect.DeepEqual(got, []StageEdge{{Stage: "work/review"}}) {
		t.Errorf("implement edges = %+v", got)
	}
	// The scope's end returns to the parent edge (work → end).
	want = []StageEdge{{Stage: StageEnd, When: "approved"}, {Stage: "work/implement", When: "rejected"}}
	if got := g.Edges("work/review"); !reflect.DeepEqual(got, want) {
		t.Errorf("review edges = %+v, want %+v", got, want)
	}
	if !g.Allows("work/review", "work/implement") || g.Allows("triage", "work/review") {
		t.Error("Allows disagrees with Edges")
	}
}

func TestStageGraphNilWithoutBlueprint(t *testing.T) {
	f, problems := Parse(mustRead(t, "testdata/valid/minimal"))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	if NewStageGraph(f) != nil {
		t.Error("graph for a factory without blueprint")
	}
}
