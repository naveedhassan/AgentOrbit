package internal

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

// Event kinds added by interrupt and agent messaging.
const (
	EventAgentMessage = "agent_message" // a worker wrote to the lead (message_lead)
	EventInterrupted  = "interrupted"   // a worker's turn was aborted
	// EventMessageFailed: a resumed worker turn (message_agent) failed after
	// it had started, so the worker never got the lead's message.
	EventMessageFailed = "message_failed"
)

// ErrAgentNotRunning means the execution has no running turn to interrupt.
var ErrAgentNotRunning = errors.New("agent is not running a turn")

// executionController is what the manager needs from the orchestrator to act
// on a live agent. *Orchestrator implements it.
type executionController interface {
	// interruptExecution aborts the execution's running turn.
	interruptExecution(ctx context.Context, execID string) error
	// endExecution settles a worker that reported done but whose turn did not
	// end: it aborts the turn and, if that does not end it, completes the
	// execution. turnStart is the StartedAt of the turn that reported done;
	// when the execution has started another turn since (it was resumed),
	// nothing happens. nil skips that check.
	endExecution(ctx context.Context, execID string, turnStart *time.Time) error
	// recentMessages returns the text of the last n messages of a live session.
	recentMessages(ctx context.Context, execID string, n int) ([]string, error)
}

func (o *Orchestrator) liveAgent(execID string) (*Execution, *Sandbox, error) {
	ex, err := o.store.GetExecution(execID)
	if err != nil {
		return nil, nil, err
	}
	if ex == nil {
		return nil, nil, fmt.Errorf("execution %s not found", execID)
	}
	if ex.State != StateExecuting || ex.SandboxID == "" || ex.SessionID == "" {
		return ex, nil, ErrAgentNotRunning
	}
	sb, err := o.store.GetSandbox(ex.SandboxID)
	if err != nil {
		return ex, nil, err
	}
	if sb == nil {
		return ex, nil, ErrAgentNotRunning
	}
	return ex, sb, nil
}

func (o *Orchestrator) interruptExecution(ctx context.Context, execID string) error {
	ex, sb, err := o.liveAgent(execID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	addr := agentAddr(o.manager, containerNameFrom(ex, sb))
	if err := o.newAgent(sb.Password).AbortSession(ctx, addr, ex.SessionID); err != nil {
		// OpenCode holds the abort request open while a running tool call is
		// killed, which can outlast the timeout. The abort was delivered; the
		// turn ends when the tool dies, so a timeout is not a failed interrupt.
		if !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
	}
	return o.store.InsertStateLog(execID, StateExecuting, StateExecuting, "interrupted")
}

// laterTurn reports whether ex started a turn after turnStart: it was resumed
// (message_agent, a PR route, an automation) after the turn that reported done.
func laterTurn(ex *Execution, turnStart *time.Time) bool {
	if turnStart == nil {
		return false
	}
	return ex.StartedAt == nil || !ex.StartedAt.Equal(*turnStart)
}

// endStuckWait is how long an aborted turn gets to end by itself before the
// execution is completed anyway.
const endStuckWait = 20 * time.Second

// endExecution ends an execution whose agent already said it was done but
// whose turn is still running (the report is the agent's last word). It does
// nothing if the execution is no longer executing, or is running a later turn
// than turnStart (see executionController).
func (o *Orchestrator) endExecution(ctx context.Context, execID string, turnStart *time.Time) error {
	ex, err := o.store.GetExecution(execID)
	if err != nil || ex == nil || ex.State != StateExecuting || laterTurn(ex, turnStart) {
		return err
	}
	if _, sb, lerr := o.liveAgent(execID); lerr == nil {
		actx, cancel := context.WithTimeout(ctx, 30*time.Second)
		addr := agentAddr(o.manager, containerNameFrom(ex, sb))
		if aerr := o.newAgent(sb.Password).AbortSession(actx, addr, ex.SessionID); aerr != nil && !errors.Is(aerr, context.DeadlineExceeded) {
			log.Printf("exec %s: abort after done report: %v", execID[:8], aerr)
		}
		cancel()
		// An aborted turn ends through the normal path; give it a moment.
		select {
		case <-o.clock.After(endStuckWait):
		case <-ctx.Done():
			return ctx.Err()
		}
		ex, err = o.store.GetExecution(execID)
		if err != nil || ex == nil || ex.State != StateExecuting || laterTurn(ex, turnStart) {
			return err
		}
	}
	if ex.SessionID != "" && ex.SandboxID != "" {
		if err := o.manager.PreserveSession(ctx, ex, o.containerNameFor(ex), o.cfg.DataRoot); err != nil {
			log.Printf("exec %s: preserve session after done report: %v", execID[:8], err)
		}
	}
	if err := o.transition(ex, StateCompleted, "ended after its done report", nil); err != nil {
		return err
	}
	o.releaseContainer(ex)
	return nil
}

func (o *Orchestrator) recentMessages(ctx context.Context, execID string, n int) ([]string, error) {
	ex, sb, err := o.liveAgent(execID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	addr := agentAddr(o.manager, containerNameFrom(ex, sb))
	msgs, err := o.newAgent(sb.Password).GetMessages(ctx, addr, ex.SessionID)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range msgs {
		var texts []string
		for _, p := range m.Parts {
			if p.Type == "text" && strings.TrimSpace(p.Text) != "" {
				texts = append(texts, p.Text)
			}
		}
		if len(texts) > 0 {
			out = append(out, m.Info.Role+": "+truncateActivity(strings.Join(texts, "\n")))
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out, nil
}

// LatestWorkerExecution returns the newest worker execution of a task, or nil.
func (s *Store) LatestWorkerExecution(wsID, taskID string) (*Execution, error) {
	var id string
	err := s.db.QueryRow(`SELECT id FROM executions WHERE workstream_id = ? AND role = ? AND task_id = ?
		ORDER BY created_at DESC, rowid DESC LIMIT 1`, wsID, RoleWorker, taskID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.GetExecution(id)
}

// LastEventFrom returns the newest inbox event the execution produced.
func (s *Store) LastEventFrom(wsID, execID string) (*WorkstreamEvent, error) {
	var e WorkstreamEvent
	var created string
	err := s.db.QueryRow(`SELECT id, workstream_id, kind, payload, created_at FROM events
		WHERE workstream_id = ? AND payload LIKE ? ORDER BY id DESC LIMIT 1`,
		wsID, `%"execution_id":"`+execID+`"%`).Scan(&e.ID, &e.WorkstreamID, &e.Kind, &e.Payload, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	e.CreatedAt = parseTime(created)
	return &e, nil
}

// InterruptAgent aborts the running turn of one of the workstream's agents.
// A worker's interruption is also put in the lead's inbox, so the lead is told.
// by names who asked ("user" or "lead").
func (w *WorkstreamManager) InterruptAgent(ctx context.Context, wsID, execID, by string) error {
	if w.ctl == nil {
		return ErrNoLauncher
	}
	role, owner := w.store.ExecutionRoleWorkstream(execID)
	if owner != wsID {
		return fmt.Errorf("%w: execution %s is not in this workstream", ErrInvalidWorkstream, shortID(execID))
	}
	if err := w.ctl.interruptExecution(ctx, execID); err != nil {
		return err
	}
	taskID := w.store.ExecutionTaskID(execID)
	now := w.clock.Now().UTC()
	if _, err := w.store.InsertActivity(Activity{WorkstreamID: wsID, ExecutionID: execID, Role: role,
		Kind: ActivityStateChange, Name: "interrupt", Summary: truncateActivity("interrupted by " + by + " " + taskID), CreatedAt: now}); err != nil {
		log.Printf("workstream %s: log interrupt: %v", wsID, err)
	}
	w.publish(wsID, WorkstreamChange{Kind: "activity"})
	w.publish(wsID, WorkstreamChange{Kind: "agents", ID: execID})
	if role == RoleWorker {
		return w.onEvent(wsID, EventInterrupted, eventPayload{ExecutionID: execID, TaskID: taskID,
			Summary: "worker interrupted by " + by})
	}
	return nil
}

// MessageLead is the message_lead tool: a worker writes to the lead's inbox.
func (w *WorkstreamManager) MessageLead(wsID, execID, taskID, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return errors.New("text is required")
	}
	return w.onEvent(wsID, EventAgentMessage, eventPayload{ExecutionID: execID, TaskID: taskID, Summary: text})
}

// workerFor finds the newest worker execution of a task.
func (w *WorkstreamManager) workerFor(wsID, taskID string) (*Execution, error) {
	if strings.TrimSpace(taskID) == "" {
		return nil, errors.New("task_id is required")
	}
	ex, err := w.store.LatestWorkerExecution(wsID, taskID)
	if err != nil {
		return nil, err
	}
	if ex == nil {
		return nil, fmt.Errorf("task %s has no worker", taskID)
	}
	return ex, nil
}

// InterruptWorker is the interrupt_agent tool.
func (w *WorkstreamManager) InterruptWorker(ctx context.Context, wsID, taskID string) (map[string]any, error) {
	ex, err := w.workerFor(wsID, taskID)
	if err != nil {
		return nil, err
	}
	if err := w.InterruptAgent(ctx, wsID, ex.ID, "the lead"); err != nil {
		if errors.Is(err, ErrAgentNotRunning) {
			return nil, fmt.Errorf("the worker for %s is %s, not running a turn", taskID, ex.State)
		}
		return nil, err
	}
	return map[string]any{"interrupted": taskID, "execution_id": ex.ID,
		"note": "The turn was aborted. Use message_agent to give new instructions; the worker resumes with your message."}, nil
}

// MessageWorker is the message_agent tool. A worker between turns (completed)
// is resumed with the message. A worker mid-turn is refused: whether OpenCode's
// prompt_async is safe on a busy session is unverified (spike, Phase 4), so the
// lead must interrupt_agent first and then message it.
func (w *WorkstreamManager) MessageWorker(wsID, taskID, text string) (map[string]any, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("text is required")
	}
	if w.resumer == nil {
		return nil, ErrNoLauncher
	}
	ex, err := w.workerFor(wsID, taskID)
	if err != nil {
		return nil, err
	}
	switch ex.State {
	case StateCompleted:
		if ex.SessionPath == "" {
			return nil, fmt.Errorf("the worker for %s is still saving its session; try again shortly", taskID)
		}
	case StateExecuting:
		return nil, fmt.Errorf("the worker for %s is mid-turn; call interrupt_agent first, then message_agent", taskID)
	default:
		return nil, fmt.Errorf("the worker for %s is %s and cannot take a message now", taskID, ex.State)
	}
	// An idle worker holds no slot and has no timers: it sits completed. Its
	// resumed turn runs as a live worker again, so it counts against the cap
	// and gets a fresh 4h ceiling and silence clock (resumeCompletedWorkstreamAgent).
	if _, active, workerCap, ok := w.store.WorkerSlots(ex.ID, nil); ok && active >= workerCap {
		return nil, fmt.Errorf("the workstream already has %d of %d workers running; the worker for %s stays idle and can be messaged once one finishes", active, workerCap, taskID)
	}
	msg := "Message from the lead: " + text
	go func() {
		if _, err := w.resumer.resumeExecution(context.Background(), ex, msg); err != nil {
			log.Printf("workstream %s: message worker %s: %v", wsID, taskID, err)
			w.store.InsertActivity(Activity{WorkstreamID: wsID, ExecutionID: ex.ID, Role: RoleWorker, Kind: ActivityEvent,
				Name: "message_agent_failed", Summary: truncateActivity(taskID + ": " + err.Error()), CreatedAt: w.clock.Now().UTC()})
			w.publish(wsID, WorkstreamChange{Kind: "activity"})
		}
	}()
	w.publish(wsID, WorkstreamChange{Kind: "agents", ID: ex.ID})
	return map[string]any{"messaged": taskID, "execution_id": ex.ID, "note": "The worker is resuming with your message."}, nil
}

// AgentStatus is the agent_status tool: state, last report and recent
// messages of a task's worker, read without an LLM call.
func (w *WorkstreamManager) AgentStatus(ctx context.Context, wsID, taskID string) (map[string]any, error) {
	ex, err := w.workerFor(wsID, taskID)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"task_id": taskID, "execution_id": ex.ID, "state": ex.State, "updated_at": ex.UpdatedAt}
	if ex.State == StateCompleted && ex.SessionPath != "" {
		// A long-lived worker: finished its turn, session saved, free to message_agent.
		out["idle"] = true
		out["note"] = "The worker is idle between turns and holds no worker slot; message_agent resumes it with its context."
	}
	if cfg := w.store.GetExecutionAgentConfig(ex.ID); !cfg.IsZero() {
		out["config"] = cfg
	}
	if t, err := w.store.GetTask(wsID, taskID); err == nil && t != nil {
		out["task_status"] = t.Status
		if t.PRURL != "" {
			out["pr_url"] = t.PRURL
		}
	}
	if e, _ := w.store.LastEventFrom(wsID, ex.ID); e != nil {
		var p eventPayload
		json.Unmarshal([]byte(e.Payload), &p)
		out["last_report"] = map[string]any{"kind": e.Kind, "summary": p.Summary, "at": e.CreatedAt}
	}
	if ex.State == StateExecuting && w.ctl != nil {
		if msgs, err := w.ctl.recentMessages(ctx, ex.ID, 5); err == nil {
			out["recent_messages"] = msgs
		} else {
			out["recent_messages_error"] = err.Error()
		}
	}
	return out, nil
}
