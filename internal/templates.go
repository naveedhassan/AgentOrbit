package internal

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/robfig/cron/v3"
)

type TemplateRegistry struct {
	mu           sync.RWMutex
	templates    map[string]*AgentTemplate
	triggerIndex map[string]*AgentTemplate
	OnReload     []func()
	templatesDir string
}

func NewTemplateRegistry() *TemplateRegistry {
	return &TemplateRegistry{
		templates:    make(map[string]*AgentTemplate),
		triggerIndex: make(map[string]*AgentTemplate),
	}
}

func (r *TemplateRegistry) LoadTemplates(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("read templates dir: %w", err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.templatesDir = root

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		tmpl, err := loadTemplate(filepath.Join(root, entry.Name()))
		if err != nil {
			return fmt.Errorf("load template %s: %w", entry.Name(), err)
		}
		r.templates[tmpl.ID] = tmpl
		r.indexTriggers(tmpl)
	}
	return nil
}

func (r *TemplateRegistry) indexTriggers(tmpl *AgentTemplate) {
	for _, trigger := range tmpl.Triggers {
		for _, eventType := range trigger.EventFilter {
			key := trigger.Source + "/" + eventType
			r.triggerIndex[key] = tmpl
		}
	}
}

func (r *TemplateRegistry) RemoveIndex(tmpl *AgentTemplate) {
	for _, trigger := range tmpl.Triggers {
		for _, eventType := range trigger.EventFilter {
			key := trigger.Source + "/" + eventType
			delete(r.triggerIndex, key)
		}
	}
}

func (r *TemplateRegistry) Get(id string) *AgentTemplate {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.templates[id]
}

func (r *TemplateRegistry) List() []*AgentTemplate {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]*AgentTemplate, 0, len(r.templates))
	for _, t := range r.templates {
		result = append(result, t)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].ID < result[j].ID
	})
	return result
}

func (r *TemplateRegistry) Exists(id string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.templates[id]
	return ok
}

func (r *TemplateRegistry) Resolve(source, eventType string) *AgentTemplate {
	r.mu.RLock()
	defer r.mu.RUnlock()
	key := source + "/" + eventType
	if tmpl, ok := r.triggerIndex[key]; ok {
		return tmpl
	}
	key = source + "/*"
	if tmpl, ok := r.triggerIndex[key]; ok {
		return tmpl
	}
	return nil
}

// Swap installs (or replaces) a template, then runs the reload hooks. The
// hooks run after the lock is released: they read the registry (the
// scheduler lists templates), and calling them under the write lock
// deadlocks.
func (r *TemplateRegistry) Swap(id string, tmpl *AgentTemplate) {
	r.mu.Lock()
	if existing, ok := r.templates[id]; ok {
		r.RemoveIndex(existing)
	}
	r.templates[id] = tmpl
	r.indexTriggers(tmpl)
	hooks := r.hooksLocked()
	r.mu.Unlock()
	runHooks(hooks)
}

// Remove marks a template deleted, then runs the reload hooks (unlocked, as Swap).
func (r *TemplateRegistry) Remove(id string) {
	r.mu.Lock()
	if existing, ok := r.templates[id]; ok {
		existing.Deleted = true
		r.RemoveIndex(existing)
	}
	hooks := r.hooksLocked()
	r.mu.Unlock()
	runHooks(hooks)
}

func (r *TemplateRegistry) hooksLocked() []func() {
	return append([]func(){}, r.OnReload...)
}

func runHooks(hooks []func()) {
	for _, h := range hooks {
		h()
	}
}

func (r *TemplateRegistry) RegisterOnReload(handler func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.OnReload = append(r.OnReload, handler)
}

func (r *TemplateRegistry) LoadTemplate(id string) (*AgentTemplate, error) {
	dir := filepath.Join(r.templatesDir, id)
	return loadTemplate(dir)
}

func loadTemplate(dir string) (*AgentTemplate, error) {
	path := filepath.Join(dir, "template.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read template.json: %w", err)
	}

	tmpl := &AgentTemplate{}
	if err := json.Unmarshal(data, tmpl); err != nil {
		return nil, fmt.Errorf("parse template.json: %w", err)
	}
	tmpl.Path = dir
	for name := range RemoteMCPServers(dir) {
		tmpl.Connectors = append(tmpl.Connectors, name)
	}
	sort.Strings(tmpl.Connectors)
	return tmpl, nil
}

// builtinMCPService is the MCP service the orchestrator serves in-process;
// it is not a catalog server.
const builtinMCPService = "orchestrator"

// RemoteMCPServers returns the remote entries (name → url) of the mcp map in
// dir/opencode.json, without the built-in orchestrator service. These are
// the servers an old-style template's agents call through /mcp-proxy.
func RemoteMCPServers(dir string) map[string]string {
	data, err := os.ReadFile(filepath.Join(dir, "opencode.json"))
	if err != nil {
		return nil
	}
	var oc struct {
		MCP map[string]struct {
			Type string `json:"type"`
			URL  string `json:"url"`
		} `json:"mcp"`
	}
	if json.Unmarshal(data, &oc) != nil {
		return nil
	}
	out := map[string]string{}
	for name, e := range oc.MCP {
		if name == builtinMCPService || e.Type == "local" || (e.Type != "remote" && e.URL == "") {
			continue
		}
		out[name] = e.URL
	}
	return out
}

func ValidateTemplate(path string) []error {
	var errs []error

	tmplPath := filepath.Join(path, "template.json")
	tmplData, err := os.ReadFile(tmplPath)
	if err != nil {
		errs = append(errs, fmt.Errorf("template.json: %w", err))
		return errs
	}
	var raw map[string]any
	if err := json.Unmarshal(tmplData, &raw); err != nil {
		errs = append(errs, fmt.Errorf("template.json: invalid JSON: %w", err))
		return errs
	}

	tmpl := &AgentTemplate{}
	if err := json.Unmarshal(tmplData, tmpl); err != nil {
		errs = append(errs, fmt.Errorf("template.json: parse: %w", err))
	} else {
		if tmpl.ID == "" {
			errs = append(errs, fmt.Errorf("template.json: missing required field 'id'"))
		}
		if tmpl.Name == "" {
			errs = append(errs, fmt.Errorf("template.json: missing required field 'name'"))
		}
	}

	agentsPath := filepath.Join(path, "AGENTS.md")
	if _, err := os.Stat(agentsPath); err != nil {
		errs = append(errs, fmt.Errorf("AGENTS.md: %w", err))
	}

	ocPath := filepath.Join(path, "opencode.json")
	if ocData, err := os.ReadFile(ocPath); err != nil {
		errs = append(errs, fmt.Errorf("opencode.json: %w", err))
	} else {
		var oc struct {
			MCPServers map[string]struct {
				Type string `json:"type"`
				URL  string `json:"url"`
			} `json:"mcp"`
		}
		if err := json.Unmarshal(ocData, &oc); err != nil {
			errs = append(errs, fmt.Errorf("opencode.json: invalid JSON: %w", err))
		}
		for svc, srv := range oc.MCPServers {
			if srv.URL == "" {
				errs = append(errs, fmt.Errorf("opencode.json: mcpServers.%s has empty url", svc))
			}
		}
	}

	if tmpl != nil && len(tmpl.CredentialRequirements) > 0 {
		for _, cred := range tmpl.CredentialRequirements {
			if cred == "" {
				errs = append(errs, fmt.Errorf("template.json: credentials_required contains empty entry"))
			}
		}
		hasOC := false
		if ocData, err := os.ReadFile(ocPath); err == nil {
			var oc struct {
				MCPServers map[string]any `json:"mcp"`
			}
			if err := json.Unmarshal(ocData, &oc); err == nil && len(oc.MCPServers) > 0 {
				hasOC = true
			}
		}
		if !hasOC {
			errs = append(errs, fmt.Errorf("template.json: credentials_required set but no MCP servers in opencode.json"))
		}
	}

	if tmpl != nil {
		for i, trigger := range tmpl.Triggers {
			if trigger.Source == "" {
				errs = append(errs, fmt.Errorf("template.json: triggers[%d].source is required", i))
			}
			if len(trigger.EventFilter) == 0 {
				errs = append(errs, fmt.Errorf("template.json: triggers[%d].event_filter is required", i))
			}
		}
	}

	if tmpl != nil && tmpl.CronExpr != "" {
		if _, err := cron.ParseStandard(tmpl.CronExpr); err != nil {
			errs = append(errs, fmt.Errorf("template.json: cron_expr %q: %w", tmpl.CronExpr, err))
		}
	}

	return errs
}
