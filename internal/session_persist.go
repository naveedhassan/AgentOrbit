package internal

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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

// noSQLiteCLI is set once a sandbox image turned out to have no sqlite3.
var noSQLiteCLI atomic.Bool

// checkpointAndCopy folds the WAL into opencode.db when the image has a
// sqlite3 CLI. It is an optimisation only: the copy takes the whole session
// directory, opencode.db-wal (and -shm) included, while the agent is idle
// between turns, and SQLite replays the WAL when the restored copy is opened.
// Neither af-sandbox nor runner images ship sqlite3, so after the first
// "not found" it is neither tried nor logged again.
func checkpointAndCopy(ctx context.Context, rt ContainerRuntime, containerName, dbPath string) error {
	if noSQLiteCLI.Load() {
		return nil
	}
	out, err := rt.Exec(ctx, containerName, []string{"sqlite3", dbPath, "PRAGMA wal_checkpoint(TRUNCATE);"}, ExecOpts{})
	if err == nil {
		return nil
	}
	msg := strings.TrimSpace(string(out))
	if strings.Contains(msg, "executable file not found") || strings.Contains(err.Error(), "executable file not found") {
		if !noSQLiteCLI.Swap(true) {
			log.Printf("session preserve: no sqlite3 in the sandbox image, so the WAL is not checkpointed first; " +
				"the session copy includes opencode.db-wal and stays consistent (logged once)")
		}
		return nil
	}
	log.Printf("wal checkpoint (non-fatal): %s: %v", msg, err)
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

	// A runner image gets /home/agent from the entrypoint, which may still be
	// running its bootstrap/setup commands when the session is copied in:
	// make the directory first (docker cp needs it) and give it to the agent.
	if out, err := rt.Exec(ctx, containerName, []string{"sh", "-c",
		`mkdir -p "$1" && chown "$2" /home/agent /home/agent/.local /home/agent/.local/share`, "sh", sessionDir, AgentUID},
		ExecOpts{User: "0"}); err != nil {
		return fmt.Errorf("prepare session dir: %s: %w", strings.TrimSpace(string(out)), err)
	}

	if err := rt.CopyIn(ctx, containerName, backupPath+"/.", sessionDir+"/"); err != nil {
		return fmt.Errorf("copy session in: %w", err)
	}

	if out, err := rt.Exec(ctx, containerName, []string{"chown", "-R", AgentUID, sessionDir}, ExecOpts{User: "0"}); err != nil {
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
