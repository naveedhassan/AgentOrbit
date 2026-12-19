package internal

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Every execution gets a persistent working tree at /workspace that outlives
// its container: a volume subpath (or a bind of DataRoot/workspaces/<key>)
// locally, a named volume agentorbit_ws_<key> on a remote host. The key is
// the execution id, except for a workstream worker bound to a task: its key
// is the task's (task-<workstream>-<task>), so successive workers of one task
// (blueprint stages, retries, a new worker after a failure) share one tree,
// one clone and one branch. A workstream
// worker whose workstream has a repo finds it cloned at /workspace/<repo> on
// its task branch, so a resumed sc- container sees the same uncommitted
// edits. When a worker fails or times out, pushWIP commits whatever is left
// and pushes it to <task branch>-wip before the container is removed.

// WorkspaceMount is where the working tree is mounted in a sandbox.
const WorkspaceMount = "/workspace"

// EventWIPPushed tells the lead a failed worker's unfinished work was saved
// to a -wip branch; EventWIPFailed that it could not be.
const (
	EventWIPPushed = "wip_pushed"
	EventWIPFailed = "wip_failed"
)

// wipTimeout bounds the whole push, including starting a helper container.
const wipTimeout = 2 * time.Minute

// WorkspaceVolumeName is the named workspace volume of a key on a remote host.
func WorkspaceVolumeName(key string) string { return "agentorbit_ws_" + key }

// taskWorkspacePrefix starts the workspace key of a task.
const taskWorkspacePrefix = "task-"

// TaskWorkspaceKey is the workspace key shared by a task's workers.
func TaskWorkspaceKey(wsID, taskID string) string { return taskWorkspacePrefix + wsID + "-" + taskID }

// taskKeySQL is TaskWorkspaceKey in SQL over an executions row.
const taskKeySQL = `('task-' || workstream_id || '-' || task_id)`

// WorkspaceKey is the workspace an execution mounts: its task's for a
// workstream worker with a task, else its own id.
func (s *Store) WorkspaceKey(execID string) string {
	var wsID, role, taskID sql.NullString
	s.db.QueryRow(`SELECT workstream_id, role, task_id FROM executions WHERE id = ?`, execID).Scan(&wsID, &role, &taskID)
	if role.String == RoleWorker && wsID.String != "" && taskID.String != "" {
		return TaskWorkspaceKey(wsID.String, taskID.String)
	}
	return execID
}

// WorkspaceInUse reports whether a working tree must be kept: an execution
// using it is not over, or ended after cutoff, or keeps an idle container;
// for a task's tree, the task is still open or closed after cutoff.
func (s *Store) WorkspaceInUse(key string, cutoff time.Time) bool {
	c := cutoff.Format(timeFormat)
	var n int
	if strings.HasPrefix(key, taskWorkspacePrefix) {
		s.db.QueryRow(`SELECT COUNT(*) FROM tasks
			WHERE 'task-' || workstream_id || '-' || id = ? AND (status NOT IN ('done','canceled') OR updated_at > ?)`, key, c).Scan(&n)
		if n > 0 {
			return true
		}
	}
	s.db.QueryRow(`SELECT COUNT(*) FROM executions e
		WHERE (e.id = ? OR (e.role = 'worker' AND `+strings.ReplaceAll(taskKeySQL, "workstream_id", "e.workstream_id")+` = ?))
		  AND (e.state NOT IN ('completed','failed','rejected','dead_letter') OR e.updated_at > ?
		       OR EXISTS (SELECT 1 FROM sandboxes s WHERE s.id = e.sandbox_id AND s.idle_until != ''))`,
		key, key, c).Scan(&n)
	return n > 0
}

// remoteTaskWorkspacesClosedBetween lists the workspace keys of tasks closed
// in (from, to] that had a worker on a host other than the local one.
func (s *Store) remoteTaskWorkspacesClosedBetween(from, to time.Time) []string {
	rows, err := s.db.Query(`SELECT DISTINCT 'task-' || t.workstream_id || '-' || t.id
		FROM tasks t JOIN executions e ON e.workstream_id = t.workstream_id AND e.task_id = t.id AND e.role = 'worker'
		WHERE t.status IN ('done','canceled') AND t.updated_at > ? AND t.updated_at <= ?
		  AND e.host_id != '' AND e.host_id != ?`, from.Format(timeFormat), to.Format(timeFormat), LocalHostID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		if rows.Scan(&k) == nil {
			keys = append(keys, k)
		}
	}
	return keys
}

// WorkspaceHost is the host of the latest execution that used a workspace
// ("" when none was placed).
func (s *Store) WorkspaceHost(key string) string {
	var h sql.NullString
	s.db.QueryRow(`SELECT host_id FROM executions
		WHERE (id = ? OR (role = 'worker' AND `+taskKeySQL+` = ?)) AND host_id != ''
		ORDER BY created_at DESC LIMIT 1`, key, key).Scan(&h)
	return h.String
}

// WorkspaceSpec is what a sandbox needs to set up its working tree. The zero
// value (no repo) still gets an empty /workspace.
type WorkspaceSpec struct {
	RepoPath string // git proxy path, "/git-proxy/<ws>/<owner>/<repo>"; prefixed with the orchestrator URL the sandbox sees
	Branch   string // ws-<ws>/<task>
	Dir      string // /workspace/<repo>
	TaskID   string
	// Key names the tree (volume subpath / volume): the execution id, or the
	// task's key for a workstream worker. Empty means the execution id.
	Key string
}

// keyFor is the workspace key of execID under spec.
func (s WorkspaceSpec) keyFor(execID string) string {
	if s.Key != "" {
		return s.Key
	}
	return execID
}

// WIPBranch is where pushWIP saves unfinished work.
func (s WorkspaceSpec) WIPBranch() string {
	if s.Branch == "" {
		return ""
	}
	return s.Branch + "-wip"
}

// env is the sandbox environment for the working tree; base is the
// orchestrator URL as the sandbox sees it.
func (s WorkspaceSpec) env(base string) []string {
	if s.RepoPath == "" || base == "" {
		return nil
	}
	return []string{
		"WORKSPACE_REPO_URL=" + strings.TrimRight(base, "/") + s.RepoPath,
		"WORKSPACE_BRANCH=" + s.Branch,
		"WORKSPACE_DIR=" + s.Dir,
		"WORKSPACE_TASK=" + s.TaskID,
	}
}

// ExecutionWorkspace is the working tree of an execution. Only workstream
// workers whose workstream has a repo get a clone: the lead plans and reviews
// through the shared folder and PRs, and has no task branch of its own.
func (s *Store) ExecutionWorkspace(execID string) WorkspaceSpec {
	if execID == "" {
		return WorkspaceSpec{}
	}
	var wsID, role, taskID, repoURL sql.NullString
	err := s.db.QueryRow(
		`SELECT e.workstream_id, e.role, e.task_id, w.repo_url
		 FROM executions e JOIN workstreams w ON w.id = e.workstream_id
		 WHERE e.id = ?`, execID).Scan(&wsID, &role, &taskID, &repoURL)
	if err != nil || role.String != RoleWorker || taskID.String == "" {
		return WorkspaceSpec{}
	}
	spec := WorkspaceSpec{Key: TaskWorkspaceKey(wsID.String, taskID.String), TaskID: taskID.String}
	if strings.TrimSpace(repoURL.String) == "" {
		return spec
	}
	repo, err := ParseGitRepo(repoURL.String)
	if err != nil {
		return spec
	}
	spec.RepoPath = fmt.Sprintf("/git-proxy/%s/%s/%s", wsID.String, repo.Owner, repo.Name)
	spec.Branch = TaskBranch(wsID.String, taskID.String)
	spec.Dir = WorkspaceMount + "/" + repo.Name
	return spec
}

// WorkstreamExecutionIDs lists every execution a workstream ever ran.
func (s *Store) WorkstreamExecutionIDs(wsID string) ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM executions WHERE workstream_id = ?`, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// UpdateSandboxContainerIP records a recreated container's address, so the
// proxies (which identify local sandboxes by source address) still know it.
func (s *Store) UpdateSandboxContainerIP(id, ip string) error {
	_, err := s.db.Exec(`UPDATE sandboxes SET container_ip = ?, status = 'running' WHERE id = ?`, ip, id)
	return err
}

// workspaceScript prepares the working tree; entrypoint.sh carries the same
// steps. A failed clone is reported, not fatal: the agent can still work and
// clone by hand. It leaves WORKSPACE_DIR as the directory to start in.
const workspaceScript = `
if [ -n "$SANDBOX_IDENTITY_TOKEN" ]; then
  git config --global http.extraHeader "${SANDBOX_IDENTITY_HEADER:-X-Sandbox-Token}: $SANDBOX_IDENTITY_TOKEN"
fi
git config --global user.name >/dev/null 2>&1 || git config --global user.name "AgentOrbit worker"
git config --global user.email >/dev/null 2>&1 || git config --global user.email "worker@agentorbit.invalid"
if [ -n "$WORKSPACE_REPO_URL" ] && [ -n "$WORKSPACE_DIR" ] && [ ! -d "$WORKSPACE_DIR/.git" ]; then
  if git clone -q "$WORKSPACE_REPO_URL" "$WORKSPACE_DIR"; then
    git -C "$WORKSPACE_DIR" checkout -q -B "$WORKSPACE_BRANCH" || true
  else
    echo "workspace: clone of $WORKSPACE_REPO_URL failed" >&2
  fi
fi
`

// wipScript commits and pushes unfinished work. Arguments: reason, branch.
// It prints WIP_PUSHED, WIP_CLEAN (nothing to save) or WIP_NONE (no repo).
const wipScript = `
reason="$1"; branch="$2"
dir="${WORKSPACE_DIR:-}"
if [ -z "$dir" ] || [ ! -d "$dir/.git" ]; then echo WIP_NONE; exit 0; fi
cd "$dir" || exit 1
git config user.name >/dev/null 2>&1 || git config user.name "AgentOrbit worker"
git config user.email >/dev/null 2>&1 || git config user.email "worker@agentorbit.invalid"
dirty="$(git status --porcelain)"
# Work already pushed (upstream, else the task branch, else the default branch) is not "unfinished".
base=""
for ref in "@{u}" "origin/${WORKSPACE_BRANCH:-}" "origin/HEAD"; do
  if git rev-parse -q --verify "$ref" >/dev/null 2>&1; then base="$ref"; break; fi
done
[ -n "$base" ] || base="HEAD~0"
ahead="$(git log --oneline "$base.." 2>/dev/null || git log --oneline -1)"
if [ -z "$dirty" ] && [ -z "$ahead" ]; then echo WIP_CLEAN; exit 0; fi
if [ -n "$dirty" ]; then
  git add -A && git commit -q --no-verify -m "wip($reason): ${WORKSPACE_TASK:-task}" || exit 1
fi
git push -f -q origin "HEAD:refs/heads/$branch" && echo WIP_PUSHED
`

// wipReasonFor shortens an execution end state for the commit message.
func wipReasonFor(to ExecutionState) string {
	switch to {
	case StateTimedOut:
		return "timeout"
	case StateDeadLetter:
		return "dead-letter"
	default:
		return "failed"
	}
}

// pushWIP saves a workstream worker's unfinished work to <task branch>-wip
// and tells the lead. Call it before the execution leaves a live state and
// before cleanupContainer: the git proxy only accepts pushes from a sandbox
// whose execution is still running. It uses the live container, or, when
// that is gone, recreates it under the same name (same execution, same
// /workspace, same sandbox identity and proxy environment) just for the push.
func (o *Orchestrator) pushWIP(ex *Execution, reason string) {
	if !o.needsWIP(ex) {
		return
	}
	spec := o.store.ExecutionWorkspace(ex.ID)
	if spec.Branch == "" {
		return
	}
	branch := spec.WIPBranch()
	ctx, cancel := context.WithTimeout(context.Background(), wipTimeout)
	defer cancel()

	name := o.containerNameFor(ex)
	if !o.manager.IsRunning(name) {
		if err := o.startWIPHelper(ex, name); err != nil {
			log.Printf("execution %s: wip push skipped: %v", shortID(ex.ID), err)
			o.reportWIP(ex, EventWIPFailed, branch, "unfinished work could not be saved: "+err.Error())
			return
		}
	}
	// As the agent: the tree is its, and git refuses a repo owned by another user.
	out, err := o.manager.Exec(ctx, name, []string{"bash", "-c", agentExecPrelude + wipScript, "wip", reason, branch}, ExecOpts{User: AgentUID})
	res := strings.TrimSpace(string(out))
	switch {
	case err == nil && strings.Contains(res, "WIP_PUSHED"):
		log.Printf("execution %s: unfinished work pushed to %s", shortID(ex.ID), branch)
		o.reportWIP(ex, EventWIPPushed, branch, "unfinished work saved to branch "+branch+" ("+reason+")")
	case err == nil && (strings.Contains(res, "WIP_CLEAN") || strings.Contains(res, "WIP_NONE")):
		// nothing to save
	default:
		if err == nil {
			err = fmt.Errorf("%s", lastLine(res))
		}
		log.Printf("execution %s: wip push to %s failed: %v", shortID(ex.ID), branch, err)
		o.reportWIP(ex, EventWIPFailed, branch, "unfinished work could not be pushed to "+branch+": "+err.Error())
	}
}

// needsWIP reports whether pushWIP has anything to do for ex: a workstream
// worker with a repo (and so a task branch).
func (o *Orchestrator) needsWIP(ex *Execution) bool {
	return ex != nil && ex.PoolPS == nil && o.store.ExecutionWorkspace(ex.ID).Branch != ""
}

// startWIPHelper recreates a dead sandbox container for the push. Keeping the
// name keeps the host placement and, on remote hosts, the identity token;
// locally the sandbox row learns the new address.
func (o *Orchestrator) startWIPHelper(ex *Execution, name string) error {
	if ex.SandboxID == "" {
		return fmt.Errorf("the sandbox record is gone")
	}
	sb, err := o.store.GetSandbox(ex.SandboxID)
	if err != nil || sb == nil {
		return fmt.Errorf("the sandbox record is gone")
	}
	_, ip, err := o.manager.CreateContainerSuspended(name, sb.Password, ex.ID, ex.TemplateID, nil)
	if err != nil {
		return fmt.Errorf("start helper container: %w", err)
	}
	if ip != "" {
		if err := o.store.UpdateSandboxContainerIP(sb.ID, ip); err != nil {
			return fmt.Errorf("record helper address: %w", err)
		}
	}
	return nil
}

func (o *Orchestrator) reportWIP(ex *Execution, kind, branch, summary string) {
	if o.onWIP != nil {
		o.onWIP(ex, kind, branch, summary)
	}
}

// SetWIPHook lets the workstream manager tell the lead about saved work.
func (o *Orchestrator) SetWIPHook(f func(ex *Execution, kind, branch, summary string)) { o.onWIP = f }

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	if s == "" {
		return "no output"
	}
	return s
}

// onWIP puts a wip event in the lead's inbox.
func (w *WorkstreamManager) onWIP(ex *Execution, kind, branch, summary string) {
	_, wsID := w.store.ExecutionRoleWorkstream(ex.ID)
	if wsID == "" {
		return
	}
	if err := w.onEvent(wsID, kind, eventPayload{ExecutionID: ex.ID, TaskID: w.store.ExecutionTaskID(ex.ID), Summary: summary, Path: branch}); err != nil {
		log.Printf("workstream %s: %s event: %v", wsID, kind, err)
	}
}

// localWorkspaceDir is DataRoot/workspaces/<key>: the bind source in host
// mode, and the orchestrator's view of the workspaces volume in compose.
func localWorkspaceDir(dataRoot, key string) string {
	return filepath.Join(dataRoot, "workspaces", key)
}

// removeLocalWorkspace deletes a working tree (by key) from DataRoot.
func removeLocalWorkspace(dataRoot, key string) error {
	if key == "" || strings.ContainsAny(key, `/\`) || strings.Contains(key, "..") {
		return nil
	}
	return os.RemoveAll(localWorkspaceDir(dataRoot, key))
}
