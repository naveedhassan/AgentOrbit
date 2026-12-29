package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

var (
	// ErrNotAnswerable: the execution is not waiting on a question or tool gate.
	ErrNotAnswerable = errors.New("execution is not waiting for an answer")
	// ErrAnswerExpired: the 24 hour wait ran out; the execution is dead-lettered.
	ErrAnswerExpired = errors.New("the question expired")
)

// answerHeartbeat is how often a resumed, answered execution refreshes its
// activity while its turn runs, so the silence timeout does not fire on a
// turn that holds no SSE subscription.
var answerHeartbeat = time.Minute

// answerWait tracks one resumed turn of an answered question.
type answerWait struct {
	done chan struct{}
	err  error
	mu   sync.Mutex
	// settleOnError: a failed turn leaves the execution completed (a woken
	// lead) instead of failing or retrying it as a first run would.
	settleOnError bool
}

// askUser is the ask_user tool: it records the question as a pending action
// and parks the execution in awaiting_approval. The asker is told to end its
// turn; the answer later resumes it (AnswerExecution). The execution may be
// executing (first turn) or completed (a lead resumed by a wake-up).
func (o *Orchestrator) askUser(execID, question string) error {
	return o.ask(execID, question, "", "")
}

// askGate parks the foreman on a blueprint gate: an ask_user question whose
// answer is also stored on the task (onGateAnswer).
func (o *Orchestrator) askGate(execID, question, taskID, gate string) error {
	return o.ask(execID, question, taskID, gate)
}

func (o *Orchestrator) ask(execID, question, taskID, gate string) error {
	question = strings.TrimSpace(question)
	if question == "" {
		return errors.New("question is required")
	}
	ex, err := o.store.GetExecution(execID)
	if err != nil {
		return err
	}
	if ex == nil {
		return fmt.Errorf("execution %s not found", execID)
	}
	switch ex.State {
	case StateExecuting, StateCompleted:
	case StateAwaitingApproval:
		return errors.New("a question is already waiting for the user")
	default:
		return fmt.Errorf("cannot ask the user while the execution is %s", ex.State)
	}
	now := o.now()
	pa := &PendingAction{
		Kind:      PendingKindQuestion,
		Tool:      "ask_user",
		Gate:      gate,
		TaskID:    taskID,
		Question:  question,
		Title:     question,
		GatedAt:   now,
		ExpiresAt: now.Add(24 * time.Hour),
	}
	if err := o.transition(ex, StateAwaitingApproval, "question: "+truncate(question, 80), &Execution{PendingAction: pa}); err != nil {
		if errors.Is(err, ErrStateConflict) {
			return errors.New("the execution changed state; try again")
		}
		return err
	}
	if o.chatRelay != nil {
		o.chatRelay.SendToBrowser(ex.ID, ChatClientEvent{
			Type: "gate",
			Payload: map[string]interface{}{
				"title":     pa.Title,
				"tool_type": pa.Tool,
				"question":  question,
				"timestamp": pa.GatedAt.Format(time.RFC3339),
			},
		})
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// parkIfAsked runs when an agent turn ends. If the agent asked the user a
// question during the turn, it saves the conversation and session, frees the
// container, and returns true: the execution stays in awaiting_approval until
// answered. Otherwise it does nothing.
func (o *Orchestrator) parkIfAsked(ctx context.Context, ex *Execution, oc AgentClient, addr string, resp json.RawMessage) bool {
	cur, err := o.store.GetExecution(ex.ID)
	if err != nil || cur == nil || cur.State != StateAwaitingApproval ||
		cur.PendingAction == nil || cur.PendingAction.Kind != PendingKindQuestion {
		return false
	}
	o.collectOutput(ctx, oc, addr, cur.SessionID, resp, cur)
	if err := o.persistConversation(cur); err != nil {
		log.Printf("exec %s: persist conversation before question: %v", ex.ID[:8], err)
	}
	if ex.PoolPS == nil {
		cur.PoolPS = nil
		if err := o.manager.PreserveSession(ctx, cur, o.containerNameFor(cur), o.cfg.DataRoot); err != nil {
			log.Printf("exec %s: preserve session before question: %v", ex.ID[:8], err)
		} else if cur.SessionPath != "" {
			if err := o.store.UpdateSessionPath(cur.ID, cur.SessionPath); err != nil {
				log.Printf("exec %s: persist session path: %v", ex.ID[:8], err)
			}
		}
	}
	o.cleanupContainer(ex)
	return true
}

// AnswerExecution answers the question or tool gate an execution is waiting
// on. A question resumes the asker through the resume core (restore the saved
// session in a new container and send the answer) and, once that turn ends,
// completes the execution. Only the first answer wins: the state change is a
// compare-and-swap. A tool gate answers the permission request and continues
// the live run (approved=false rejects it).
func (o *Orchestrator) AnswerExecution(ctx context.Context, ex *Execution, answer string, approved bool) error {
	if ex.State != StateAwaitingApproval || ex.PendingAction == nil {
		return ErrNotAnswerable
	}
	pa := ex.PendingAction
	if !pa.ExpiresAt.IsZero() && o.now().After(pa.ExpiresAt) {
		o.expireApproval(ex)
		return ErrAnswerExpired
	}
	if pa.Kind != PendingKindQuestion {
		return o.answerGate(ctx, ex, approved)
	}
	if strings.TrimSpace(answer) == "" {
		return errors.New("answer is required")
	}

	ex.PendingAction = nil
	if err := o.transition(ex, StateExecuting, "answered", nil); err != nil {
		ex.PendingAction = pa
		ex.State = StateAwaitingApproval
		return err
	}
	revert := func(reason string) {
		ex.PendingAction = pa
		if err := o.transition(ex, StateAwaitingApproval, reason, &Execution{PendingAction: pa}); err != nil {
			log.Printf("exec %s: revert to awaiting_approval: %v", ex.ID[:8], err)
		}
	}
	n, ok, err := o.store.TryIncrementContinuation(ex.ID, defaultContinuationCap)
	if err != nil {
		revert("answer failed: continuation count")
		return fmt.Errorf("continuation count: %w", err)
	}
	if !ok {
		revert("answer refused: continuation cap")
		return fmt.Errorf("maximum continuations (%d) reached", n)
	}

	msg := answerMessage(pa.Question, answer)
	if pa.Gate != "" && o.onGateAnswer != nil {
		msg += o.onGateAnswer(ex.ID, pa.TaskID, pa.Gate, answer)
	}
	if o.resumeNote != nil {
		msg += o.resumeNote(ex.ID)
	}
	o.store.SetResumeMessage(ex.ID, msg)
	wait := &answerWait{done: make(chan struct{})}
	o.answerWaits.Store(ex.ID, wait)
	if _, err := o.resumeExecution(ctx, ex, msg); err != nil {
		o.answerWaits.Delete(ex.ID)
		o.store.RefundContinuation(ex.ID)
		revert("answer failed: " + err.Error())
		return fmt.Errorf("resume: %w", err)
	}
	go o.finishAnswered(ex.ID, wait)
	return nil
}

func answerMessage(question, answer string) string {
	return "You paused to ask the user a question, and they have answered. Continue the task from where you stopped, using the answer.\n\n" +
		"Your question: " + question + "\n\nThe user's answer: " + answer
}

// expireApproval dead-letters an execution whose wait ran out (same path as
// the executor's 24 hour sweep).
func (o *Orchestrator) expireApproval(ex *Execution) {
	o.transition(ex, StateTimedOut, "approval timeout", &Execution{Error: "approval timed out after 24h"})
	o.transition(ex, StateDeadLetter, "approval timeout", &Execution{Error: "approval timed out after 24h"})
	o.cleanupContainer(ex)
}

// answerGate answers a tool-permission gate: the agent is still waiting in its
// live container, so the permission reply lets it proceed.
func (o *Orchestrator) answerGate(ctx context.Context, ex *Execution, approved bool) error {
	if ex.PendingAction.PermissionID == "" {
		return ErrNotAnswerable // confidence reviews use approve / reject
	}
	sb, err := o.store.GetSandbox(ex.SandboxID)
	if err != nil || sb == nil {
		return errors.New("sandbox not found")
	}
	oc := o.newAgent(sb.Password)
	addr := agentAddr(o.manager, containerNameFrom(ex, sb))
	resp := "once"
	if !approved {
		resp = "reject"
	}
	if err := oc.RespondPermission(ctx, addr, ex.SessionID, ex.PendingAction.PermissionID, resp); err != nil {
		return fmt.Errorf("respond permission: %w", err)
	}
	if !approved {
		if err := o.transition(ex, StateRejected, "operator rejected", nil); err != nil {
			return err
		}
		o.cleanupContainer(ex)
		return nil
	}
	go o.ContinueAfterGate(context.Background(), ex)
	return nil
}

// noteResumeErr records why an answered turn failed, for finishAnswered.
func (o *Orchestrator) noteResumeErr(execID string, err error) {
	if v, ok := o.answerWaits.Load(execID); ok {
		w := v.(*answerWait)
		w.mu.Lock()
		w.err = err
		w.mu.Unlock()
	}
}

// signalAnswerDone is called when a resumed turn ends.
func (o *Orchestrator) signalAnswerDone(execID string) {
	if v, ok := o.answerWaits.Load(execID); ok {
		w := v.(*answerWait)
		select {
		case <-w.done:
		default:
			close(w.done)
		}
	}
}

// finishAnswered waits for the answered turn to end, keeping the execution's
// activity fresh meanwhile, then completes it: output from the last assistant
// message, delivery, completed. If the agent asked again the execution is
// already awaiting_approval and is left there.
func (o *Orchestrator) finishAnswered(execID string, w *answerWait) {
	defer o.answerWaits.Delete(execID)
	touch := o.activityToucher(execID)
	tick := time.NewTicker(answerHeartbeat)
	defer tick.Stop()
	for waiting := true; waiting; {
		select {
		case <-w.done:
			waiting = false
		case <-tick.C:
			touch()
		}
	}

	ex, err := o.store.GetExecution(execID)
	if err != nil || ex == nil || ex.State != StateExecuting {
		return // asked again, timed out, or stopped meanwhile
	}
	w.mu.Lock()
	turnErr := w.err
	w.mu.Unlock()
	if turnErr != nil {
		if w.settleOnError {
			log.Printf("exec %s: resumed turn failed, settling completed: %v", ex.ID[:8], turnErr)
			o.transition(ex, StateCompleted, "resumed turn failed: "+turnErr.Error(), nil)
			if o.onResumeFailed != nil {
				o.onResumeFailed(ex.ID, turnErr)
			}
			return
		}
		o.handleExecutionError(ex, fmt.Errorf("resume send: %w", turnErr))
		return
	}

	ctx := context.Background()
	output := lastAssistantOutput(ex.ChatLog)
	artifacts := o.collectArtifacts(ex.ID)
	if err := o.transition(ex, StateCollecting, "answered turn complete", &Execution{Artifacts: artifacts}); err != nil {
		return
	}
	if err := o.transition(ex, StateDelivering, "answered turn complete", &Execution{Output: output}); err != nil {
		return
	}
	if err := o.deliverOutput(ctx, ex, output); err != nil {
		log.Printf("exec %s: delivery after answer failed: %v", ex.ID[:8], err)
		if isRetryable(err) && ex.Attempt < ex.MaxAttempts {
			next := o.now().Add(o.backoffDuration(ex.Attempt + 1))
			o.transition(ex, StateDeliveryRetrying, "delivery: "+err.Error(), &Execution{Attempt: ex.Attempt + 1, NextRetryAt: &next, Error: err.Error()})
		} else if !isRetryable(err) {
			o.transition(ex, StateFailed, "delivery non-retryable: "+err.Error(), &Execution{Error: err.Error()})
		} else {
			o.transition(ex, StateDeadLetter, "delivery max attempts: "+err.Error(), &Execution{Error: err.Error()})
		}
		return
	}
	if err := o.transition(ex, StateCompleted, "done", nil); err != nil {
		return
	}
	if o.chatRelay != nil {
		o.chatRelay.SendToBrowser(ex.ID, ChatClientEvent{
			Type: "execution_complete",
			Payload: map[string]interface{}{
				"state":       string(StateCompleted),
				"has_session": ex.SessionPath != "",
			},
		})
	}
}

// lastAssistantOutput shapes the final assistant message of a chat log like
// the output of a normal run.
func lastAssistantOutput(chatLog json.RawMessage) json.RawMessage {
	var msgs []ChatMessage
	json.Unmarshal(chatLog, &msgs)
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" {
			b, _ := json.Marshal(map[string]interface{}{"parts": []MessagePart{{Type: "text", Text: msgs[i].Content}}})
			return b
		}
	}
	return json.RawMessage(`{}`)
}
