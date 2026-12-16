package internal

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type ContinuationState struct {
	ContainerName string    `json:"container_name"`
	SandboxID     string    `json:"sandbox_id"`
	Password      string    `json:"password"`
	Addr          string    `json:"addr"`
	CreatedAt     time.Time `json:"created_at"`
}

func sessionBackupPath(dataRoot string, execID string) string {
	return filepath.Join(dataRoot, "sessions", execID)
}

func checkpointAndCopy(ctx context.Context, rt ContainerRuntime, containerName, dbPath string) error {
	if out, err := rt.Exec(ctx, containerName, []string{"sqlite3", dbPath, "PRAGMA wal_checkpoint(TRUNCATE);"}, ExecOpts{}); err != nil {
		log.Printf("wal checkpoint (non-fatal): %s: %v", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func preserveSession(ctx context.Context, rt ContainerRuntime, ex *Execution, containerName string, dataRoot string) error {
	sessionDir := "/home/agent/.local/share/opencode"
	dbPath := sessionDir + "/opencode.db"

	pCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if err := checkpointAndCopy(pCtx, rt, containerName, dbPath); err != nil {
		log.Printf("preserve session checkpoint: %v", err)
	}

	backupPath := sessionBackupPath(dataRoot, ex.ID)
	if err := os.MkdirAll(backupPath, 0755); err != nil {
		return fmt.Errorf("mkdir session backup: %w", err)
	}

	if err := rt.CopyOut(pCtx, containerName, sessionDir+"/.", backupPath+"/"); err != nil {
		return fmt.Errorf("copy session out: %w", err)
	}

	ex.SessionPath = backupPath
	log.Printf("preserved session for exec %s at %s", ex.ID[:8], backupPath)
	return nil
}

func restoreSession(ctx context.Context, rt ContainerRuntime, ex *Execution, containerName string, dataRoot string) error {
	sessionDir := "/home/agent/.local/share/opencode"
	backupPath := ex.SessionPath
	if backupPath == "" {
		return fmt.Errorf("no session path for execution %s", ex.ID)
	}

	if err := rt.CopyIn(ctx, containerName, backupPath+"/.", sessionDir+"/"); err != nil {
		return fmt.Errorf("copy session in: %w", err)
	}

	if out, err := rt.Exec(ctx, containerName, []string{"chown", "-R", "agent:agent", sessionDir}, ExecOpts{User: "0"}); err != nil {
		return fmt.Errorf("chown session: %s: %w", strings.TrimSpace(string(out)), err)
	}

	log.Printf("restored session for exec %s from %s", ex.ID[:8], backupPath)
	return nil
}

func cleanupSessionDir(dataRoot string, execID string) error {
	backupPath := sessionBackupPath(dataRoot, execID)
	if err := os.RemoveAll(backupPath); err != nil {
		return fmt.Errorf("cleanup session dir: %w", err)
	}
	return nil
}
