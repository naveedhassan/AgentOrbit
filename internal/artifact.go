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

func (s *Server) handleArtifactList(w http.ResponseWriter, r *http.Request, sandboxID string) {
	if r.Method != "GET" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	sb, err := s.store.GetSandbox(sandboxID)
	if err != nil {
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	if sb == nil {
		writeJSONError(w, "Sandbox not found", http.StatusNotFound)
		return
	}

	artifactDir := s.cfg.DataRoot + "/artifacts/" + sandboxID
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

	sb, err := s.store.GetSandbox(sandboxID)
	if err != nil {
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	if sb == nil {
		writeJSONError(w, "Sandbox not found", http.StatusNotFound)
		return
	}

	artifactDir := s.cfg.DataRoot + "/artifacts/" + sandboxID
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

func processArtifactGC(store *Store, cfg *Config, templates *TemplateRegistry) {
	cleanupSessionDirectories(store, cfg)
	rows, err := store.DB().Query(
		`SELECT s.id, s.template_id, s.last_active
		 FROM sandboxes s
		 WHERE s.status IN ('running', 'idle', 'stopped')`,
	)
	if err != nil {
		log.Printf("artifact gc: query: %v", err)
		return
	}
	defer rows.Close()

	for rows.Next() {
		var id, templateID, lastActive string
		if err := rows.Scan(&id, &templateID, &lastActive); err != nil {
			log.Printf("artifact gc: scan: %v", err)
			continue
		}

		lastActiveTime, err := time.Parse(time.RFC3339, lastActive)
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
			log.Printf("artifact gc: invalid retention %q for sandbox %s: %v", retentionStr, id, err)
			continue
		}

		if now().Sub(lastActiveTime) < retention {
			continue
		}

		artifactDir := cfg.DataRoot + "/artifacts/" + id
		if err := os.RemoveAll(artifactDir); err != nil {
			log.Printf("artifact gc: remove %s: %v", artifactDir, err)
			continue
		}
		log.Printf("artifact gc: removed expired artifacts for sandbox %s (retention=%s)", id, retentionStr)
	}
}

func cleanupSessionDirectories(store *Store, cfg *Config) {
	retention, err := time.ParseDuration(cfg.SessionRetention)
	if err != nil {
		log.Printf("session gc: invalid retention %q: %v", cfg.SessionRetention, err)
		return
	}

	cutoff := now().Add(-retention)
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
	defer rows.Close()

	for rows.Next() {
		var id, sessionPath, updatedAt string
		if err := rows.Scan(&id, &sessionPath, &updatedAt); err != nil {
			log.Printf("session gc: scan: %v", err)
			continue
		}

		if err := os.RemoveAll(sessionPath); err != nil {
			log.Printf("session gc: remove %s: %v", sessionPath, err)
		}

		store.DB().Exec(`UPDATE executions SET session_path = '' WHERE id = ?`, id)
		log.Printf("session gc: cleaned session for exec %s", id[:8])
	}
}
