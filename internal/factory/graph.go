package factory

// Graph is a JSON view of a blueprint for the UI (which never parses YAML).
// Stages of nested scopes list their scope; edges from a scope's start use
// From "start" with that scope, and edges to "end" use To "end".
type Graph struct {
	Stages []GraphStage `json:"stages"`
	Edges  []GraphEdge  `json:"edges"`
	Gates  []GraphGate  `json:"gates"`
}

// GraphStage is one stage.
type GraphStage struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName,omitempty"`
	Scope       string `json:"scope"`  // enclosing nested-scope stage ("" for the root)
	Worker      string `json:"worker"` //
	Inline      bool   `json:"inline"` // runs in the scope worker's own session
	Nested      bool   `json:"nested"` // has its own start and stages
	Line        int    `json:"line"`   // factory.yaml line of the stage key
}

// GraphEdge is one transition.
type GraphEdge struct {
	Scope string `json:"scope"`
	From  string `json:"from"`
	To    string `json:"to"`
	When  string `json:"when,omitempty"`
	Line  int    `json:"line"`
}

// GraphGate is one human gate on a stage.
type GraphGate struct {
	Stage   string `json:"stage"`
	Name    string `json:"name"`
	When    string `json:"when,omitempty"`
	Prompt  string `json:"prompt"`
	Outputs string `json:"outputs"`
}

// BlueprintGraph returns the graph of f's blueprint, or nil when f has none.
func BlueprintGraph(f *Factory) *Graph {
	if f == nil || f.Blueprint == nil || f.Blueprint.Extends != "" {
		return nil
	}
	g := &Graph{Stages: []GraphStage{}, Edges: []GraphEdge{}, Gates: []GraphGate{}}
	var scope func(name, worker string, start []Edge, stages []*Stage)
	scope = func(name, worker string, start []Edge, stages []*Stage) {
		for _, e := range start {
			g.Edges = append(g.Edges, GraphEdge{Scope: name, From: "start", To: e.Stage, When: e.When, Line: e.Line})
		}
		for _, s := range stages {
			nested := len(s.Stages) > 0 || len(s.Start) > 0
			g.Stages = append(g.Stages, GraphStage{Name: s.Name, DisplayName: s.DisplayName, Scope: name, Worker: s.Worker,
				Inline: s.Worker == worker && !nested, Nested: nested, Line: s.Line})
			for _, gate := range s.Gates {
				g.Gates = append(g.Gates, GraphGate{Stage: s.Name, Name: gate.Name, When: gate.When, Prompt: gate.Prompt, Outputs: gate.Outputs})
			}
			for _, e := range s.To {
				g.Edges = append(g.Edges, GraphEdge{Scope: name, From: s.Name, To: e.Stage, When: e.When, Line: e.Line})
			}
			if nested {
				scope(s.Name, s.Worker, s.Start, s.Stages)
			}
		}
	}
	b := f.Blueprint
	scope("", b.Worker, b.Start, b.Stages)
	return g
}
