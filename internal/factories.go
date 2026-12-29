package internal

import (
	"fmt"
	"io/fs"
	"log"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"agentorbit/internal/factory"
)

// Dependency direction: package internal imports internal/factory, never the
// reverse. The factory package parses, stores and compiles factories into
// plain CompiledWorker data; this file turns those into AgentTemplates.

// DefaultFactory is the factory a workstream uses when none is chosen, and
// the one workstreams created before factories existed are pinned to.
const DefaultFactory = "feature-work"

// FactoryTemplatesDir is where compiled factory templates (fv-*) are written:
// the shared templates directory, which sandboxes mount at
// /home/agent/.templates, or DataRoot/factory-templates without one.
func FactoryTemplatesDir(cfg *Config) string {
	if cfg.SharedTemplatesDir != "" {
		return cfg.SharedTemplatesDir
	}
	return filepath.Join(cfg.DataRoot, "factory-templates")
}

// InstallCompiled registers a compiled factory worker as an agent template.
func (r *TemplateRegistry) InstallCompiled(cw *factory.CompiledWorker) error {
	name := cw.FactoryName + " / " + cw.Worker
	r.Swap(cw.TemplateID, &AgentTemplate{
		ID:                     cw.TemplateID,
		Name:                   name,
		Description:            cw.Description,
		Model:                  cw.Model,
		CredentialRequirements: []string{"orchestrator"},
		Connectors:             cw.Connectors,
		Strategy:               "per-execution",
		Retention:              "session",
		ConfidenceThresholds:   &ConfidenceConfig{BypassReview: true},
		EgressAllow:            cw.EgressAllow,
		ActivityTimeout:        cw.ActivityTimeout,
		CeilingTimeout:         cw.CeilingTimeout,
		IdleTimeoutMinutes:     intPtr(cw.IdleTimeoutMinutes),
		Path:                   cw.Dir,
		Sandbox:                sandboxSpecFor(cw.Runner),
	})
	return nil
}

func intPtr(n int) *int { return &n }

// sandboxSpecFor turns a compiled runner into the template's container spec
// (nil: the default sandbox).
func sandboxSpecFor(r *factory.CompiledRunner) *SandboxSpec {
	if r == nil {
		return nil
	}
	s := &SandboxSpec{Image: r.Image, RegistrySecret: r.RegistrySecret, SetupCommands: r.SetupCommands, BootstrapCommands: r.BootstrapCommands}
	if r.VCPUs > 0 {
		s.CPUs = strconv.Itoa(r.VCPUs)
	}
	if r.MemoryGb > 0 {
		s.Memory = strconv.Itoa(r.MemoryGb) + "g"
	}
	if s.Image == "" && s.RegistrySecret == "" && s.CPUs == "" && s.Memory == "" && len(s.SetupCommands) == 0 && len(s.BootstrapCommands) == 0 {
		return nil
	}
	return s
}

// isFactoryTemplate reports whether id names a compiled factory template
// (these live outside TEMPLATES_DIR and are not reloaded by the watcher).
func isFactoryTemplate(id string) bool { return strings.HasPrefix(id, factory.TemplatePrefix) }

// SetupFactories creates the factory store and registry, seeds the built-in
// factories from builtins (may be nil), pins workstreams created before
// factories existed to the default factory's first version, and compiles
// every published or pinned version into templates.
func SetupFactories(store *Store, cfg *Config, templates *TemplateRegistry, builtins fs.FS) (*factory.Registry, error) {
	fstore, err := factory.NewStore(store.DB())
	if err != nil {
		return nil, err
	}
	reg := factory.NewRegistry(fstore, FactoryTemplatesDir(cfg), templates.InstallCompiled)
	if builtins != nil {
		if err := reg.Seed(builtins); err != nil {
			log.Printf("factories: seed: %v", err)
		}
	}
	if rec, err := fstore.Get(DefaultFactory); err == nil {
		if v1, err := fstore.VersionN(rec.ID, 1); err == nil {
			if n, err := store.PinUnpinnedWorkstreams(v1.ID); err != nil {
				log.Printf("factories: pin existing workstreams: %v", err)
			} else if n > 0 {
				log.Printf("factories: pinned %d existing workstreams to %s v1", n, DefaultFactory)
			}
		}
	}
	pinned, err := store.ReferencedFactoryVersions()
	if err != nil {
		log.Printf("factories: pinned versions: %v", err)
	}
	reg.LoadAll(pinned)
	return reg, nil
}

// factorySettings maps a factory's x-agentorbit block onto workstream
// settings keys (only the fields that are set).
func factorySettings(x factory.XAgentOrbit) map[string]any {
	m := map[string]any{}
	if x.Autonomy != "" {
		m["autonomy"] = x.Autonomy
	}
	if x.WorkerCap != nil {
		m["worker_cap"] = *x.WorkerCap
	}
	if x.MaxOpenPRs != nil {
		m["max_open_prs"] = *x.MaxOpenPRs
	}
	if len(x.HostLabels) > 0 {
		m["host_labels"] = x.HostLabels
	}
	return m
}

// FactorySummary is what the creation wizard lists (GET /api/factories).
type FactorySummary struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	BuiltIn     bool           `json:"built_in"`
	Version     int            `json:"version"`
	VersionID   string         `json:"version_id"`
	GoalPrompt  string         `json:"goal_prompt"`
	GoalHints   []string       `json:"goal_hints"`
	Settings    map[string]any `json:"settings"`
	Workers     []string       `json:"workers"`
	FactoryConnectors
}

// FactoryConnectors is what the factory API says about a factory's catalog
// MCP servers. The factory package lists them; whether each is in the
// catalog is known only here.
type FactoryConnectors struct {
	// Connectors: x-agentorbit.connectors plus remote mcpServers names
	// (optional), sorted by name.
	Connectors []factory.Need `json:"connectors"`
	// UnknownConnectors are the names that are not in the catalog.
	UnknownConnectors []string `json:"unknown_connectors"`
	// LegacyMCPWarnings explain remote mcpServers entries whose url and
	// headers are not used.
	LegacyMCPWarnings []string `json:"legacy_mcp_warnings"`
}

// knownFunc reports whether a name is in the connectors catalog (nil: the
// catalog is not available, so nothing is reported unknown).
type knownFunc func(name string) bool

func factoryConnectors(f *factory.Factory, known knownFunc) FactoryConnectors {
	fc := FactoryConnectors{Connectors: f.ConnectorNeeds(), UnknownConnectors: []string{}, LegacyMCPWarnings: f.LegacyMCPWarnings()}
	if known != nil {
		for _, n := range fc.Connectors {
			if !known(n.Name) {
				fc.UnknownConnectors = append(fc.UnknownConnectors, n.Name)
			}
		}
	}
	return fc
}

// publishedFactory is one factory record with its compiled published version.
type publishedFactory struct {
	Record   *factory.Record
	Compiled *factory.Compiled
}

// eachPublished returns every factory with a published version that
// compiles, in store order. Versions that fail to compile are skipped (and
// logged).
func eachPublished(reg *factory.Registry) ([]publishedFactory, error) {
	list, err := reg.Store().List()
	if err != nil {
		return nil, err
	}
	var out []publishedFactory
	for _, rec := range list {
		if rec.PublishedVersionID == "" {
			continue
		}
		c, err := reg.Ensure(rec.PublishedVersionID)
		if err != nil {
			log.Printf("factories: %s: %v", rec.Name, err)
			continue
		}
		out = append(out, publishedFactory{Record: rec, Compiled: c})
	}
	return out, nil
}

// publishedFactories lists every factory with a published version, sorted by
// title. Versions that fail to compile are skipped (and logged).
func publishedFactories(reg *factory.Registry, known knownFunc) ([]FactorySummary, error) {
	list, err := eachPublished(reg)
	if err != nil {
		return nil, err
	}
	out := []FactorySummary{}
	for _, pf := range list {
		rec, c := pf.Record, pf.Compiled
		f := c.Factory
		hints := f.XAgentOrbit.GoalHints
		if hints == nil {
			hints = []string{}
		}
		workers := make([]string, 0, len(c.Workers))
		for n := range c.Workers {
			workers = append(workers, n)
		}
		sort.Strings(workers)
		out = append(out, FactorySummary{
			ID: rec.ID, Name: rec.Name, Title: f.Name, Description: f.Description, BuiltIn: rec.BuiltIn,
			Version: c.Version.N, VersionID: c.Version.ID, GoalPrompt: f.XAgentOrbit.GoalPrompt, GoalHints: hints,
			Settings: factorySettings(f.XAgentOrbit), Workers: workers, FactoryConnectors: factoryConnectors(f, known),
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Title < out[j].Title })
	return out, nil
}

// factoryNeed is one connector a published factory lists.
type factoryNeed struct {
	Factory  string // factory name (its id in URLs)
	Name     string // catalog server name
	Required bool
}

// publishedConnectorNeeds lists the connectors of every published factory,
// sorted by factory then server name. Drafts don't count: they don't run.
func publishedConnectorNeeds(reg *factory.Registry) ([]factoryNeed, error) {
	if reg == nil {
		return nil, nil
	}
	list, err := eachPublished(reg)
	if err != nil {
		return nil, err
	}
	var out []factoryNeed
	for _, pf := range list {
		for _, n := range pf.Compiled.Factory.ConnectorNeeds() {
			out = append(out, factoryNeed{Factory: pf.Record.Name, Name: n.Name, Required: n.Required})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Factory != out[j].Factory {
			return out[i].Factory < out[j].Factory
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// compiledFor returns the compiled factory version a workstream is pinned to.
func (w *WorkstreamManager) compiledFor(ws *Workstream) (*factory.Compiled, error) {
	if w.factories == nil {
		return nil, fmt.Errorf("%w: workstream is pinned to a factory version but factories are not enabled", ErrInvalidWorkstream)
	}
	return w.factories.Ensure(ws.FactoryVersionID)
}

// SetFactories enables factory-driven workstreams.
func (w *WorkstreamManager) SetFactories(r *factory.Registry) { w.factories = r }

// Factories returns the factory registry (nil when not enabled).
func (w *WorkstreamManager) Factories() *factory.Registry { return w.factories }
