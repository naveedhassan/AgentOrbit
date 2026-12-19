package internal

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"
)

func (o *Orchestrator) RecoverOnStartup(ctx context.Context) error {
	execs, err := o.store.GetNonTerminal()
	if err != nil {
		return fmt.Errorf("list non-terminal: %w", err)
	}
	if len(execs) == 0 {
		log.Println("recovery: no non-terminal executions found")
		return nil
	}
	log.Printf("recovery: found %d non-terminal executions", len(execs))

	for _, ex := range execs {
		o.recoverExecution(ctx, ex)
	}
	return nil
}

func (o *Orchestrator) recoverExecution(ctx context.Context, ex *Execution) {
	log.Printf("recovery: execution %s in state %s (attempt %d/%d)", ex.ID, ex.State, ex.Attempt, ex.MaxAttempts)

	switch ex.State {
	case StateProvisioning:
		o.recoverProvisioning(ctx, ex)
	case StateExecuting:
		o.recoverExecuting(ctx, ex)
	case StateCollecting:
		o.recoverCollecting(ctx, ex)
	case StateDelivering:
		o.recoverDelivering(ctx, ex)
	case StateDeliveryRetrying:
		o.recoverDeliveryRetrying(ctx, ex)
	case StateAwaitingApproval:
		o.recoverAwaitingApproval(ctx, ex)
	case StateQueued, StateReceived:
	case StateRetrying:
	case StateTimedOut:
		o.recoverTimedOut(ctx, ex)
	default:
	}
}

func (o *Orchestrator) recoverAwaitingApproval(ctx context.Context, ex *Execution) {
	if ex.PendingAction != nil && !ex.PendingAction.ExpiresAt.IsZero() && o.now().After(ex.PendingAction.ExpiresAt) {
		log.Printf("recovery: exec %s approval expired, transitioning to dead_letter", ex.ID)
		o.transition(ex, StateTimedOut, "recovery: approval expired", &Execution{
			Error: "approval expired",
		})
		o.transition(ex, StateDeadLetter, "recovery: approval expired", &Execution{
			Error: "approval expired",
		})
		return
	}

	log.Printf("recovery: exec %s awaiting_approval, gate still valid, leaving as-is", ex.ID)
}

func (o *Orchestrator) recoverProvisioning(ctx context.Context, ex *Execution) {
	containerName := "sb-" + ex.ID
	if o.manager.ContainerExists(containerName) {
		o.manager.ForceRemoveContainer(containerName)
	}
	if ex.SandboxID != "" {
		sb, _ := o.store.GetSandbox(ex.SandboxID)
		if sb != nil {
			if sb.ContainerID != "" && sb.ContainerID != containerName {
				o.manager.ForceRemoveContainer(sb.ContainerID)
			}
			o.store.DeleteSandbox(sb.ID)
		}
	}
	// transition ignores empty opts, so clear the in-memory ids here: the row
	// they pointed at is gone and writing them back violates the foreign key.
	ex.SandboxID = ""
	ex.SessionID = ""
	if err := o.transition(ex, StateQueued, "recovery: re-provision", nil); err != nil {
		log.Printf("recovery: exec %s requeue: %v", ex.ID, err)
	}
}

func (o *Orchestrator) recoverExecuting(ctx context.Context, ex *Execution) {
	// UI chat sessions are parked intentionally — the container is live and waiting
	// for the user's first message. Don't treat them as stuck jobs; just restore
	// the relay so the browser can reconnect and the user can continue chatting.
	if ex.TriggerSource == "invoke" {
		if ex.SandboxID != "" && ex.SessionID != "" {
			sb, _ := o.store.GetSandbox(ex.SandboxID)
			if sb != nil && o.manager.IsRunning(sb.ContainerID) {
				containerAddr := agentAddr(o.manager, sb.ContainerID)
				if o.chatRelay != nil {
					o.chatRelay.StartRelay(ex.ID, containerAddr, sb.Password, ex.SessionID)
				}
				log.Printf("recovery: exec %s is a parked UI chat, relay restored", ex.ID[:8])
				return
			}
		}
		// Container gone — fail this parked chat so the user can start fresh.
		log.Printf("recovery: exec %s parked UI chat container gone, failing", ex.ID[:8])
		o.handleExecutionError(ex, fmt.Errorf("chat session lost on restart"))
		return
	}

	// An answered or woken turn was in flight: its driver died with the
	// process. Redo the turn from the preserved session instead of requeuing
	// the execution, which would run the whole assignment again.
	if msg := o.store.ResumeMessage(ex.ID); msg != "" && ex.SessionPath != "" {
		o.recoverResumedTurn(ctx, ex, msg)
		return
	}

	if ex.SandboxID == "" || ex.SessionID == "" {
		log.Printf("recovery: exec %s missing sandbox/session, re-queuing", ex.ID)
		o.recoverProvisioning(ctx, ex)
		return
	}

	o.store.Checkpoint()

	sb, err := o.store.GetSandbox(ex.SandboxID)
	if err != nil {
		log.Printf("recovery: exec %s GetSandbox(%s) error: %v, re-queuing", ex.ID, ex.SandboxID, err)
		o.recoverProvisioning(ctx, ex)
		return
	}
	if sb == nil {
		log.Printf("recovery: exec %s sandbox %s not found in DB (returned nil), re-queuing", ex.ID, ex.SandboxID)
		o.recoverProvisioning(ctx, ex)
		return
	}
	if sb.ContainerID == "" {
		log.Printf("recovery: exec %s sandbox %s has empty container_id, re-queuing", ex.ID, ex.SandboxID)
		o.recoverProvisioning(ctx, ex)
		return
	}

	if !o.manager.IsRunning(sb.ContainerID) {
		log.Printf("recovery: exec %s container not running, re-queuing", ex.ID)
		o.recoverProvisioning(ctx, ex)
		return
	}

	oc := o.newAgent(sb.Password)
	containerName := "sb-" + ex.ID
	containerAddr := agentAddr(o.manager, containerName)

	resumeCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	if err := oc.WaitForReady(resumeCtx, containerAddr, 30*time.Second); err != nil {
		log.Printf("recovery: exec %s opencode not ready: %v", ex.ID, err)
		return
	}

	if o.chatRelay != nil {
		o.chatRelay.StartRelay(ex.ID, containerAddr, sb.Password, ex.SessionID)
	}

	if err := o.resumePolling(resumeCtx, ex, oc, containerAddr); err != nil {
		log.Printf("recovery: exec %s resume polling: %v", ex.ID, err)
	}
}

// recoverResumedTurn redoes a resumed turn that was cut off by a restart: the
// half-finished continuation container is cleared, the turn runs again from
// the session saved before it began, and finishAnswered completes it as it
// would have. A lead whose redo cannot start settles back to completed so
// later events can wake it; anything else is failed as a normal error.
func (o *Orchestrator) recoverResumedTurn(ctx context.Context, ex *Execution, msg string) {
	log.Printf("recovery: exec %s lost a resumed turn, redoing it", ex.ID[:8])
	if ex.SandboxID != "" {
		if sb, _ := o.store.GetSandbox(ex.SandboxID); sb != nil && sb.ContainerID != "" {
			o.manager.ForceRemoveContainer(sb.ContainerID)
		}
	}
	o.manager.ForceRemoveContainer("sc-" + ex.ID)

	role, _ := o.store.ExecutionRoleWorkstream(ex.ID)
	wait := &answerWait{done: make(chan struct{}), settleOnError: role == RoleLead}
	o.answerWaits.Store(ex.ID, wait)
	if _, err := o.resume(ctx, ex, msg, nil); err != nil {
		o.answerWaits.Delete(ex.ID)
		log.Printf("recovery: exec %s redo failed: %v", ex.ID[:8], err)
		if wait.settleOnError {
			o.transition(ex, StateCompleted, "recovery: redo failed: "+err.Error(), nil)
			if o.onResumeFailed != nil {
				o.onResumeFailed(ex.ID, err)
			}
		} else {
			o.handleExecutionError(ex, fmt.Errorf("recovery: redo resumed turn: %w", err))
		}
		return
	}
	go o.finishAnswered(ex.ID, wait)
}

// finishedAssistantTurn reports whether the session's last message is an
// assistant reply that has finished, and so the turn is over. An earlier
// finished reply does not count: after a resume the prompt is the last
// message until the agent answers it. A reply that ended in a model error
// comes back as that error.
func finishedAssistantTurn(msgs []SessionMessagesResponse) (SessionMessagesResponse, bool, error) {
	if len(msgs) == 0 {
		return SessionMessagesResponse{}, false, nil
	}
	last := msgs[len(msgs)-1]
	if last.Info.Role != "assistant" {
		return SessionMessagesResponse{}, false, nil
	}
	if err := last.Info.turnError(); err != nil {
		return SessionMessagesResponse{}, false, err
	}
	if last.Info.Time != nil && last.Info.Time.Completed == 0 {
		return SessionMessagesResponse{}, false, nil
	}
	return last, true, nil
}

func (o *Orchestrator) resumePolling(ctx context.Context, ex *Execution, oc AgentClient, addr string) error {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			o.handleExecutionError(ex, fmt.Errorf("recovery timeout: %w", ctx.Err()))
			return ctx.Err()
		case <-ticker.C:
			msgs, err := oc.GetMessages(ctx, addr, ex.SessionID)
			if err != nil {
				log.Printf("recovery: exec %s get messages: %v", ex.ID, err)
				errStr := err.Error()
				if strings.Contains(errStr, "404") || strings.Contains(errStr, "not found") || strings.Contains(errStr, "NotFound") ||
					strings.Contains(errStr, "no such host") || strings.Contains(errStr, "connection refused") || strings.Contains(errStr, "dial tcp") {
					o.handleExecutionError(ex, fmt.Errorf("recovery: session lost: %w", err))
					return err
				}
				continue
			}
			last, finished, turnErr := finishedAssistantTurn(msgs)
			if turnErr != nil {
				o.handleExecutionError(ex, fmt.Errorf("recovery: agent turn failed: %w", turnErr))
				return turnErr
			}
			if finished {
				output := map[string]interface{}{
					"message_id": last.Info.ID,
					"parts":      last.Parts,
				}
				raw, _ := json.Marshal(output)
				chatLog, _ := json.Marshal(normalizeChatLog(msgs))

				artifacts := o.collectArtifacts(ex.ID)

				o.transition(ex, StateCollecting, "recovery: agent finished", &Execution{
					Output:  raw,
					ChatLog: chatLog,
				})
				o.transition(ex, StateDelivering, "recovery: artifacts collected", &Execution{
					Artifacts: artifacts,
				})
				o.transition(ex, StateCompleted, "recovery: done", nil)
				o.cleanupContainer(ex)
				return nil
			}
		}
	}
}

func (o *Orchestrator) recoverCollecting(ctx context.Context, ex *Execution) {
	artifacts := o.collectArtifacts(ex.ID)
	o.transition(ex, StateDelivering, "recovery: collect artifacts", &Execution{
		Artifacts: artifacts,
	})
	o.recoverDelivering(ctx, ex)
}

func (o *Orchestrator) recoverDelivering(ctx context.Context, ex *Execution) {
	if err := o.deliverOutput(ctx, ex, ex.Output); err != nil {
		log.Printf("recovery: exec %s deliver failed: %v", ex.ID, err)
		if isRetryable(err) && ex.Attempt < ex.MaxAttempts {
			nextAttempt := ex.Attempt + 1
			backoff := o.backoffDuration(nextAttempt)
			nextRetry := o.now().Add(backoff)
			o.transition(ex, StateDeliveryRetrying, "recovery: "+err.Error(), &Execution{
				Attempt:     nextAttempt,
				NextRetryAt: &nextRetry,
				Error:       err.Error(),
			})
		} else {
			o.transition(ex, StateFailed, "recovery: "+err.Error(), &Execution{
				Error: err.Error(),
			})
		}
		o.cleanupContainer(ex)
		return
	}
	o.transition(ex, StateCompleted, "recovery: done", nil)
	o.cleanupContainer(ex)
}

func (o *Orchestrator) recoverTimedOut(_ context.Context, ex *Execution) {
	if ex.Attempt < ex.MaxAttempts {
		nextAttempt := ex.Attempt + 1
		backoff := o.backoffDuration(nextAttempt)
		nextRetry := o.now().Add(backoff)
		o.transition(ex, StateRetrying, "recovery: timeout retry", &Execution{
			Attempt:     nextAttempt,
			NextRetryAt: &nextRetry,
		})
	} else {
		o.transition(ex, StateDeadLetter, "recovery: timeout max attempts", &Execution{
			Error: ex.Error,
		})
	}
}

func (o *Orchestrator) recoverDeliveryRetrying(ctx context.Context, ex *Execution) {
	o.transition(ex, StateDelivering, "recovery: retry delivery", &Execution{
		NextRetryAt: nil,
	})
	if err := o.deliverOutput(ctx, ex, ex.Output); err != nil {
		log.Printf("recovery: exec %s delivery retry failed: %v", ex.ID, err)
		if isRetryable(err) && ex.Attempt < ex.MaxAttempts {
			nextAttempt := ex.Attempt + 1
			backoff := o.backoffDuration(nextAttempt)
			nextRetry := o.now().Add(backoff)
			o.transition(ex, StateDeliveryRetrying, "recovery: "+err.Error(), &Execution{
				Attempt:     nextAttempt,
				NextRetryAt: &nextRetry,
				Error:       err.Error(),
			})
		} else {
			o.transition(ex, StateFailed, "recovery: "+err.Error(), &Execution{
				Error: err.Error(),
			})
		}
		o.cleanupContainer(ex)
		return
	}
	o.transition(ex, StateCompleted, "recovery: done", nil)
	o.cleanupContainer(ex)
}
