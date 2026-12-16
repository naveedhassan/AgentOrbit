package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"
)

// DefaultWakeDebounce is how long the manager waits after an event before
// resuming the lead, so events that arrive together share one resume.
const DefaultWakeDebounce = 5 * time.Second

// maxWakeSessionWaits bounds how often a wake re-checks that the lead's
// session has been saved (it is saved just after the lead's turn completes).
const maxWakeSessionWaits = 30

// Event kinds in the lead's inbox.
const (
	EventProgress = "progress"
	EventBlocked  = "blocked"
	EventDone     = "done"
	EventFailed   = "failed"
)

// executionResumer resumes an execution with a message (restore the session in
// a new container and send it). *Orchestrator implements it.
type executionResumer interface {
	resumeExecution(ctx context.Context, ex *Execution, message string) (ResumeTarget, error)
}

// executionAsker parks an execution on a question for the user.
// *Orchestrator implements it.
type executionAsker interface {
	askUser(execID, question string) error
}

// eventPayload is the JSON stored in events.payload.
type eventPayload struct {
	ExecutionID string `json:"execution_id,omitempty"`
	TaskID      string `json:"task_id,omitempty"`
	Summary     string `json:"summary,omitempty"`
}

// onEvent stores an event in the workstream's lead inbox and schedules a wake.
func (w *WorkstreamManager) onEvent(wsID, kind string, p eventPayload) error {
	b, _ := json.Marshal(p)
	if _, err := w.store.InsertEvent(wsID, kind, string(b), w.clock.Now().UTC()); err != nil {
		return err
	}
	w.publish(wsID, WorkstreamChange{Kind: "events"})
	w.scheduleWake(wsID)
	return nil
}

// ReportStatus is the report_status tool: a worker tells the lead it made
// progress, is blocked, or is done. A done report moves an in-progress task to in_review.
func (w *WorkstreamManager) ReportStatus(wsID, execID, taskID, kind, summary string) error {
	switch kind {
	case EventProgress, EventBlocked, EventDone:
	default:
		return fmt.Errorf("kind must be progress, blocked or done")
	}
	if strings.TrimSpace(summary) == "" {
		return fmt.Errorf("summary is required")
	}
	if kind == EventDone && taskID != "" {
		if t, err := w.store.GetTask(wsID, taskID); err == nil && t != nil && t.Status == TaskInProgress {
			st := TaskInReview
			if _, err := w.UpdateTask(wsID, taskID, TaskUpdate{Status: &st}); err != nil {
				log.Printf("workstream %s: %s to in_review: %v", wsID, taskID, err)
			}
		}
	}
	return w.onEvent(wsID, kind, eventPayload{ExecutionID: execID, TaskID: taskID, Summary: summary})
}

// AskUser is the ask_user tool: the asker's execution moves to
// awaiting_approval with the question pending, which "Waiting on you" lists.
func (w *WorkstreamManager) AskUser(wsID, execID, question string) error {
	if w.asker == nil {
		return ErrNoLauncher
	}
	if err := w.asker.askUser(execID, question); err != nil {
		return err
	}
	w.publish(wsID, WorkstreamChange{Kind: "waiting", ID: execID})
	return nil
}

// scheduleWake resumes the lead after the debounce unless a wake is already
// pending or the lead is mid-turn (its turn end schedules one then).
func (w *WorkstreamManager) scheduleWake(wsID string) {
	w.wakeMu.Lock()
	if w.scheduled[wsID] || w.leadBusy[wsID] {
		w.wakeMu.Unlock()
		return
	}
	w.scheduled[wsID] = true
	w.wakeMu.Unlock()
	go w.wakeAfterDebounce(wsID, 0)
}

func (w *WorkstreamManager) wakeAfterDebounce(wsID string, sessionWaits int) {
	<-w.clock.After(w.debounce)
	w.wakeMu.Lock()
	w.scheduled[wsID] = false
	w.wakeMu.Unlock()
	w.wake(wsID, sessionWaits)
}

// wake resumes the lead once with every undelivered event. At most one lead
// turn runs per workstream.
func (w *WorkstreamManager) wake(wsID string, sessionWaits int) {
	if w.resumer == nil {
		return
	}
	ws, err := w.store.GetWorkstream(wsID)
	if err != nil || ws == nil || ws.LeadExecutionID == "" {
		return
	}
	if ws.State != WorkstreamActive && ws.State != WorkstreamCompleted {
		return // paused or archived: the lead is left alone
	}
	lead, err := w.store.GetExecution(ws.LeadExecutionID)
	if err != nil || lead == nil {
		return
	}
	switch lead.State {
	case StateCompleted:
		if lead.SessionPath == "" { // session still being saved
			if sessionWaits < maxWakeSessionWaits {
				w.wakeMu.Lock()
				if !w.scheduled[wsID] {
					w.scheduled[wsID] = true
					go w.wakeAfterDebounce(wsID, sessionWaits+1)
				}
				w.wakeMu.Unlock()
			}
			return
		}
	default:
		// Still running its first turn (its end schedules a wake), waiting on
		// the user, or dead: nothing to resume.
		return
	}

	w.wakeMu.Lock()
	if w.leadBusy[wsID] {
		w.wakeMu.Unlock()
		return
	}
	w.leadBusy[wsID] = true
	w.wakeMu.Unlock()
	release := func() {
		w.wakeMu.Lock()
		w.leadBusy[wsID] = false
		w.wakeMu.Unlock()
	}

	events, err := w.store.UndeliveredEvents(wsID)
	if err != nil || len(events) == 0 {
		release()
		return
	}
	n, ok, err := w.store.TryIncrementContinuation(lead.ID, LeadContinuationCap)
	if err != nil || !ok {
		log.Printf("workstream %s: lead resume not allowed (count %d, err %v)", wsID, n, err)
		release()
		return
	}
	ids := make([]int64, len(events))
	for i, e := range events {
		ids[i] = e.ID
	}
	if err := w.store.MarkEventsDelivered(ids, w.clock.Now().UTC()); err != nil {
		log.Printf("workstream %s: mark events delivered: %v", wsID, err)
		release()
		return
	}
	w.reopen(wsID) // a late event on a completed workstream: back to active
	if _, err := w.resumer.resumeExecution(context.Background(), lead, summarizeEvents(events)); err != nil {
		log.Printf("workstream %s: resume lead: %v", wsID, err)
		w.store.UnmarkEventsDelivered(ids)
		release()
		return
	}
	w.publish(wsID, WorkstreamChange{Kind: "agents", ID: lead.ID})
}

// summarizeEvents is the one message the lead gets for a batch.
func summarizeEvents(events []WorkstreamEvent) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d update(s) from your workstream since your last turn:\n", len(events))
	for _, e := range events {
		var p eventPayload
		json.Unmarshal([]byte(e.Payload), &p)
		who := p.TaskID
		if who == "" {
			who = "workstream"
		}
		fmt.Fprintf(&b, "- %s %s", who, e.Kind)
		if p.ExecutionID != "" {
			fmt.Fprintf(&b, " (worker %s)", shortID(p.ExecutionID))
		}
		if p.Summary != "" {
			fmt.Fprintf(&b, ": %s", p.Summary)
		}
		b.WriteString("\n")
	}
	b.WriteString("\nReview them, update tasks, start more workers if needed, then end your turn.")
	return b.String()
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// onResumeDone runs when a resumed turn ends: the lead may be woken again
// for events that arrived meanwhile.
func (w *WorkstreamManager) onResumeDone(execID string) {
	role, wsID := w.store.ExecutionRoleWorkstream(execID)
	if wsID == "" || role != RoleLead {
		return
	}
	w.wakeMu.Lock()
	w.leadBusy[wsID] = false
	w.wakeMu.Unlock()
	if pending, _ := w.store.UndeliveredEvents(wsID); len(pending) > 0 {
		w.scheduleWake(wsID)
	}
}

// onExecutionTransition feeds the inbox from execution state: a lead that
// finished its turn may need waking; a worker that ends without reporting is
// reported on its behalf.
func (w *WorkstreamManager) onExecutionTransition(ex *Execution, to ExecutionState) {
	role, wsID := w.store.ExecutionRoleWorkstream(ex.ID)
	if wsID == "" {
		return
	}
	switch to {
	case StateAwaitingApproval, StateExecuting, StateRejected, StateDeadLetter, StateCompleted:
		w.publish(wsID, WorkstreamChange{Kind: "waiting", ID: ex.ID})
	}
	switch role {
	case RoleLead:
		if to == StateCompleted {
			if pending, _ := w.store.UndeliveredEvents(wsID); len(pending) > 0 {
				w.scheduleWake(wsID)
			}
		}
	case RoleWorker:
		taskID := w.store.ExecutionTaskID(ex.ID)
		switch to {
		case StateCompleted:
			// done or blocked is already the worker's last word; only a
			// worker that said nothing, or only progress, is reported for.
			if !w.store.HasEventFrom(wsID, EventDone, ex.ID) && !w.store.HasEventFrom(wsID, EventBlocked, ex.ID) {
				w.onEvent(wsID, EventDone, eventPayload{ExecutionID: ex.ID, TaskID: taskID, Summary: "worker finished without a status report"})
			}
		case StateDeadLetter, StateFailed:
			w.onEvent(wsID, EventFailed, eventPayload{ExecutionID: ex.ID, TaskID: taskID, Summary: "worker " + string(to) + ": " + ex.Error})
		case StateRejected:
			// The operator turned the worker's gate down; without this the
			// task would sit in_progress and the lead would never hear.
			w.onEvent(wsID, EventFailed, eventPayload{ExecutionID: ex.ID, TaskID: taskID, Summary: "worker rejected by the operator"})
		}
	}
	// A lead settling or a worker ending may be the last thing the
	// workstream was waiting for.
	if to.IsTerminal() {
		w.settleCompletion(wsID)
	}
}

// RecoverWakes schedules a wake for every workstream whose inbox has
// undelivered events (run at startup).
func (w *WorkstreamManager) RecoverWakes() {
	ids, err := w.store.WorkstreamsWithUndeliveredEvents()
	if err != nil {
		log.Printf("workstreams: recover wakes: %v", err)
		return
	}
	for _, id := range ids {
		w.scheduleWake(id)
	}
}

// SettleAll applies the completion rule to every active workstream (run at
// startup, so workstreams that finished before the rule existed settle).
func (w *WorkstreamManager) SettleAll() {
	list, err := w.store.ListWorkstreams(nil) // nil: every owner
	if err != nil {
		log.Printf("workstreams: settle all: %v", err)
		return
	}
	for _, ws := range list {
		if ws.State == WorkstreamActive {
			w.settleCompletion(ws.ID)
		}
	}
}

// WaitingItem is an execution of the workstream that is waiting on the user:
// an ask_user question, a tool gate, or a confidence review.
type WaitingItem struct {
	ExecutionID string     `json:"execution_id"`
	Role        string     `json:"role"`
	TaskID      string     `json:"task_id,omitempty"`
	Kind        string     `json:"kind"` // question, tool_gate, review
	Title       string     `json:"title,omitempty"`
	Question    string     `json:"question,omitempty"`
	Tool        string     `json:"tool,omitempty"`
	GatedAt     time.Time  `json:"gated_at"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
}

// WaitingOnYou is the "Waiting on you" list of a workstream.
type WaitingOnYou struct {
	Approvals []WaitingItem `json:"approvals"`
	InReview  []*Task       `json:"in_review"`
}

// Waiting lists the workstream's executions in awaiting_approval and its
// tasks in in_review.
func (w *WorkstreamManager) Waiting(wsID string) (*WaitingOnYou, error) {
	execs, err := w.store.GetByState(StateAwaitingApproval, "workstream_id = ?", wsID)
	if err != nil {
		return nil, err
	}
	out := &WaitingOnYou{Approvals: []WaitingItem{}, InReview: []*Task{}}
	for _, ex := range execs {
		role, _ := w.store.ExecutionRoleWorkstream(ex.ID)
		item := WaitingItem{ExecutionID: ex.ID, Role: role, TaskID: w.store.ExecutionTaskID(ex.ID), Kind: "review", GatedAt: ex.UpdatedAt}
		if pa := ex.PendingAction; pa != nil {
			item.Title, item.Tool, item.GatedAt = pa.Title, pa.Tool, pa.GatedAt
			if !pa.ExpiresAt.IsZero() {
				e := pa.ExpiresAt
				item.ExpiresAt = &e
			}
			switch {
			case pa.Kind == PendingKindQuestion:
				item.Kind, item.Question = "question", pa.Question
			case pa.PermissionID != "":
				item.Kind = "tool_gate"
			}
		}
		out.Approvals = append(out.Approvals, item)
	}
	tasks, err := w.store.ListTasks(wsID)
	if err != nil {
		return nil, err
	}
	for _, t := range tasks {
		if t.Status == TaskInReview {
			out.InReview = append(out.InReview, t)
		}
	}
	return out, nil
}
