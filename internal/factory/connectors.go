package factory

// Connectors: the catalog MCP servers a factory's agents may call through the
// orchestrator's /mcp-proxy. The catalog itself (internal/connectors) is not
// visible here, so whether a name is in it is checked where a factory is
// shown or used, not when it is parsed.
//
//	factory.yaml  x-agentorbit.connectors: {github: required, sentry: optional}
//	worker.md     x-agentorbit.connectors: [github]   narrows; [] = none; absent = all
//
// Older factories declare remote servers under OFS mcpServers with their own
// url and headers. Those names still count, as optional connectors; the url
// and headers are dropped (agents reach the catalog entry of the same name)
// and LegacyMCPWarnings says so. stdio (command) entries are problems: a
// sandbox can't run them.

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// BuiltinMCPServer is the MCP service the orchestrator serves in-process.
// Every worker gets it; it is never a connector.
const BuiltinMCPServer = "orchestrator"

// ConnectorProxyURL is where a compiled opencode.json points a connector:
// the orchestrator's MCP proxy (the sandbox entrypoint rewrites the base).
func ConnectorProxyURL(name string) string {
	return "http://orchestrator:8080/mcp-proxy/" + name + "/sse"
}

// Connector requirement values in factory.yaml.
const (
	ConnectorRequired = "required"
	ConnectorOptional = "optional"
)

// reConnectorName is the catalog's name rule (internal/connectors).
var reConnectorName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Need is one connector a factory lists.
type Need struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
}

// ConnectorSpec is x-agentorbit.connectors in either form. Needs is the map
// form (factory.yaml), sorted by name; Names the list form (worker.md), in
// written order. List says which form was written.
type ConnectorSpec struct {
	Needs []Need
	Names []string
	List  bool
}

// UnmarshalYAML decodes either form. Values are not checked here (the parser
// reports them with their lines): a map value other than "required" counts
// as optional.
func (s *ConnectorSpec) UnmarshalYAML(n *yaml.Node) error {
	n = resolveAlias(n)
	switch n.Kind {
	case yaml.MappingNode:
		s.List, s.Needs, s.Names = false, []Need{}, nil
		for i := 0; i+1 < len(n.Content); i += 2 {
			v := resolveAlias(n.Content[i+1])
			s.Needs = append(s.Needs, Need{Name: n.Content[i].Value, Required: v.Kind == yaml.ScalarNode && v.Value == ConnectorRequired})
		}
		sort.SliceStable(s.Needs, func(i, j int) bool { return s.Needs[i].Name < s.Needs[j].Name })
		return nil
	case yaml.SequenceNode:
		s.List, s.Needs, s.Names = true, nil, []string{}
		for _, c := range n.Content {
			c = resolveAlias(c)
			if c.Kind != yaml.ScalarNode {
				return fmt.Errorf("must be a list of server names")
			}
			s.Names = append(s.Names, c.Value)
		}
		return nil
	}
	return fmt.Errorf("must be a map of server name to required or optional (factory.yaml) or a list of server names (worker.md)")
}

// MarshalJSON writes the form that was written: {name: required|optional}
// or [names].
func (s ConnectorSpec) MarshalJSON() ([]byte, error) {
	if s.List {
		names := s.Names
		if names == nil {
			names = []string{}
		}
		return json.Marshal(names)
	}
	m := map[string]string{}
	for _, n := range s.Needs {
		m[n.Name] = ConnectorOptional
		if n.Required {
			m[n.Name] = ConnectorRequired
		}
	}
	return json.Marshal(m)
}

// remoteNames returns the sorted names of the remote (url) entries of an
// mcpServers map, without the built-in service.
func remoteNames(m map[string]MCPServer) []string {
	var out []string
	for _, name := range sortedKeys(m) {
		if m[name].URL != "" && name != BuiltinMCPServer {
			out = append(out, name)
		}
	}
	return out
}

// declaredNeeds is factory.yaml's map form (nil when absent or a list).
func (f *Factory) declaredNeeds() []Need {
	if s := f.XAgentOrbit.Connectors; s != nil && !s.List {
		return s.Needs
	}
	return nil
}

// workerNeeds is what w may be given: the factory's connectors plus the
// remote mcpServers names in w's effective configuration (optional), sorted
// by name.
func (f *Factory) workerNeeds(w *Worker) []Need {
	return mergeNeeds(f.declaredNeeds(), remoteNames(w.Effective.MCPServers))
}

func mergeNeeds(declared []Need, legacy []string) []Need {
	byName := map[string]Need{}
	for _, n := range declared {
		byName[n.Name] = n
	}
	for _, name := range legacy {
		if _, ok := byName[name]; !ok {
			byName[name] = Need{Name: name}
		}
	}
	out := make([]Need, 0, len(byName))
	for _, name := range sortedKeys(byName) {
		out = append(out, byName[name])
	}
	return out
}

// WorkerConnectors returns the connectors w's agents may call, sorted: its
// x-agentorbit.connectors list intersected with its needs, or all its needs
// when it has no list. Never nil.
func (f *Factory) WorkerConnectors(w *Worker) []string {
	needs := f.workerNeeds(w)
	out := []string{}
	if s := w.XAgentOrbit.Connectors; s != nil && s.List {
		want := map[string]bool{}
		for _, n := range s.Names {
			want[n] = true
		}
		for _, n := range needs {
			if want[n.Name] {
				out = append(out, n.Name)
			}
		}
		return out
	}
	for _, n := range needs {
		out = append(out, n.Name)
	}
	return out
}

// ConnectorNeeds lists every connector the factory uses, sorted by name:
// factory.yaml's x-agentorbit.connectors, plus each remote mcpServers name a
// worker has (optional unless the map says otherwise). Never nil.
func (f *Factory) ConnectorNeeds() []Need {
	return mergeNeeds(f.declaredNeeds(), f.legacyNames())
}

// legacyNames are the remote mcpServers names of any worker, sorted.
func (f *Factory) legacyNames() []string {
	seen := map[string]bool{}
	for _, w := range f.Workers {
		for _, n := range remoteNames(w.Effective.MCPServers) {
			seen[n] = true
		}
	}
	return sortedKeys(seen)
}

// LegacyMCPWarnings explains, per remote mcpServers name, that its url and
// headers are not used. Never nil.
func (f *Factory) LegacyMCPWarnings() []string {
	out := []string{}
	for _, n := range f.legacyNames() {
		out = append(out, fmt.Sprintf("mcpServers.%s: its url and headers are ignored; agents reach the connectors catalog entry named %q "+
			"(optional unless %s.connectors says required). Declare it under %s.connectors instead.", n, n, ExtensionKey, ExtensionKey))
	}
	return out
}

// checkConnectorSpec validates a decoded x-agentorbit.connectors against its
// node: the form fits the file, values are required or optional, names are
// catalog names. A spec in the wrong form is dropped (set to nil).
func (p *parser) checkConnectorSpec(d *doc, x *XAgentOrbit) {
	if x.Connectors == nil {
		return
	}
	n := d.nodeAt(ExtensionKey, "connectors")
	if n == nil {
		return
	}
	key := ExtensionKey + ".connectors"
	at := func(tokens ...string) int {
		return d.lineAt(append([]string{ExtensionKey, "connectors"}, tokens...)...)
	}
	isFactory := d.path == "factory.yaml"
	switch {
	case isFactory && x.Connectors.List:
		p.add(d.path, at(), "%s in factory.yaml must be a map of server name to required or optional (for example github: required); a list of names is the worker form", key)
		x.Connectors = nil
		return
	case !isFactory && !x.Connectors.List:
		p.add(d.path, at(), "%s in a worker must be a list of server names from factory.yaml (for example [github]); say required or optional in factory.yaml", key)
		x.Connectors = nil
		return
	}
	checkName := func(name string, line int) {
		switch {
		case name == BuiltinMCPServer:
			p.add(d.path, line, "%s: %q is built in and every worker gets it; don't list it", key, name)
		case !reConnectorName.MatchString(name):
			p.add(d.path, line, "%s: %q is not a valid server name (letters, digits, '.', '_' or '-', starting with a letter or digit, at most 64)", key, name)
		}
	}
	if x.Connectors.List {
		seen := map[string]bool{}
		for i, c := range n.Content {
			line := at(fmt.Sprint(i))
			name := resolveAlias(c).Value
			checkName(name, line)
			if seen[name] {
				p.add(d.path, line, "%s: %q is listed twice", key, name)
			}
			seen[name] = true
		}
		return
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], resolveAlias(n.Content[i+1])
		line := d.line(k)
		checkName(k.Value, line)
		if v.Kind != yaml.ScalarNode || (v.Value != ConnectorRequired && v.Value != ConnectorOptional) {
			val := v.Value
			if v.Kind != yaml.ScalarNode {
				val = "a " + map[yaml.Kind]string{yaml.MappingNode: "map", yaml.SequenceNode: "list"}[v.Kind]
			} else {
				val = fmt.Sprintf("%q", val)
			}
			p.add(d.path, line, "%s.%s must be required or optional, not %s", key, k.Value, val)
		}
	}
}

// checkConnectors applies the rules that need inheritance resolved: a
// worker's list names only connectors it can have, and no mcpServers entry
// runs a local command.
func (p *parser) checkConnectors() {
	f := p.f
	for _, name := range sortedKeys(f.Workers) {
		w := f.Workers[name]
		s := w.XAgentOrbit.Connectors
		if s == nil || !s.List {
			continue
		}
		d := p.docs[w.Path]
		have := map[string]bool{}
		var names []string
		for _, n := range f.workerNeeds(w) {
			have[n.Name] = true
			names = append(names, n.Name)
		}
		for i, c := range s.Names {
			if have[c] || c == BuiltinMCPServer || !reConnectorName.MatchString(c) {
				continue // the last two are reported by checkConnectorSpec
			}
			offered := "it lists none"
			if len(names) > 0 {
				offered = "it lists " + strings.Join(names, ", ")
			}
			p.add(w.Path, d.lineAt(ExtensionKey, "connectors", fmt.Sprint(i)),
				"%s.connectors: %q is not one of the factory's connectors (%s); add it to factory.yaml %s.connectors first",
				ExtensionKey, c, offered, ExtensionKey)
		}
	}

	// stdio servers, wherever an mcpServers map is declared.
	if fd := p.docs["factory.yaml"]; fd != nil {
		top, _ := fd.value.(map[string]any)
		p.checkStdio(fd, top, "mcpServers")
		wd, _ := top["workerDefaults"].(map[string]any)
		p.checkStdio(fd, wd, "workerDefaults", "mcpServers")
	}
	for _, name := range sortedKeys(f.Workers) {
		w := f.Workers[name]
		p.checkStdio(p.docs[w.Path], w.front, "mcpServers")
	}
	for _, name := range sortedKeys(f.Automations) {
		a := f.Automations[name]
		p.checkStdio(p.docs[a.Path], a.front, "mcpServers")
	}
}

// checkStdio reports each command (stdio) entry of the mcpServers map at the
// token path (its last token is looked up in m).
func (p *parser) checkStdio(d *doc, m map[string]any, tokens ...string) {
	if d == nil || m == nil {
		return
	}
	servers, _ := m[tokens[len(tokens)-1]].(map[string]any)
	for _, name := range sortedKeys(servers) {
		e, _ := servers[name].(map[string]any)
		if _, ok := e["command"]; !ok {
			continue
		}
		p.add(d.path, d.lineAt(append(append([]string{}, tokens...), name)...),
			"mcpServers.%s runs a local command (stdio), which AgentOrbit sandboxes can't run; "+
				"use a server from the Connectors catalog instead (list it under %s.connectors)", name, ExtensionKey)
	}
}
