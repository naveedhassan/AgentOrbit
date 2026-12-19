package factory

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"sort"
	"sync"
)

// Installer receives each compiled worker so the caller can register it as an
// agent template (package internal swaps it into its TemplateRegistry).
type Installer func(*CompiledWorker) error

// Registry compiles published factory versions into templates: it parses a
// version, materializes its template directories under dir and hands each
// worker to the installer. Compiled versions are cached; versions are
// immutable, so a version is compiled at most once per process.
type Registry struct {
	store   *Store
	dir     string
	install Installer

	mu       sync.Mutex
	compiled map[string]*Compiled // by version id
}

// NewRegistry returns a registry writing template directories under dir.
func NewRegistry(store *Store, dir string, install Installer) *Registry {
	return &Registry{store: store, dir: dir, install: install, compiled: map[string]*Compiled{}}
}

// Store returns the factory store.
func (r *Registry) Store() *Store { return r.store }

// Dir is where compiled template directories are written.
func (r *Registry) Dir() string { return r.dir }

// Ensure compiles, materializes and installs a version (once) and returns it.
func (r *Registry) Ensure(versionID string) (*Compiled, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c := r.compiled[versionID]; c != nil {
		return c, nil
	}
	v, err := r.store.GetVersion(versionID)
	if err != nil {
		return nil, fmt.Errorf("factory version %s: %w", versionID, err)
	}
	if v.Status != StatusPublished {
		return nil, fmt.Errorf("factory version %s is not published", versionID)
	}
	c, err := Compile(v, r.dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(r.dir, 0755); err != nil {
		return nil, err
	}
	if err := Materialize(c); err != nil {
		return nil, err
	}
	if r.install != nil {
		for _, name := range sortedKeys(c.Workers) {
			if err := r.install(c.Workers[name]); err != nil {
				return nil, fmt.Errorf("install %s: %w", c.Workers[name].TemplateID, err)
			}
		}
	}
	r.compiled[versionID] = c
	return c, nil
}

// Published resolves a factory (id or name) to its compiled published version.
func (r *Registry) Published(idOrName string) (*Compiled, error) {
	_, v, err := r.store.Published(idOrName)
	if err != nil {
		return nil, err
	}
	return r.Ensure(v.ID)
}

// LoadAll compiles every published version plus extra (versions pinned by
// workstreams). Failures are logged and skipped so one bad version does not
// stop startup.
func (r *Registry) LoadAll(extra []string) {
	ids := map[string]bool{}
	if list, err := r.store.List(); err == nil {
		for _, rec := range list {
			if rec.PublishedVersionID != "" {
				ids[rec.PublishedVersionID] = true
			}
		}
	} else {
		log.Printf("factories: list: %v", err)
	}
	for _, id := range extra {
		if id != "" {
			ids[id] = true
		}
	}
	keys := make([]string, 0, len(ids))
	for id := range ids {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	for _, id := range keys {
		if _, err := r.Ensure(id); err != nil {
			log.Printf("factories: compile %s: %v", id, err)
		}
	}
}

// Seed stores every top-level directory of fsys as a built-in factory named
// after the directory (SeedBuiltIn: idempotent, new version on change).
func (r *Registry) Seed(fsys fs.FS) error {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		sub, err := fs.Sub(fsys, e.Name())
		if err != nil {
			return err
		}
		files, err := ReadFS(sub)
		if err != nil {
			errs = append(errs, fmt.Errorf("built-in factory %s: %w", e.Name(), err))
			continue
		}
		v, changed, err := r.store.SeedBuiltIn(e.Name(), files)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if changed {
			log.Printf("factories: built-in %s published as v%d", e.Name(), v.N)
		}
	}
	return errors.Join(errs...)
}
