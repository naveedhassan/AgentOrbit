package internal

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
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

func checkpointAndCopy(ctx context.Context, containerName, dbPath string) error {
	walCheck := exec.CommandContext(ctx, "docker", "exec", containerName, "sqlite3", dbPath, "PRAGMA wal_checkpoint(TRUNCATE);")
	if out, err := walCheck.CombinedOutput(); err != nil {
		log.Printf("wal checkpoint (non-fatal): %s: %v", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func preserveSession(ctx context.Context, ex *Execution, containerName string, dataRoot string) error {
	sessionDir := "/home/agent/.local/share/opencode"
	dbPath := sessionDir + "/opencode.db"

	pCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if err := checkpointAndCopy(pCtx, containerName, dbPath); err != nil {
		log.Printf("preserve session checkpoint: %v", err)
	}

	backupPath := sessionBackupPath(dataRoot, ex.ID)
	if err := os.MkdirAll(backupPath, 0755); err != nil {
		return fmt.Errorf("mkdir session backup: %w", err)
	}

	cpCmd := exec.CommandContext(pCtx, "docker", "cp",
		containerName+":"+sessionDir+"/.",
		backupPath+"/")
	if out, err := cpCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("docker cp session: %s: %w", strings.TrimSpace(string(out)), err)
	}

	ex.SessionPath = backupPath
	log.Printf("preserved session for exec %s at %s", ex.ID[:8], backupPath)
	return nil
}

func restoreSession(ctx context.Context, ex *Execution, containerName string, dataRoot string) error {
	sessionDir := "/home/agent/.local/share/opencode"
	backupPath := ex.SessionPath
	if backupPath == "" {
		return fmt.Errorf("no session path for execution %s", ex.ID)
	}

	cpCmd := exec.CommandContext(ctx, "docker", "cp",
		backupPath+"/.",
		containerName+":"+sessionDir+"/")
	if out, err := cpCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("docker cp session in: %s: %w", strings.TrimSpace(string(out)), err)
	}

	chownCmd := exec.CommandContext(ctx, "docker", "exec", "-u", "0", containerName,
		"chown", "-R", "agent:agent", sessionDir)
	if out, err := chownCmd.CombinedOutput(); err != nil {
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
