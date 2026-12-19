package factory

// OFS §4 inheritance: factory.yaml workerDefaults → workers/<name>/worker.md
// → automations/<name>/automation.md.
//
//   - An omitted field inherits from the parent level.
//   - null on a nullable override (model, runner, networkPolicy, harness.type,
//     harness.model) inherits; null on a clearable field
//     (harness.reasoningLevel, harness.auth) clears.
//   - secrets, mcpServers and hooks replace the inherited value when declared;
//     [] or {} clears it.
//   - An automation's requiredRepos are added to its worker's.
//   - Factory-level hooks are appended after the effective worker hooks.
//   - x-agentorbit: factory.yaml's block, overlaid field by field by the
//     worker's (unset fields inherit).

func (p *parser) resolveInheritance() {
	f := p.f
	var defaults map[string]any
	if fd := p.docs["factory.yaml"]; fd != nil && !p.bad["factory.yaml"] {
		defaults, _ = fd.value.(map[string]any)["workerDefaults"].(map[string]any)
	}
	base := applyLevel(Effective{}, defaults)
	base.XAgentOrbit = f.XAgentOrbit

	for _, w := range f.Workers {
		e := applyLevel(base, w.front)
		e.RequiredRepos = decodeRepos(w.front["requiredRepos"])
		e.XAgentOrbit = f.XAgentOrbit.overlay(w.XAgentOrbit)
		e.Hooks = append(append([]HookSource{}, e.Hooks...), f.Hooks...)
		w.Effective = e
	}
	for _, a := range f.Automations {
		target := a.Worker
		if target == "" {
			if fm := f.Foreman(); fm != nil {
				target = fm.Name
			}
		}
		parent := base
		parent.Hooks = append(append([]HookSource{}, base.Hooks...), f.Hooks...)
		if w := f.Workers[target]; w != nil {
			parent = w.Effective
		}
		e := applyLevel(parent, a.front)
		// Hooks: an automation uses the effective hooks of its worker.
		e.Hooks = parent.Hooks
		e.RequiredRepos = append(append([]RepoRef{}, parent.RequiredRepos...), decodeRepos(a.front["requiredRepos"])...)
		a.Effective = e
	}
}

// applyLevel applies one level's fields (decoded YAML mapping) on top of
// parent. Hooks here are the worker-level list only; callers append factory
// hooks.
func applyLevel(parent Effective, m map[string]any) Effective {
	e := parent
	if m == nil {
		return e
	}
	if v, ok := m["model"]; ok {
		if s, isStr := v.(string); isStr {
			e.Harness = Harness{Model: s}
		}
	}
	if v, ok := m["harness"]; ok {
		if h, isMap := v.(map[string]any); isMap {
			e.Harness = mergeHarness(parent.Harness, h)
		}
	}
	if v, ok := m["runner"]; ok {
		if s, isStr := v.(string); isStr {
			e.Runner = s
		}
	}
	if v, ok := m["networkPolicy"]; ok {
		if np, isMap := v.(map[string]any); isMap {
			e.NetworkPolicy = &NetworkPolicy{}
			_ = convert(np, e.NetworkPolicy)
		}
	}
	if v, ok := m["secrets"]; ok {
		e.Secrets = []string{}
		_ = convert(v, &e.Secrets)
	}
	if v, ok := m["mcpServers"]; ok {
		e.MCPServers = map[string]MCPServer{}
		_ = convert(v, &e.MCPServers)
	}
	if v, ok := m["hooks"]; ok {
		e.Hooks = []HookSource{}
		_ = convert(v, &e.Hooks)
	}
	return e
}

func mergeHarness(parent Harness, h map[string]any) Harness {
	out := parent
	if v, ok := h["type"]; ok {
		if s, isStr := v.(string); isStr && s != parent.Type {
			// A different harness type discards the inherited settings.
			out = Harness{Type: s}
		}
	}
	if v, ok := h["model"]; ok {
		if s, isStr := v.(string); isStr {
			out.Model = s
		}
	}
	if v, ok := h["reasoningLevel"]; ok {
		s, _ := v.(string)
		out.ReasoningLevel = s // null or "" clears
	}
	if v, ok := h["auth"]; ok {
		if am, isMap := v.(map[string]any); isMap {
			out.Auth = &HarnessAuth{}
			_ = convert(am, out.Auth)
		} else {
			out.Auth = nil // null clears
		}
	}
	return out
}

func decodeRepos(v any) []RepoRef {
	if v == nil {
		return nil
	}
	var out []RepoRef
	_ = convert(v, &out)
	return out
}
