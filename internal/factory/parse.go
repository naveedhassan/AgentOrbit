package factory

import (
	"encoding/json"
	"fmt"
	"path"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// File patterns of the OFS directory layout (SPEC.md §2).
var (
	reWorker     = regexp.MustCompile(`^workers/([^/]+)/worker\.md$`)
	reRunner     = regexp.MustCompile(`^runners/([^/]+)\.yaml$`)
	reAutomation = regexp.MustCompile(`^automations/([^/]+)/automation\.md$`)
	reWebhook    = regexp.MustCompile(`^webhooks/([^/]+)\.yaml$`)
	reScorer     = regexp.MustCompile(`^scorers/([^/]+)/scorer\.md$`)
	reSuite      = regexp.MustCompile(`^benchmarks/([^/]+)/suite\.yaml$`)
	reTask       = regexp.MustCompile(`^benchmarks/([^/]+)/tasks/([^/]+)\.yaml$`)
	reYML        = regexp.MustCompile(`^(runners|webhooks)/[^/]+\.yml$|^factory\.yml$`)
)

// parser carries the state of one Parse call.
type parser struct {
	f     *Factory
	docs  map[string]*doc // parsed YAML documents by path
	bad   map[string]bool // paths whose parse or schema check failed
	probs []Problem
}

func (p *parser) add(path string, line int, format string, args ...any) {
	p.probs = append(p.probs, Problem{Path: path, Line: line, Message: fmt.Sprintf(format, args...)})
}

// Parse parses and validates an OFS 0.2.0 factory tree given as
// factory-relative slash paths → contents. It returns the parsed factory
// (nil when factory.yaml is missing or unreadable) and every problem found;
// the factory is valid only when no problems are returned. Problems are
// sorted by path and line.
func Parse(files map[string][]byte) (*Factory, []Problem) {
	p := &parser{docs: map[string]*doc{}, bad: map[string]bool{}}
	clean := map[string][]byte{}
	for name, b := range files {
		cp, ok := cleanPath(name)
		if !ok {
			p.add(name, 0, "invalid path: must be relative, use / separators and contain no .. segments")
			continue
		}
		if isText(cp) {
			b = normalizeNewlines(b)
		}
		clean[cp] = b
	}
	f := &Factory{
		Files:       clean,
		Workers:     map[string]*Worker{},
		Runners:     map[string]*Runner{},
		Automations: map[string]*Automation{},
	}
	p.f = f

	src, ok := clean["factory.yaml"]
	if !ok {
		p.add("factory.yaml", 0, "factory.yaml is required at the factory root")
		return nil, p.sorted()
	}
	fd := p.parseYAMLFile("factory.yaml", src)
	if fd == nil {
		return nil, p.sorted()
	}
	top := fd.value.(map[string]any)
	sv, _ := top["schemaVersion"].(string)
	if sv != SchemaVersion {
		line := fd.lineAt("schemaVersion")
		if _, has := top["schemaVersion"]; !has {
			p.add("factory.yaml", line, "schemaVersion is required and must be %q", SchemaVersion)
		} else {
			p.add("factory.yaml", line, "unsupported schemaVersion %v: only %q is supported", jsonText(top["schemaVersion"]), SchemaVersion)
		}
		return nil, p.sorted()
	}
	p.schema(kindFactory, fd)

	names := make([]string, 0, len(clean))
	for n := range clean {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		b := clean[name]
		switch {
		case reWorker.MatchString(name):
			if d := p.parseFrontmatterFile(name, b); d != nil {
				p.schema(kindWorker, d)
			}
		case reAutomation.MatchString(name):
			if d := p.parseFrontmatterFile(name, b); d != nil {
				p.schema(kindAutomation, d)
			}
		case reScorer.MatchString(name):
			if d := p.parseFrontmatterFile(name, b); d != nil {
				p.schema(kindScorer, d)
				if strings.TrimSpace(d.body) == "" {
					p.add(name, 0, "scorer rubric (the Markdown body) must not be empty")
				}
			}
		case reRunner.MatchString(name):
			if d := p.parseYAMLFile(name, b); d != nil {
				p.schema(kindRunner, d)
			}
		case reWebhook.MatchString(name):
			if d := p.parseYAMLFile(name, b); d != nil {
				p.schema(kindWebhook, d)
			}
		case reSuite.MatchString(name):
			if d := p.parseYAMLFile(name, b); d != nil {
				p.schema(kindBenchmarkSuite, d)
			}
		case reTask.MatchString(name):
			if d := p.parseYAMLFile(name, b); d != nil {
				p.schema(kindBenchmarkTask, d)
			}
		case reYML.MatchString(name):
			p.add(name, 0, "OFS files use the .yaml extension")
		}
	}

	p.decodeFactory(fd)
	for _, name := range names {
		d := p.docs[name]
		if d == nil {
			continue
		}
		if m := reWorker.FindStringSubmatch(name); m != nil {
			// Decoded even after schema problems so role and x-agentorbit
			// rules still report; decoding is tolerant of wrong types.
			p.decodeWorker(m[1], d)
		} else if p.bad[name] {
			continue
		} else if m := reRunner.FindStringSubmatch(name); m != nil {
			p.decodeRunner(m[1], d)
		} else if m := reAutomation.FindStringSubmatch(name); m != nil {
			p.decodeAutomation(m[1], d)
		}
	}
	p.checkRules()
	p.resolveInheritance()
	p.checkConnectors()
	return f, p.sorted()
}

func (p *parser) sorted() []Problem {
	sort.SliceStable(p.probs, func(i, j int) bool {
		if p.probs[i].Path != p.probs[j].Path {
			return p.probs[i].Path < p.probs[j].Path
		}
		return p.probs[i].Line < p.probs[j].Line
	})
	return p.probs
}

func cleanPath(name string) (string, bool) {
	if name == "" || strings.Contains(name, "\\") || strings.HasPrefix(name, "/") {
		return "", false
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return "", false
		}
	}
	c := path.Clean(name)
	if c == "." {
		return "", false
	}
	return c, true
}

func isText(name string) bool {
	switch path.Ext(name) {
	case ".yaml", ".yml", ".md", ".txt", ".json":
		return true
	}
	return false
}

func (p *parser) parseYAMLFile(name string, b []byte) *doc {
	d, probs := parseYAML(name, b, 0)
	p.probs = append(p.probs, probs...)
	if d == nil {
		p.bad[name] = true
		return nil
	}
	p.docs[name] = d
	return d
}

func (p *parser) parseFrontmatterFile(name string, b []byte) *doc {
	front, body, ok := splitFrontmatter(string(b))
	if !ok {
		p.bad[name] = true
		p.add(name, 1, "file must start with a --- line and contain a closing --- line around the YAML frontmatter")
		return nil
	}
	d, probs := parseYAML(name, []byte(front), 1)
	p.probs = append(p.probs, probs...)
	if d == nil {
		p.bad[name] = true
		return nil
	}
	d.body = body
	p.docs[name] = d
	return d
}

func (p *parser) schema(kind string, d *doc) {
	if probs := validateSchema(kind, d); len(probs) > 0 {
		p.probs = append(p.probs, probs...)
		p.bad[d.path] = true
	}
}

// --- decoding ---------------------------------------------------------------

// convert copies a JSON-compatible value into out.
func convert(v any, out any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func jsonText(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func str(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// extensions returns the x-* keys of m other than x-agentorbit.
func extensions(m map[string]any) map[string]any {
	var out map[string]any
	for k, v := range m {
		if strings.HasPrefix(k, "x-") && k != ExtensionKey {
			if out == nil {
				out = map[string]any{}
			}
			out[k] = v
		}
	}
	return out
}

func (p *parser) decodeFactory(d *doc) {
	f := p.f
	m := d.value.(map[string]any)
	f.SchemaVersion = str(m, "schemaVersion")
	f.Extensions = extensions(m)
	f.XAgentOrbit = p.decodeX(d)
	if p.bad[d.path] {
		return
	}
	f.Name = str(m, "name")
	f.Description = str(m, "description")
	_ = convert(m["codeForges"], &f.CodeForges)
	_ = convert(m["repositories"], &f.Repositories)
	_ = convert(m["secrets"], &f.Secrets)
	_ = convert(m["mcpServers"], &f.MCPServers)
	_ = convert(m["hooks"], &f.Hooks)
	if np, ok := m["networkPolicy"].(map[string]any); ok {
		f.NetworkPolicy = &NetworkPolicy{}
		_ = convert(np, f.NetworkPolicy)
	}
	if bn := d.nodeAt("blueprint"); bn != nil {
		f.Blueprint = decodeBlueprint(d, bn)
	}
}

// decodeX strictly decodes the x-agentorbit block of a document.
func (p *parser) decodeX(d *doc) XAgentOrbit {
	var x XAgentOrbit
	n := d.nodeAt(ExtensionKey)
	if n == nil || (n.Kind == yaml.ScalarNode && n.ShortTag() == "!!null") {
		return x
	}
	if n.Kind != yaml.MappingNode {
		p.add(d.path, d.line(n), "%s must be a mapping", ExtensionKey)
		return x
	}
	known := map[string]bool{}
	t := reflect.TypeOf(x)
	for i := 0; i < t.NumField(); i++ {
		known[strings.Split(t.Field(i).Tag.Get("yaml"), ",")[0]] = true
	}
	ok := true
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i]
		if !known[k.Value] {
			names := make([]string, 0, len(known))
			for kk := range known {
				names = append(names, kk)
			}
			sort.Strings(names)
			p.add(d.path, d.line(k), "%s: unknown key %q (allowed: %s)", ExtensionKey, k.Value, strings.Join(names, ", "))
			ok = false
		}
	}
	if !ok {
		return XAgentOrbit{}
	}
	// Decode key by key so every bad value is reported.
	xv := reflect.ValueOf(&x).Elem()
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		for fi := 0; fi < t.NumField(); fi++ {
			if strings.Split(t.Field(fi).Tag.Get("yaml"), ",")[0] != k.Value {
				continue
			}
			field := xv.Field(fi)
			if err := v.Decode(field.Addr().Interface()); err != nil {
				msg := err.Error()
				if te, isTE := err.(*yaml.TypeError); isTE && len(te.Errors) > 0 {
					msg = te.Errors[0]
				}
				msg = regexp.MustCompile(`^line \d+: `).ReplaceAllString(msg, "")
				p.add(d.path, d.line(k), "%s.%s: %s", ExtensionKey, k.Value, msg)
				field.Set(reflect.Zero(field.Type()))
			}
		}
	}
	at := func(key string) int { return d.lineAt(ExtensionKey, key) }
	if x.Autonomy != "" && x.Autonomy != "low" && x.Autonomy != "medium" && x.Autonomy != "high" {
		p.add(d.path, at("autonomy"), "%s.autonomy must be low, medium or high", ExtensionKey)
	}
	if x.WorkerCap != nil && *x.WorkerCap < 1 {
		p.add(d.path, at("workerCap"), "%s.workerCap must be at least 1", ExtensionKey)
	}
	if x.MaxOpenPRs != nil && *x.MaxOpenPRs < 0 {
		p.add(d.path, at("maxOpenPRs"), "%s.maxOpenPRs must not be negative", ExtensionKey)
	}
	if x.IdleTimeoutMinutes != nil && (*x.IdleTimeoutMinutes < 0 || *x.IdleTimeoutMinutes > MaxIdleTimeoutMinutes) {
		p.add(d.path, at("idleTimeoutMinutes"), "%s.idleTimeoutMinutes must be between 0 and %d", ExtensionKey, MaxIdleTimeoutMinutes)
	}
	if x.ActivityTimeout != nil && x.ActivityTimeout.Duration <= 0 {
		p.add(d.path, at("activityTimeout"), "%s.activityTimeout must be positive", ExtensionKey)
	}
	if x.CeilingTimeout != nil && x.CeilingTimeout.Duration <= 0 {
		p.add(d.path, at("ceilingTimeout"), "%s.ceilingTimeout must be positive", ExtensionKey)
	}
	p.checkConnectorSpec(d, &x)
	return x
}

func decodeBlueprint(d *doc, n *yaml.Node) *Blueprint {
	b := &Blueprint{Line: d.line(n)}
	if n.Kind != yaml.MappingNode {
		return b
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], resolveAlias(n.Content[i+1])
		switch k.Value {
		case "extends":
			b.Extends = v.Value
		case "worker":
			b.Worker = v.Value
		case "start":
			b.Start = decodeEdges(d, mapValue(v, "to"))
		case "stages":
			b.Stages = decodeStages(d, v)
		}
	}
	return b
}

func mapValue(n *yaml.Node, key string) *yaml.Node {
	n = resolveAlias(n)
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return resolveAlias(n.Content[i+1])
		}
	}
	return nil
}

func decodeEdges(d *doc, n *yaml.Node) []Edge {
	if n == nil {
		return nil
	}
	switch n.Kind {
	case yaml.ScalarNode:
		return []Edge{{Stage: n.Value, Line: d.line(n)}}
	case yaml.SequenceNode:
		var out []Edge
		for _, c := range n.Content {
			c = resolveAlias(c)
			e := Edge{Line: d.line(c)}
			if s := mapValue(c, "stage"); s != nil {
				e.Stage = s.Value
			}
			if w := mapValue(c, "when"); w != nil {
				e.When = w.Value
			}
			out = append(out, e)
		}
		return out
	}
	return nil
}

func decodeStages(d *doc, n *yaml.Node) []*Stage {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	var out []*Stage
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], resolveAlias(n.Content[i+1])
		s := &Stage{Name: k.Value, Line: d.line(k)}
		if v.Kind == yaml.MappingNode {
			for j := 0; j+1 < len(v.Content); j += 2 {
				fk, fv := v.Content[j], resolveAlias(v.Content[j+1])
				switch fk.Value {
				case "displayName":
					s.DisplayName = scalar(fv)
				case "description":
					s.Description = scalar(fv)
				case "worker":
					s.Worker = fv.Value
				case "extends":
					s.Extends = fv.Value
				case "inputs":
					s.Inputs = fv.Value
				case "outputs":
					s.Outputs = fv.Value
				case "prompt":
					if fv.Kind == yaml.ScalarNode {
						s.Prompt = fv.Value
					} else if file := mapValue(fv, "file"); file != nil {
						s.PromptFile = file.Value
					}
				case "gates":
					if fv.Kind == yaml.MappingNode {
						for g := 0; g+1 < len(fv.Content); g += 2 {
							gv := fv.Content[g+1]
							gate := Gate{Name: fv.Content[g].Value}
							if w := mapValue(gv, "when"); w != nil {
								gate.When = w.Value
							}
							if pr := mapValue(gv, "prompt"); pr != nil {
								gate.Prompt = pr.Value
							}
							if o := mapValue(gv, "outputs"); o != nil {
								gate.Outputs = o.Value
							}
							s.Gates = append(s.Gates, gate)
						}
					}
				case "to":
					s.To = decodeEdges(d, fv)
				case "start":
					s.Start = decodeEdges(d, mapValue(fv, "to"))
				case "stages":
					s.Stages = decodeStages(d, fv)
				}
			}
		}
		out = append(out, s)
	}
	return out
}

func scalar(n *yaml.Node) string {
	if n == nil || n.Kind != yaml.ScalarNode || n.ShortTag() == "!!null" {
		return ""
	}
	return n.Value
}

func (p *parser) decodeWorker(name string, d *doc) {
	m := d.value.(map[string]any)
	w := &Worker{
		Name:        name,
		Path:        d.path,
		Role:        RoleCustom,
		Description: str(m, "description"),
		Prompt:      d.body,
		Extensions:  extensions(m),
		front:       m,
	}
	if r := str(m, "workerRole"); r != "" {
		w.Role = r
	}
	if v, ok := m["spawnableBy"]; ok {
		w.SpawnableBy = []string{}
		_ = convert(v, &w.SpawnableBy)
	}
	w.XAgentOrbit = p.decodeX(d)
	p.f.Workers[name] = w
}

func (p *parser) decodeRunner(name string, d *doc) {
	r := &Runner{}
	if d.root != nil {
		if err := d.root.Decode(r); err != nil {
			p.add(d.path, 0, "%v", err)
			return
		}
	}
	r.Name, r.Path = name, d.path
	r.XAgentOrbit = p.decodeRunnerX(d)
	p.f.Runners[name] = r
}

// decodeRunnerX strictly decodes a runner's x-agentorbit block.
func (p *parser) decodeRunnerX(d *doc) RunnerX {
	var x RunnerX
	n := d.nodeAt(ExtensionKey)
	if n == nil || (n.Kind == yaml.ScalarNode && n.ShortTag() == "!!null") {
		return x
	}
	if n.Kind != yaml.MappingNode {
		p.add(d.path, d.line(n), "%s must be a mapping", ExtensionKey)
		return x
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if k.Value != "bootstrapCommands" {
			p.add(d.path, d.line(k), "%s: unknown key %q (allowed in a runner: bootstrapCommands)", ExtensionKey, k.Value)
			continue
		}
		if err := v.Decode(&x.BootstrapCommands); err != nil {
			p.add(d.path, d.line(k), "%s.bootstrapCommands must be a list of strings", ExtensionKey)
			x.BootstrapCommands = nil
			continue
		}
		for j, c := range x.BootstrapCommands {
			if strings.TrimSpace(c) == "" {
				p.add(d.path, d.line(v.Content[j]), "%s.bootstrapCommands: command %d is empty", ExtensionKey, j+1)
			}
		}
	}
	return x
}

func (p *parser) decodeAutomation(name string, d *doc) {
	a := &Automation{}
	if d.root != nil {
		if err := d.root.Decode(a); err != nil {
			p.add(d.path, 0, "%v", err)
			return
		}
	}
	a.Name, a.Path, a.Prompt, a.front = name, d.path, d.body, d.value.(map[string]any)
	p.f.Automations[name] = a
}
