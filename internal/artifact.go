package internal

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func pathTraversalSafe(base, requested string) bool {
	cleanPath := filepath.Clean(filepath.Join(base, requested))
	absBase, err := filepath.Abs(base)
	if err != nil {
		return false
	}
	absPath, err := filepath.Abs(cleanPath)
	if err != nil {
		return false
	}
	return strings.HasPrefix(absPath, absBase)
}

// sandboxArtifactDir maps a sandbox to the artifacts/<execution id> directory
// its container's output mount points at. With no execution it returns a path
// that cannot exist.
func (s *Server) sandboxArtifactDir(sandboxID string) string {
	var execID string
	err := s.store.DB().QueryRow(
		`SELECT id FROM executions WHERE sandbox_id = ? ORDER BY created_at DESC LIMIT 1`, sandboxID,
	).Scan(&execID)
	if err != nil {
		execID = "_no_execution_for_" + sandboxID
	}
	return s.cfg.DataRoot + "/artifacts/" + execID
}

func (s *Server) handleArtifactList(w http.ResponseWriter, r *http.Request, sandboxID string) {
	if r.Method != "GET" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if _, ok := s.loadSandbox(w, r, sandboxID); !ok {
		return
	}

	artifactDir := s.sandboxArtifactDir(sandboxID)
	entries, err := os.ReadDir(artifactDir)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusOK, []interface{}{})
			return
		}
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}

	type artifactInfo struct {
		Name       string `json:"name"`
		Size       int64  `json:"size"`
		ModifiedAt string `json:"modified_at"`
	}

	artifacts := make([]artifactInfo, 0)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		artifacts = append(artifacts, artifactInfo{
			Name:       e.Name(),
			Size:       info.Size(),
			ModifiedAt: info.ModTime().Format(time.RFC3339),
		})
	}
	writeJSON(w, http.StatusOK, artifacts)
}

func (s *Server) handleArtifactDownload(w http.ResponseWriter, r *http.Request, sandboxID, fileName string) {
	if r.Method != "GET" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if _, ok := s.loadSandbox(w, r, sandboxID); !ok {
		return
	}

	artifactDir := s.sandboxArtifactDir(sandboxID)
	if !pathTraversalSafe(artifactDir, fileName) {
		writeJSONError(w, "Forbidden", http.StatusForbidden)
		return
	}

	filePath := filepath.Join(artifactDir, fileName)
	info, err := os.Stat(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSONError(w, "File not found", http.StatusNotFound)
			return
		}
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	if info.IsDir() {
		writeJSONError(w, "Cannot download directory", http.StatusBadRequest)
		return
	}

	if info.Size() > s.cfg.ArtifactMaxDownloadSize {
		writeJSONError(w, "File too large to download", http.StatusRequestEntityTooLarge)
		return
	}

	f, err := os.Open(filePath)
	if err != nil {
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	defer f.Close()

	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filepath.Base(fileName)))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", info.Size()))
	io.Copy(w, f)
}

func processArtifactGC(store *Store, cfg *Config, templates *TemplateRegistry, removeWorkspace ...func(execID string) error) {
	cleanupSessionDirectories(store, cfg, removeWorkspace...)
	// Sandbox rows are deleted when an execution ends, so expiry is judged on the
	// execution, whose ID names the artifacts directory.
	rows, err := store.DB().Query(
		`SELECT id, template_id, updated_at
		 FROM executions
		 WHERE state IN ('completed', 'failed', 'rejected', 'dead_letter')`,
	)
	if err != nil {
		log.Printf("artifact gc: query: %v", err)
		return
	}
	defer rows.Close()

	for rows.Next() {
		var id, templateID, updatedAt string
		if err := rows.Scan(&id, &templateID, &updatedAt); err != nil {
			log.Printf("artifact gc: scan: %v", err)
			continue
		}

		updatedTime, err := time.Parse(time.RFC3339, updatedAt)
		if err != nil {
			continue
		}

		retentionStr := cfg.ArtifactRetentionDefault
		if templates != nil {
			tmpl := templates.Get(templateID)
			if tmpl != nil && tmpl.Retention != "" {
				retentionStr = tmpl.Retention
			}
		}

		if retentionStr == "session" || retentionStr == "" {
			continue
		}

		retention, err := time.ParseDuration(retentionStr)
		if err != nil {
			log.Printf("artifact gc: invalid retention %q for execution %s: %v", retentionStr, id, err)
			continue
		}

		if now().Sub(updatedTime) < retention {
			continue
		}

		artifactDir := cfg.DataRoot + "/artifacts/" + id
		if _, err := os.Stat(artifactDir); err != nil {
			continue
		}
		if err := os.RemoveAll(artifactDir); err != nil {
			log.Printf("artifact gc: remove %s: %v", artifactDir, err)
			continue
		}
		log.Printf("artifact gc: removed expired artifacts for execution %s (retention=%s)", id, retentionStr)
	}
}

// cleanupSessionDirectories removes sessions older than the session
// retention, and with them the execution's working tree (/workspace), which a
// resume needs as much as the session. removeWorkspace (the runtime's, which
// also reaches remote hosts) defaults to deleting DataRoot/workspaces/<exec>.
func cleanupSessionDirectories(store *Store, cfg *Config, removeWorkspace ...func(execID string) error) {
	retention, err := time.ParseDuration(cfg.SessionRetention)
	if err != nil {
		log.Printf("session gc: invalid retention %q: %v", cfg.SessionRetention, err)
		return
	}
	cutoff := now().Add(-retention)
	// rmWS removes a working tree by key, unless something still needs it: a
	// task's tree is shared by all its workers and outlives each of them.
	rmWS := func(key string) {
		if store.WorkspaceInUse(key, cutoff) {
			return
		}
		var err error
		if len(removeWorkspace) > 0 && removeWorkspace[0] != nil {
			err = removeWorkspace[0](key)
		} else {
			err = removeLocalWorkspace(cfg.DataRoot, key)
		}
		if err != nil {
			log.Printf("session gc: remove workspace %s: %v", key, err)
		}
	}

	rows, err := store.DB().Query(
		`SELECT id, session_path, updated_at
		 FROM executions
		 WHERE session_path != '' AND updated_at <= ?`,
		cutoff.Format(time.RFC3339),
	)
	if err != nil {
		log.Printf("session gc: query: %v", err)
		return
	}
	// Read everything first: the store has a single connection, so running
	// an UPDATE while the cursor is open would wait on itself forever.
	type staleSession struct{ id, path string }
	var stale []staleSession
	for rows.Next() {
		var id, sessionPath, updatedAt string
		if err := rows.Scan(&id, &sessionPath, &updatedAt); err != nil {
			log.Printf("session gc: scan: %v", err)
			continue
		}
		stale = append(stale, staleSession{id, sessionPath})
	}
	rows.Close()

	for _, st := range stale {
		if err := os.RemoveAll(st.path); err != nil {
			log.Printf("session gc: remove %s: %v", st.path, err)
		}

		store.DB().Exec(`UPDATE executions SET session_path = '' WHERE id = ?`, st.id)
		rmWS(store.WorkspaceKey(st.id))
		log.Printf("session gc: cleaned session for exec %s", st.id[:8])
	}

	// Working trees that kept no session (by key: an execution id or a
	// task's key): removed once nothing uses them and they are past
	// retention, or their execution or task no longer exists.
	entries, _ := os.ReadDir(filepath.Join(cfg.DataRoot, "workspaces"))
	for _, e := range entries {
		if e.IsDir() {
			rmWS(e.Name())
		}
	}
	// A task's tree on a remote host is not in that listing, and may have
	// outlived every session of the task: revisit the tasks that closed in
	// the week before the cutoff and had a worker there.
	for _, key := range store.remoteTaskWorkspacesClosedBetween(cutoff.Add(-7*24*time.Hour), cutoff) {
		rmWS(key)
	}
}
