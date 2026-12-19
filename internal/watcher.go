package internal

import (
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
)

type TemplateWatcher struct {
	watcher      *fsnotify.Watcher
	registry     *TemplateRegistry
	templatesDir string
	debounce     time.Duration
	done         chan struct{}
}

func NewTemplateWatcher(registry *TemplateRegistry, templatesDir string) *TemplateWatcher {
	return &TemplateWatcher{
		registry:     registry,
		templatesDir: templatesDir,
		debounce:     200 * time.Millisecond,
		done:         make(chan struct{}),
	}
}

func (w *TemplateWatcher) RegisterOnReload(handler func()) {
	w.registry.RegisterOnReload(handler)
}

func (w *TemplateWatcher) Start() error {
	fw, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	w.watcher = fw

	if err := fw.Add(w.templatesDir); err != nil {
		return err
	}

	entries, err := filepath.Glob(filepath.Join(w.templatesDir, "*"))
	if err == nil {
		for _, entry := range entries {
			fw.Add(entry)
		}
	}

	go w.loop()
	return nil
}

func (w *TemplateWatcher) Stop() {
	close(w.done)
	if w.watcher != nil {
		w.watcher.Close()
	}
}

func (w *TemplateWatcher) loop() {
	timer := time.NewTimer(0)
	if !timer.Stop() {
		<-timer.C
	}
	var pending bool

	for {
		select {
		case event, ok := <-w.watcher.Events:
			if !ok {
				return
			}
			if event.Op&(fsnotify.Write|fsnotify.Create) == 0 {
				continue
			}
			// When a new template directory is created, start watching it so
			// subsequent writes to template.json inside it are detected.
			if event.Op&fsnotify.Create != 0 {
				if info, err := os.Stat(event.Name); err == nil && info.IsDir() {
					w.watcher.Add(event.Name)
				}
			}
			if filepath.Base(event.Name) != "template.json" {
				continue
			}
			if !pending {
				timer.Reset(w.debounce)
				pending = true
			}

		case err, ok := <-w.watcher.Errors:
			if !ok {
				return
			}
			log.Printf("watcher: error: %v", err)

		case <-timer.C:
			pending = false
			w.reloadAll()

		case <-w.done:
			return
		}
	}
}

func (w *TemplateWatcher) reloadAll() {
	entries, err := filepath.Glob(filepath.Join(w.templatesDir, "*"))
	if err != nil {
		log.Printf("watcher: glob templates: %v", err)
		return
	}

	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		dir := filepath.Base(entry)
		tmplPath := filepath.Join(entry, "template.json")
		if _, err := os.Stat(tmplPath); err != nil {
			continue
		}

		seen[dir] = true

		if errs := ValidateTemplate(entry); len(errs) > 0 {
			for _, e := range errs {
				log.Printf("watcher: template %s: invalid, keeping previous: %v", dir, e)
			}
			continue
		}

		tmpl, err := w.registry.LoadTemplate(dir)
		if err != nil {
			log.Printf("watcher: load template %s: %v", dir, err)
			continue
		}

		w.registry.Swap(dir, tmpl)
		log.Printf("watcher: template %s reloaded", dir)
	}

	for _, tmpl := range w.registry.List() {
		if tmpl.Deleted || isFactoryTemplate(tmpl.ID) {
			continue // compiled factory templates live outside TEMPLATES_DIR
		}
		if !seen[tmpl.ID] {
			log.Printf("watcher: template %s directory removed, marking deleted", tmpl.ID)
			w.registry.Remove(tmpl.ID)
		}
	}
}
