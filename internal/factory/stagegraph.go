package factory

import (
	"sort"
	"strings"
)

// StageEnd is the target of an edge that leaves the blueprint (root scope end).
const StageEnd = "end"

// StageGraph is a blueprint flattened for running: only leaf stages, with
// qualified names (a stage in a nested scope is "<scope>/<stage>", e.g.
// "work/implement"). Entering a nested scope stage enters the targets of its
// start; a scope's end follows the scope stage's own edges in the parent, so
// every edge leads to a leaf stage or to StageEnd.
type StageGraph struct {
	Foreman string                 // the factory's foreman worker
	Start   []StageEdge            // edges of the root start
	Stages  map[string]*GraphLeaf  // by qualified name
	Order   []string               // qualified names in declaration order
	edges   map[string][]StageEdge // from qualified leaf name
}

// GraphLeaf is one runnable stage.
type GraphLeaf struct {
	Name        string // qualified
	DisplayName string
	Worker      string
	Inline      bool // run by the foreman itself (Worker == Foreman)
	Prompt      string
	PromptFile  string
	Inputs      string
	Outputs     string
	Gates       []Gate
}

// StageEdge is a transition to a qualified leaf stage or StageEnd. When joins
// the conditions crossed on the way ("a; then b" when an inner scope's end
// continues on an outer edge).
type StageEdge struct {
	Stage string `json:"stage"`
	When  string `json:"when,omitempty"`
}

// Edges returns the transitions out of a stage ("" = the blueprint start).
func (g *StageGraph) Edges(from string) []StageEdge {
	if from == "" {
		return g.Start
	}
	return g.edges[from]
}

// Stage returns a leaf stage by qualified name (nil for StageEnd or unknown).
func (g *StageGraph) Stage(name string) *GraphLeaf { return g.Stages[name] }

// Allows reports whether to is a declared edge out of from.
func (g *StageGraph) Allows(from, to string) bool {
	for _, e := range g.Edges(from) {
		if e.Stage == to {
			return true
		}
	}
	return false
}

// First is the stage a new task starts in: the first target of start.
func (g *StageGraph) First() string {
	for _, e := range g.Start {
		if e.Stage != StageEnd {
			return e.Stage
		}
	}
	return ""
}

// Summary describes the graph for the foreman's prompt.
func (g *StageGraph) Summary() string {
	var b strings.Builder
	b.WriteString("start → " + edgeList(g.Start))
	for _, n := range g.Order {
		s := g.Stages[n]
		who := s.Worker
		if s.Inline {
			who += ", you run it yourself"
		}
		b.WriteString("\n- " + n + " (" + who + ")")
		var gates []string
		for _, gt := range s.Gates {
			if gt.When != "" {
				gates = append(gates, gt.Name+" (open it with open_gate when: "+gt.When+")")
			} else {
				gates = append(gates, gt.Name+" (opens on entry)")
			}
		}
		if len(gates) > 0 {
			b.WriteString("; gates: " + strings.Join(gates, ", "))
		}
		b.WriteString(" → " + edgeList(g.edges[n]))
	}
	return b.String()
}

func edgeList(es []StageEdge) string {
	parts := make([]string, 0, len(es))
	for _, e := range es {
		if e.When != "" {
			parts = append(parts, e.Stage+" when "+e.When)
		} else {
			parts = append(parts, e.Stage)
		}
	}
	return strings.Join(parts, " | ")
}

// NewStageGraph flattens f's blueprint (nil when f has none).
func NewStageGraph(f *Factory) *StageGraph {
	if f == nil || f.Blueprint == nil || f.Blueprint.Extends != "" {
		return nil
	}
	g := &StageGraph{Stages: map[string]*GraphLeaf{}, edges: map[string][]StageEdge{}}
	if fm := f.Foreman(); fm != nil {
		g.Foreman = fm.Name
	}

	// scope is one level of nesting: its qualified prefix, its stages by
	// name, and how its end continues (the parent scope's edges of the
	// scope stage; nil at the root, where end is StageEnd).
	type scope struct {
		prefix string
		stages map[string]*Stage
		parent *scope
		owner  *Stage // the nested stage this scope belongs to (nil at the root)
	}
	newScope := func(prefix string, stages []*Stage, parent *scope, owner *Stage) *scope {
		m := map[string]*Stage{}
		for _, s := range stages {
			m[s.Name] = s
		}
		return &scope{prefix: prefix, stages: m, parent: parent, owner: owner}
	}
	qualify := func(sc *scope, name string) string {
		if sc.prefix == "" {
			return name
		}
		return sc.prefix + "/" + name
	}
	nested := func(s *Stage) bool { return len(s.Stages) > 0 || len(s.Start) > 0 }
	join := func(a, b string) string {
		switch {
		case a == "":
			return b
		case b == "":
			return a
		}
		return a + "; then " + b
	}

	// resolve expands one edge of scope sc into edges to leaves or StageEnd.
	var resolve func(sc *scope, e Edge, when string, seen map[string]bool) []StageEdge
	resolve = func(sc *scope, e Edge, when string, seen map[string]bool) []StageEdge {
		when = join(when, e.When)
		if e.Stage == StageEnd {
			if sc.parent == nil {
				return []StageEdge{{Stage: StageEnd, When: when}}
			}
			key := "end:" + sc.prefix
			if seen[key] {
				return nil
			}
			seen[key] = true
			var out []StageEdge
			for _, pe := range sc.owner.To {
				out = append(out, resolve(sc.parent, pe, when, seen)...)
			}
			return out
		}
		s := sc.stages[e.Stage]
		if s == nil {
			return nil // the validator reports unknown targets
		}
		if !nested(s) {
			return []StageEdge{{Stage: qualify(sc, s.Name), When: when}}
		}
		key := "scope:" + qualify(sc, s.Name)
		if seen[key] {
			return nil
		}
		seen[key] = true
		inner := newScope(qualify(sc, s.Name), s.Stages, sc, s)
		var out []StageEdge
		for _, se := range s.Start {
			out = append(out, resolve(inner, se, when, seen)...)
		}
		return out
	}

	var walk func(sc *scope, stages []*Stage)
	walk = func(sc *scope, stages []*Stage) {
		for _, s := range stages {
			if nested(s) {
				walk(newScope(qualify(sc, s.Name), s.Stages, sc, s), s.Stages)
				continue
			}
			name := qualify(sc, s.Name)
			g.Stages[name] = &GraphLeaf{Name: name, DisplayName: s.DisplayName, Worker: s.Worker,
				Inline: s.Worker == g.Foreman, Prompt: s.Prompt, PromptFile: s.PromptFile,
				Inputs: s.Inputs, Outputs: s.Outputs, Gates: s.Gates}
			g.Order = append(g.Order, name)
			var out []StageEdge
			for _, e := range s.To {
				out = append(out, resolve(sc, e, "", map[string]bool{})...)
			}
			g.edges[name] = dedupeEdges(out)
		}
	}
	root := newScope("", f.Blueprint.Stages, nil, nil)
	walk(root, f.Blueprint.Stages)
	var start []StageEdge
	for _, e := range f.Blueprint.Start {
		start = append(start, resolve(root, e, "", map[string]bool{})...)
	}
	g.Start = dedupeEdges(start)
	return g
}

func dedupeEdges(es []StageEdge) []StageEdge {
	seen := map[StageEdge]bool{}
	out := make([]StageEdge, 0, len(es))
	for _, e := range es {
		if !seen[e] {
			seen[e] = true
			out = append(out, e)
		}
	}
	return out
}

// StageNames lists the qualified leaf names, sorted (for error messages).
func (g *StageGraph) StageNames() []string {
	out := append([]string(nil), g.Order...)
	sort.Strings(out)
	return out
}

// StagePrompt is a stage's prompt text: inline, or the content of its prompt
// file in the factory.
func (f *Factory) StagePrompt(s *GraphLeaf) string {
	if s == nil {
		return ""
	}
	if s.PromptFile != "" && f != nil {
		return strings.TrimSpace(string(f.Files[strings.TrimPrefix(s.PromptFile, "./")]))
	}
	return strings.TrimSpace(s.Prompt)
}

// Graph returns the compiled factory's stage graph (nil without a blueprint).
func (c *Compiled) Graph() *StageGraph {
	c.graphOnce.Do(func() { c.graph = NewStageGraph(c.Factory) })
	return c.graph
}
