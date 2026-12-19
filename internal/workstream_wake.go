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

// HumanWakeDebounce is the shorter wait before waking the lead for a human
// message, so chat feels live.
const HumanWakeDebounce = time.Second

// maxWakeSessionWaits bounds how often a wake re-checks that the lead's
// session has been saved (it is saved just after the lead's turn completes).
const maxWakeSessionWaits = 30

// Event kinds in the lead's inbox.
const (
	EventProgress = "progress"
	EventBlocked  = "blocked"
	EventDone     = "done"
	EventFailed   = "failed"

	EventHumanMessage = "human_message"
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

// executionAnswerer answers the question an execution is parked on.
// *Orchestrator implements it.
type executionAnswerer interface {
	AnswerExecution(ctx context.Context, ex *Execution, answer string, approved bool) error
}

// eventPayload is the JSON stored in events.payload.
type eventPayload struct {
	ExecutionID string `json:"execution_id,omitempty"`
	TaskID      string `json:"task_id,omitempty"`
	Summary     string `json:"summary,omitempty"`
	Text        string `json:"text,omitempty"`
	UserID      string `json:"user_id,omitempty"`
	Path        string `json:"path,omitempty"`
}

// SendMessage is the human route to the lead. When the lead is parked on a
// question it asked (ask_user), the text is the answer: the lead resumes with
// it at once, since a parked lead reads no inbox. Otherwise the text joins the
// inbox as a human_message event and the lead is woken after a short debounce;
// a busy lead keeps it queued until its turn ends. It reports whether the
// text answered a question.
func (w *WorkstreamManager) SendMessage(wsID, userID, text string) (answered bool, err error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return false, fmt.Errorf("%w: text is required", ErrInvalidWorkstream)
	}
	now := w.clock.Now().UTC()
	answered = w.answerLeadQuestion(wsID, text)
	if !answered {
		b, _ := json.Marshal(eventPayload{Text: text, UserID: userID})
		if _, err := w.store.InsertEvent(wsID, EventHumanMessage, string(b), now); err != nil {
			return false, err
		}
	}
	if _, err := w.store.InsertActivity(Activity{WorkstreamID: wsID, Kind: ActivityHumanMessage,
		Name: EventHumanMessage, Summary: text, CreatedAt: now}); err != nil {
		log.Printf("workstream %s: log human message: %v", wsID, err)
	}
	w.publish(wsID, WorkstreamChange{Kind: "events"})
	w.publish(wsID, WorkstreamChange{Kind: "activity"})
	if !answered {
		w.scheduleWake(wsID)
	}
	return answered, nil
}

// answerLeadQuestion answers the lead's pending ask_user question with text.
// It reports false, leaving the text for the inbox, when the lead is not
// waiting on a question or the answer could not be delivered.
func (w *WorkstreamManager) answerLeadQuestion(wsID, text string) bool {
	if w.answerer == nil {
		return false
	}
	ws, err := w.store.GetWorkstream(wsID)
	if err != nil || ws == nil || ws.LeadExecutionID == "" {
		return false
	}
	ex, err := w.store.GetExecution(ws.LeadExecutionID)
	if err != nil || ex == nil || ex.State != StateAwaitingApproval ||
		ex.PendingAction == nil || ex.PendingAction.Kind != PendingKindQuestion {
		return false
	}
	if err := w.answerer.AnswerExecution(context.Background(), ex, text, true); err != nil {
		log.Printf("workstream %s: chat message as answer: %v", wsID, err)
		return false
	}
	return true
}

// wakeDelay is the debounce for the next wake: short when a human message
// is waiting in the inbox.
func (w *WorkstreamManager) wakeDelay(wsID string) time.Duration {
	if events, err := w.store.UndeliveredEvents(wsID); err == nil {
		for _, e := range events {
			if e.Kind == EventHumanMessage {
				return min(w.debounce, HumanWakeDebounce)
			}
		}
	}
	return w.debounce
}

// onEvent stores an event in the workstream's lead inbox and schedules a wake.
func (w *WorkstreamManager) onEvent(wsID, kind string, p eventPayload) error {
	b, _ := json.Marshal(p)
	if _, err := w.store.InsertEvent(wsID, kind, string(b), w.clock.Now().UTC()); err != nil {
		return err
	}
	w.publish(wsID, WorkstreamChange{Kind: "events"})
	w.publish(wsID, WorkstreamChange{Kind: "activity"})
	// Agents write the shared folder directly, without a change of their own;
	// their reports are the signal to refresh file views.
	w.publish(wsID, WorkstreamChange{Kind: "files"})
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
	if err := w.onEvent(wsID, kind, eventPayload{ExecutionID: execID, TaskID: taskID, Summary: summary}); err != nil {
		return err
	}
	if kind == EventDone {
		w.endWorkerAfterDone(execID)
	}
	return nil
}

// workerDoneGrace is how long a worker's turn gets to end after it reports
// done ("report done, then end your turn") before the orchestrator ends it.
var workerDoneGrace = 2 * time.Minute

// endWorkerAfterDone makes sure a worker that said it is done does not sit
// executing until the activity timeout kills it as failed. Nothing happens if
// the turn ended on its own, which is the normal case.
func (w *WorkstreamManager) endWorkerAfterDone(execID string) {
	if w.ctl == nil || w.store.ExecutionRole(execID) != RoleWorker {
		return
	}
	// The turn that reported done. If the worker is resumed within the grace
	// (a message, a PR fix, an automation), the new turn must not be ended.
	var turnStart *time.Time
	if ex, err := w.store.GetExecution(execID); err == nil && ex != nil && ex.StartedAt != nil {
		t := *ex.StartedAt
		turnStart = &t
	}
	go func() {
		<-w.clock.After(workerDoneGrace)
		if err := w.ctl.endExecution(context.Background(), execID, turnStart); err != nil {
			log.Printf("exec %s: end after done report: %v", execID[:8], err)
		}
	}()
}

// AskUser is the ask_user tool: the asker's execution moves to
// awaiting_approval with the question pending, which "Waiting on you" lists.
func (w *WorkstreamManager) AskUser(wsID, execID, question string) error {
	return w.askHuman(wsID, execID, question, NotifyAskUser)
}

// askHuman is AskUser with the notification kind (ask_lead at low autonomy
// reaches the human through here).
func (w *WorkstreamManager) askHuman(wsID, execID, question, kind string) error {
	if w.asker == nil {
		return ErrNoLauncher
	}
	if err := w.asker.askUser(execID, question); err != nil {
		return err
	}
	w.publish(wsID, WorkstreamChange{Kind: "waiting", ID: execID})
	w.notify(wsID, kind, "An agent is asking you a question", question, execID)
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
	<-w.clock.After(w.wakeDelay(wsID))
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
	if err := w.store.MarkEventsDeliveredTo(ids, w.clock.Now().UTC(), LeadTurnKey(lead.ID, n)); err != nil {
		log.Printf("workstream %s: mark events delivered: %v", wsID, err)
		release()
		return
	}
	w.reopen(wsID) // a late event on a completed workstream: back to active
	if _, err := w.resumer.resumeExecution(context.Background(), lead, summarizeEvents(events)+w.stageNote(wsID, events)+w.prStateNote(wsID)); err != nil {
		log.Printf("workstream %s: resume lead: %v", wsID, err)
		w.store.UnmarkEventsDelivered(ids)
		w.store.RefundContinuation(lead.ID)
		release()
		w.leadResumeFailed(wsID, err)
		return
	}
	w.wakeMu.Lock()
	delete(w.wakeFails, wsID)
	w.wakeMu.Unlock()
	w.publish(wsID, WorkstreamChange{Kind: "agents", ID: lead.ID})
}

// maxWakeRetries is how many times a failed lead resume is retried by itself
// (after the first attempt); wakeRetryBackoff is the wait before each retry.
const maxWakeRetries = 3

var wakeRetryBackoff = []time.Duration{15 * time.Second, 45 * time.Second, 2 * time.Minute}

// leadResumeFailed handles a lead that could not be woken (its restore
// container did not become ready, for example). The events stay in the inbox;
// the chat says what happened, and the wake is tried again after a backoff.
// After the last retry the events wait for the next message or update.
func (w *WorkstreamManager) leadResumeFailed(wsID string, err error) {
	w.wakeMu.Lock()
	w.wakeFails[wsID]++
	n := w.wakeFails[wsID]
	retry := n <= maxWakeRetries
	if !retry {
		delete(w.wakeFails, wsID) // a later message starts the count again
	}
	w.wakeMu.Unlock()

	reason := "the lead's container did not become ready in time"
	if !strings.Contains(err.Error(), "deadline exceeded") {
		reason = truncateActivity(err.Error())
	}
	msg := fmt.Sprintf("Could not wake the lead (attempt %d of %d): %s.", n, maxWakeRetries+1, reason)
	var backoff time.Duration
	if retry {
		backoff = wakeRetryBackoff[min(n-1, len(wakeRetryBackoff)-1)]
		msg += fmt.Sprintf(" Trying again in %s.", backoff)
	} else {
		msg += " Giving up for now; your messages are kept, and the next message or update tries again."
	}
	if _, ierr := w.store.InsertActivity(Activity{WorkstreamID: wsID, Role: "system", Kind: ActivityStateChange,
		Name: "lead_resume_failed", Summary: msg, CreatedAt: w.clock.Now()}); ierr == nil {
		w.publish(wsID, WorkstreamChange{Kind: "activity"})
	}
	if retry {
		go func() {
			<-w.clock.After(backoff)
			w.wake(wsID, 0)
		}()
	}
}

// summarizeEvents is the one message the lead gets for a batch.
func summarizeEvents(events []WorkstreamEvent) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d update(s) from your workstream since your last turn:\n", len(events))
	ordered := make([]WorkstreamEvent, 0, len(events))
	for _, e := range events { // human messages first
		if e.Kind == EventHumanMessage {
			ordered = append(ordered, e)
		}
	}
	for _, e := range events {
		if e.Kind != EventHumanMessage {
			ordered = append(ordered, e)
		}
	}
	for _, e := range ordered {
		var p eventPayload
		json.Unmarshal([]byte(e.Payload), &p)
		if e.Kind == EventHumanMessage {
			fmt.Fprintf(&b, "- The user wrote: %s\n", p.Text)
			continue
		}
		if e.Kind == EventFileComment {
			fmt.Fprintf(&b, "- The user commented on shared file %s: %s\n", p.Path, p.Text)
			continue
		}
		if e.Kind == EventStage {
			fmt.Fprintf(&b, "- %s is at stage %s, which you run yourself now:\n%s\n", p.TaskID, p.Summary, indent(p.Text))
			continue
		}
		if e.Kind == EventAutomation {
			fmt.Fprintf(&b, "- Automation fired: %s\n", p.Summary)
			continue
		}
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

// onResumeFailed runs when a lead turn that had started (the wake returned,
// the turn ran in the background) failed, e.g. its kept container did not
// take the prompt. The events that turn was given go back to the inbox and
// the wake is retried with backoff, as for a resume that failed to start.
func (w *WorkstreamManager) onResumeFailed(execID string, err error) {
	role, wsID := w.store.ExecutionRoleWorkstream(execID)
	if wsID == "" {
		return
	}
	if role == RoleWorker {
		// A message_agent resume whose turn failed: the worker settled back
		// to idle without the message. Tell the lead so it can send again.
		if eerr := w.onEvent(wsID, EventMessageFailed, eventPayload{ExecutionID: execID, TaskID: w.store.ExecutionTaskID(execID),
			Summary: "your message did not reach the worker (" + truncateActivity(err.Error()) + "); it is idle again, send it again with message_agent"}); eerr != nil {
			log.Printf("workstream %s: message_failed event: %v", wsID, eerr)
		}
		return
	}
	if role != RoleLead {
		return
	}
	n, cerr := w.store.GetContinuations(execID)
	if cerr != nil {
		return
	}
	back := w.store.UnmarkTurnEvents(wsID, LeadTurnKey(execID, n))
	log.Printf("workstream %s: lead turn failed (%v); %d event(s) back in the inbox", wsID, err, back)
	if back == 0 {
		return
	}
	w.wakeMu.Lock()
	w.leadBusy[wsID] = false
	w.wakeMu.Unlock()
	w.leadResumeFailed(wsID, err)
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
	case StateAwaitingApproval, StateExecuting, StateRejected, StateDeadLetter, StateCompleted, StateFailed:
		w.publish(wsID, WorkstreamChange{Kind: "waiting", ID: ex.ID})
	}
	// A tool approval gate waits on the human. Questions notify from
	// askHuman, which knows whether ask_user or ask_lead raised them.
	if to == StateAwaitingApproval {
		if pa := ex.PendingAction; pa != nil && pa.Kind != PendingKindQuestion {
			w.notify(wsID, NotifyApproval, "Approval needed", pa.Title, ex.ID)
		}
	}
	switch role {
	case RoleLead:
		if to == StateFailed || to == StateDeadLetter {
			w.onLeadFailed(wsID, ex)
		}
		if to == StateCompleted {
			w.recordLeadReply(wsID, ex.ID)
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
			if !w.store.HasEventFrom(wsID, EventDone, ex.ID) && !w.store.HasEventFrom(wsID, EventBlocked, ex.ID) &&
				!w.store.HasEventFrom(wsID, EventInterrupted, ex.ID) {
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
		if ws.State != WorkstreamActive {
			continue
		}
		// A lead that failed before failures were tracked (or while the
		// orchestrator was down) still marks its workstream failed.
		if ws.LeadExecutionID != "" {
			if lead, err := w.store.GetExecution(ws.LeadExecutionID); err == nil && lead != nil &&
				(lead.State == StateFailed || lead.State == StateDeadLetter) {
				w.onLeadFailed(ws.ID, lead)
				continue
			}
		}
		w.settleCompletion(ws.ID)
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

// maxLeadReply caps a lead reply stored in the feed (activity summaries stop at 500).
const maxLeadReply = 4000

// leadReplyText is the last text part of an execution's output: the closing
// message of the turn. Earlier text parts are the agent thinking aloud between
// tool calls, which the chat should not show as its answer.
func leadReplyText(output json.RawMessage) string {
	var o struct {
		Parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"parts"`
	}
	if json.Unmarshal(output, &o) != nil {
		return ""
	}
	for i := len(o.Parts) - 1; i >= 0; i-- {
		p := o.Parts[i]
		if t := strings.TrimSpace(p.Text); t != "" && (p.Type == "text" || p.Type == "") {
			return t
		}
	}
	return ""
}

// recordLeadReply puts the lead's closing message of a turn into the activity
// feed, so the chat shows what it said and not only the tools it called. A
// turn that settles without new output (a failed resume) repeats the previous
// reply, which is skipped.
func (w *WorkstreamManager) recordLeadReply(wsID, execID string) {
	ex, err := w.store.GetExecution(execID)
	if err != nil || ex == nil {
		return
	}
	text := leadReplyText(ex.Output)
	if text == "" {
		return
	}
	w.recordLeadText(wsID, execID, text, true)
}

// recordLeadText adds one piece of the lead's text to the feed and tells an
// open chat to refresh. With skipSame, a text equal to (or ending in) the lead's
// previous one is dropped: the closing message of a turn was usually written live already.
func (w *WorkstreamManager) recordLeadText(wsID, execID, text string, skipSame bool) {
	if text = cleanNarration(text, true); text == "" {
		return
	}
	if r := []rune(text); len(r) > maxLeadReply {
		text = string(r[:maxLeadReply]) + "..."
	}
	if skipSame {
		var last string
		w.store.db.QueryRow(`SELECT summary FROM activity WHERE execution_id = ? AND kind = ? AND name = 'message'
			ORDER BY id DESC LIMIT 1`, execID, ActivityEvent).Scan(&last)
		// The closing message can carry a lead-in the live text did not
		// ("Let me do both." + the part already written), so a long enough
		// last message found inside it counts as the same text.
		if last == text || (len(last) >= 20 && strings.Contains(text, last)) {
			return
		}
	}
	if _, err := w.store.InsertActivity(Activity{WorkstreamID: wsID, ExecutionID: execID, Role: RoleLead,
		Kind: ActivityEvent, Name: "message", Summary: text, CreatedAt: w.clock.Now()}); err == nil {
		w.publish(wsID, WorkstreamChange{Kind: "activity"}) // an open chat refreshes
	}
}

// indent indents every line of s for a bullet list.
func indent(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i, l := range lines {
		lines[i] = "  " + l
	}
	return strings.Join(lines, "\n")
}
