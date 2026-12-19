package factory

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// checkRules applies the SPEC.md cross-file rules that JSON Schema cannot
// express, plus AgentOrbit's runtime limits (Linux runners only, no shared
// components).
func (p *parser) checkRules() {
	f := p.f
	fd := p.docs["factory.yaml"]
	factoryOK := !p.bad["factory.yaml"]

	p.checkWorkers()

	if factoryOK {
		if len(f.CodeForges) > 1 {
			for i, r := range f.Repositories {
				if r.CodeForge == "" {
					p.add(fd.path, fd.lineAt("repositories", fmt.Sprint(i)),
						"repository %s/%s must declare codeForge because codeForges lists more than one forge", r.Owner, r.Name)
				}
			}
		}
		wd, _ := fd.value.(map[string]any)["workerDefaults"].(map[string]any)
		if r, ok := wd["runner"].(string); ok {
			p.checkRunnerRef(fd, r, "workerDefaults", "runner")
		}
		if f.Blueprint != nil {
			p.checkBlueprint(fd, f.Blueprint)
		}
	}

	for _, name := range sortedKeys(f.Workers) {
		w := f.Workers[name]
		d := p.docs[w.Path]
		if r, ok := w.front["runner"].(string); ok {
			p.checkRunnerRef(d, r, "runner")
		}
		if factoryOK {
			p.checkRequiredRepos(d, w.front)
		}
	}
	for _, name := range sortedKeys(f.Runners) {
		p.checkRunner(f.Runners[name])
	}
	for _, name := range sortedKeys(f.Automations) {
		p.checkAutomation(f.Automations[name], factoryOK)
	}
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// checkWorkers: at least one worker, exactly one foreman, spawnableBy rules,
// no shared-worker extends.
func (p *parser) checkWorkers() {
	f := p.f
	hasWorkerFile := false
	for path := range f.Files {
		if reWorker.MatchString(path) {
			hasWorkerFile = true
			break
		}
	}
	if !hasWorkerFile {
		p.add("", 0, "a factory needs at least one worker (workers/<name>/worker.md)")
		return
	}
	var foremen []*Worker
	for _, name := range sortedKeys(f.Workers) {
		w := f.Workers[name]
		d := p.docs[w.Path]
		if w.Role == RoleForeman {
			foremen = append(foremen, w)
		}
		if !reWorkerName.MatchString(name) {
			p.add(w.Path, 0, "worker directory name %q must be 1-48 characters: letters, digits, '.', '_' or '-', starting with a letter or digit", name)
		}
		if _, ok := w.front["extends"]; ok {
			p.add(w.Path, d.lineAt("extends"), "extends (shared workers) is not supported by AgentOrbit; copy the worker into this factory")
		}
		if _, ok := w.front["spawnableBy"]; ok {
			if f.Blueprint != nil {
				p.add(w.Path, d.lineAt("spawnableBy"), "spawnableBy must not be declared when factory.yaml defines a blueprint; the blueprint decides who spawns whom")
				continue
			}
			for i, s := range w.SpawnableBy {
				if _, ok := f.Workers[s]; !ok && !p.workerFileExists(s) {
					p.add(w.Path, d.lineAt("spawnableBy", fmt.Sprint(i)), "spawnableBy: no worker named %q (expected workers/%s/worker.md)", s, s)
				}
			}
		}
	}
	switch {
	case len(foremen) == 0 && len(f.Workers) > 0:
		p.add("", 0, "exactly one worker must declare workerRole: foreman; none does")
	case len(foremen) > 1:
		names := make([]string, len(foremen))
		for i, w := range foremen {
			names[i] = w.Name
		}
		for _, w := range foremen[1:] {
			p.add(w.Path, p.docs[w.Path].lineAt("workerRole"),
				"exactly one worker may declare workerRole: foreman; found %d (%s)", len(foremen), strings.Join(names, ", "))
		}
	}
}

func (p *parser) workerFileExists(name string) bool {
	_, ok := p.f.Files["workers/"+name+"/worker.md"]
	return ok
}

func (p *parser) checkRunnerRef(d *doc, runner string, tokens ...string) {
	if _, ok := p.f.Files["runners/"+runner+".yaml"]; !ok {
		p.add(d.path, d.lineAt(tokens...), "runner %q not found: expected runners/%s.yaml", runner, runner)
	}
}

func (p *parser) checkRequiredRepos(d *doc, front map[string]any) {
	list, _ := front["requiredRepos"].([]any)
	for i, item := range list {
		m, _ := item.(map[string]any)
		owner, name, forge := str(m, "owner"), str(m, "name"), str(m, "codeForge")
		matches := 0
		for _, r := range p.f.Repositories {
			if r.Owner == owner && r.Name == name && (forge == "" || r.CodeForge == forge) {
				matches++
			}
		}
		line := d.lineAt("requiredRepos", fmt.Sprint(i))
		switch {
		case matches == 0:
			p.add(d.path, line, "requiredRepos: %s/%s is not declared in factory.yaml repositories", owner, name)
		case matches > 1:
			p.add(d.path, line, "requiredRepos: %s/%s exists on several forges; declare codeForge", owner, name)
		}
	}
}

// checkRunner rejects what AgentOrbit cannot run: non-Linux platforms and
// computer use.
func (p *parser) checkRunner(r *Runner) {
	d := p.docs[r.Path]
	if os := r.Platform.OS; os != "" && os != "linux" {
		p.add(r.Path, d.lineAt("platform", "os"), "platform.os %q is not supported: AgentOrbit runs Linux containers only", os)
	}
	if r.Platform.Mac != nil {
		p.add(r.Path, d.lineAt("platform", "mac"), "platform.mac is not supported: AgentOrbit runs Linux containers only")
	}
	if r.Capabilities.ComputerUse {
		p.add(r.Path, d.lineAt("capabilities", "computerUse"), "capabilities.computerUse is not supported by AgentOrbit")
	}
}

func (p *parser) checkAutomation(a *Automation, factoryOK bool) {
	d := p.docs[a.Path]
	if a.Worker != "" {
		if _, ok := p.f.Workers[a.Worker]; !ok && !p.workerFileExists(a.Worker) {
			p.add(a.Path, d.lineAt("worker"), "worker %q not found: expected workers/%s/worker.md", a.Worker, a.Worker)
		}
	}
	if a.Stage != "" && factoryOK {
		if p.f.Blueprint == nil {
			p.add(a.Path, d.lineAt("stage"), "stage targets require a blueprint in factory.yaml")
		} else if !stageNames(p.f.Blueprint.Stages)[a.Stage] {
			p.add(a.Path, d.lineAt("stage"), "stage %q is not a blueprint stage", a.Stage)
		}
	}
	if r, ok := a.front["runner"].(string); ok {
		p.checkRunnerRef(d, r, "runner")
	}
	if factoryOK {
		p.checkRequiredRepos(d, a.front)
	}
	unnamed := 0
	for i, t := range a.Triggers {
		if t.Schedule != nil && (t.Schedule.Name == nil || strings.TrimSpace(*t.Schedule.Name) == "") {
			unnamed++
			if unnamed > 1 {
				p.add(a.Path, d.lineAt("triggers", fmt.Sprint(i), "schedule"), "at most one inline schedule per automation may omit schedule.name")
			}
		}
	}
}

func stageNames(stages []*Stage) map[string]bool {
	out := map[string]bool{}
	var walk func([]*Stage)
	walk = func(ss []*Stage) {
		for _, s := range ss {
			out[s.Name] = true
			walk(s.Stages)
		}
	}
	walk(stages)
	return out
}

// reWorkerName limits worker names to what template ids and paths accept.
var reWorkerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,47}$`)

var reservedStageNames = map[string]bool{"start": true, "end": true, "foreman": true}

// checkBlueprint applies SPEC.md §5.3.
func (p *parser) checkBlueprint(d *doc, b *Blueprint) {
	path := d.path
	if b.Extends != "" {
		p.add(path, d.lineAt("blueprint", "extends"), "blueprint extends (shared blueprints) is not supported by AgentOrbit; inline the blueprint")
		return
	}
	foreman := p.f.Foreman()
	if foreman != nil && b.Worker != foreman.Name {
		p.add(path, d.lineAt("blueprint", "worker"), "blueprint.worker must be the foreman worker %q, not %q", foreman.Name, b.Worker)
	}

	// Globally unique, well-formed stage names.
	seen := map[string]int{}
	var names func([]*Stage)
	names = func(ss []*Stage) {
		for _, s := range ss {
			if reservedStageNames[s.Name] {
				p.add(path, s.Line, "stage name %q is reserved", s.Name)
			}
			if strings.TrimSpace(s.Name) == "" || strings.Contains(s.Name, "/") {
				p.add(path, s.Line, "stage name %q must be non-empty and must not contain /", s.Name)
			}
			if first, dup := seen[s.Name]; dup {
				p.add(path, s.Line, "stage name %q is already used on line %d; stage names must be unique across the whole blueprint", s.Name, first)
			} else {
				seen[s.Name] = s.Line
			}
			names(s.Stages)
		}
	}
	names(b.Stages)

	foremanName := ""
	if foreman != nil {
		foremanName = foreman.Name
	}
	p.checkScope(d, "blueprint", b.Worker, b.Start, b.Stages, []string{b.Worker}, foremanName, 0)
}

// checkScope checks one scope's routing and staffing. ancestors holds the
// workers driving this scope and every enclosing scope.
func (p *parser) checkScope(d *doc, scope, scopeWorker string, start []Edge, stages []*Stage, ancestors []string, foreman string, depth int) {
	path := d.path
	siblings := map[string]*Stage{}
	for _, s := range stages {
		siblings[s.Name] = s
	}
	for _, e := range start {
		if e.Stage == "end" {
			p.add(path, e.Line, "%s: start.to must target a stage in the same scope, not end", scope)
		} else if siblings[e.Stage] == nil {
			p.add(path, e.Line, "%s: start.to targets unknown stage %q (stages in this scope: %s)", scope, e.Stage, stageList(stages))
		}
	}
	for _, s := range stages {
		for _, e := range s.To {
			if e.Stage != "end" && siblings[e.Stage] == nil {
				p.add(path, e.Line, "stage %q: to targets %q, which is not a stage in the same scope or end (stages in this scope: %s)",
					s.Name, e.Stage, stageList(stages))
			}
		}
		if s.Extends != "" {
			p.add(path, s.Line, "stage %q: extends (shared blueprints) is not supported by AgentOrbit", s.Name)
			continue
		}
		if s.Worker != "" {
			if strings.HasPrefix(s.Worker, "warp/") {
				p.add(path, s.Line, "stage %q: shared worker %q is not supported by AgentOrbit", s.Name, s.Worker)
			} else if _, ok := p.f.Workers[s.Worker]; !ok && !p.workerFileExists(s.Worker) {
				p.add(path, s.Line, "stage %q: worker %q not found: expected workers/%s/worker.md", s.Name, s.Worker, s.Worker)
			}
			if depth > 0 && foreman != "" && s.Worker == foreman {
				p.add(path, s.Line, "stage %q: the foreman %q must not be staffed inside a nested scope", s.Name, foreman)
			}
		}
		if s.PromptFile != "" {
			if _, ok := p.f.Files[strings.TrimPrefix(s.PromptFile, "./")]; !ok {
				p.add(path, s.Line, "stage %q: prompt file %q not found in the factory", s.Name, s.PromptFile)
			}
		}
		if len(s.Stages) > 0 || len(s.Start) > 0 {
			for _, a := range ancestors {
				if a == s.Worker {
					p.add(path, s.Line, "stage %q: worker %q already drives an enclosing scope; worker containment must be acyclic", s.Name, s.Worker)
					break
				}
			}
			p.checkScope(d, "stage "+fmt.Sprintf("%q", s.Name), s.Worker, s.Start, s.Stages,
				append(append([]string{}, ancestors...), s.Worker), foreman, depth+1)
		}
	}
	if !endReachable(start, stages) {
		line := d.lineAt("blueprint")
		if depth > 0 {
			line = 0
			for _, e := range start {
				line = e.Line
				break
			}
		}
		p.add(path, line, "%s: end is not reachable from start", scope)
	}
}

func stageList(ss []*Stage) string {
	n := make([]string, len(ss))
	for i, s := range ss {
		n[i] = s.Name
	}
	return strings.Join(n, ", ")
}

func endReachable(start []Edge, stages []*Stage) bool {
	byName := map[string]*Stage{}
	for _, s := range stages {
		byName[s.Name] = s
	}
	visited := map[string]bool{}
	queue := []string{}
	for _, e := range start {
		queue = append(queue, e.Stage)
	}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		if n == "end" {
			return true
		}
		if visited[n] {
			continue
		}
		visited[n] = true
		if s := byName[n]; s != nil {
			for _, e := range s.To {
				queue = append(queue, e.Stage)
			}
		}
	}
	return false
}
