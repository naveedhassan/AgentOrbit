package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"
)

// Idle keep-alive: when a turn ends, an execution's container stays up for
// its template's idle timeout (IdleTimeoutFor) instead of being removed. The
// sandbox row records the deadline in idle_until. A resume before then sends
// the message into the container's existing session; GC removes containers
// whose idle_until has passed, and the next resume restores the preserved
// session into a new sc- container as before. The session is preserved after
// every turn either way, so a kept container is only a shortcut.
//
// Pooled sandboxes are never kept: the pool owns them.

// idleFor returns how long ex's container is kept after a turn (0: remove it).
func (o *Orchestrator) idleFor(ex *Execution) time.Duration {
	if ex.PoolPS != nil {
		return 0
	}
	tmpl := o.templates.Get(ex.TemplateID)
	if tmpl == nil || tmpl.Strategy == "pool" {
		return 0
	}
	return IdleTimeoutFor(o.cfg, tmpl)
}

// releaseContainer ends a first turn's hold on ex's container (sb-, or the
// sandbox the execution points at): kept until idle_until when the template
// has an idle timeout, otherwise removed (cleanupContainer).
func (o *Orchestrator) releaseContainer(ex *Execution) {
	if idle := o.idleFor(ex); idle > 0 && ex.SandboxID != "" {
		if o.manager.IsRunning(o.containerNameFor(ex)) {
			err := o.store.SetSandboxIdleUntil(ex.SandboxID, o.now().Add(idle))
			if err == nil {
				return
			}
			log.Printf("exec %s: keep container idle: %v", shortID(ex.ID), err)
		}
	}
	o.cleanupContainer(ex)
}

// turnContainer is the container a resumed turn runs in.
type turnContainer struct {
	name      string // sb-<exec> or sc-<exec>
	addr      string
	ip        string
	password  string
	sandboxID string // "" when the container has no sandbox row yet (a pre-restore)
	sessionID string
	oc        AgentClient
	// kept: a container kept idle after an earlier turn. If it does not take
	// the prompt, the turn is redone in a fresh sc- container instead.
	kept bool
}

// sessionProber is the part of the OpenCode client that reports whether a
// session is mid-turn (OpenCodeClient.SessionBusy).
type sessionProber interface {
	SessionBusy(ctx context.Context, addr, sessionID string) (bool, error)
}

// keptReadyWait bounds how long a resume waits for a kept container's
// session to go idle; keptProbeTimeout bounds each status request.
var (
	keptReadyWait    = 20 * time.Second
	keptProbeTimeout = 5 * time.Second
)

// keptReady checks that a kept container's OpenCode answers and that the
// session is idle (a turn that just ended may still be finishing), so the
// prompt is not sent into a server that will not take it.
func (o *Orchestrator) keptReady(c turnContainer) error {
	p, ok := c.oc.(sessionProber)
	if !ok {
		return nil
	}
	deadline := o.clock.Now().Add(keptReadyWait)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), keptProbeTimeout)
		busy, err := p.SessionBusy(ctx, c.addr, c.sessionID)
		cancel()
		if err != nil {
			return fmt.Errorf("kept container does not answer: %w", err)
		}
		if !busy {
			return nil
		}
		if !o.clock.Now().Before(deadline) {
			return fmt.Errorf("session %s still busy after %s", c.sessionID, keptReadyWait)
		}
		<-o.clock.After(time.Second)
	}
}

// releaseTurnContainer ends a resumed turn's hold on its container: kept idle
// (and recorded on the execution, so the next resume finds it) when the
// template has an idle timeout, otherwise stopped.
func (o *Orchestrator) releaseTurnContainer(ex *Execution, c turnContainer) {
	if idle := o.idleFor(ex); idle > 0 && o.manager.IsRunning(c.name) {
		if err := o.keepTurnContainer(ex, &c, idle); err == nil {
			return
		} else {
			log.Printf("exec %s: keep container %s idle: %v", shortID(ex.ID), c.name, err)
		}
	}
	o.dropTurnContainer(ex, c)
}

func (o *Orchestrator) keepTurnContainer(ex *Execution, c *turnContainer, idle time.Duration) error {
	if c.sandboxID == "" {
		sb := &Sandbox{
			ID:          uuid.New().String()[:8],
			UserID:      ex.UserID,
			Subdomain:   "scx-" + ex.ID[:8],
			ContainerID: c.name,
			ContainerIP: c.ip,
			TemplateID:  ex.TemplateID,
			Password:    c.password,
			Status:      "running",
			LastActive:  o.now(),
			CreatedAt:   o.now(),
		}
		if err := o.store.CreateSandbox(sb); err != nil {
			return fmt.Errorf("save sandbox: %w", err)
		}
		c.sandboxID = sb.ID
	}
	if err := o.store.SetSandboxIdleUntil(c.sandboxID, o.now().Add(idle)); err != nil {
		return err
	}
	if err := o.store.SetExecutionSandbox(ex.ID, c.sandboxID, c.sessionID); err != nil {
		o.store.SetSandboxIdleUntil(c.sandboxID, time.Time{})
		return err
	}
	ex.SandboxID, ex.SessionID = c.sandboxID, c.sessionID
	return nil
}

// dropTurnContainer stops a resumed turn's container and removes its sandbox
// row (and the execution's link to it).
func (o *Orchestrator) dropTurnContainer(ex *Execution, c turnContainer) {
	o.manager.StopContainer(c.name)
	if c.sandboxID == "" {
		return
	}
	if ex.SandboxID == c.sandboxID {
		ex.SandboxID = ""
	}
	if err := o.store.DeleteSandbox(c.sandboxID); err != nil {
		log.Printf("exec %s: delete sandbox %s: %v", shortID(ex.ID), c.sandboxID, err)
	}
}

// idleContainer returns ex's container if it is kept idle and still running.
func (o *Orchestrator) idleContainer(ex *Execution) (*Sandbox, string, bool) {
	if ex.SandboxID == "" || ex.SessionID == "" {
		return nil, "", false
	}
	sb, err := o.store.GetSandbox(ex.SandboxID)
	if err != nil || sb == nil || sb.IdleUntil.IsZero() || !o.now().Before(sb.IdleUntil) {
		return nil, "", false
	}
	name := containerNameFrom(ex, sb)
	if !o.manager.IsRunning(name) {
		return nil, "", false
	}
	return sb, name, true
}

// continueInIdle sends the message into the existing session of ex's kept
// container. The container is in use again until the turn ends.
func (o *Orchestrator) continueInIdle(ex *Execution, message string, relayReady <-chan struct{}, sb *Sandbox, name string) (string, string, string, error) {
	if err := o.store.SetSandboxIdleUntil(sb.ID, time.Time{}); err != nil {
		return "", "", "", fmt.Errorf("claim idle container: %w", err)
	}
	c := turnContainer{
		name: name, addr: agentAddr(o.manager, name), ip: sb.ContainerIP,
		password: sb.Password, sandboxID: sb.ID, sessionID: ex.SessionID,
		oc: o.newAgent(sb.Password), kept: true,
	}
	if err := o.keptReady(c); err != nil {
		// Not usable: drop it and resume from the preserved session instead.
		log.Printf("exec %s: kept container %s not usable (%v); restoring in a fresh container", shortID(ex.ID), name, err)
		o.dropTurnContainer(ex, c)
		return o.continueWithRestore(context.Background(), ex, message, relayReady)
	}
	log.Printf("exec %s: resuming in kept container %s", shortID(ex.ID), name)
	go o.runResumedTurn(ex, message, o.idlePrompt(ex, message), relayReady, c)
	return c.addr, c.password, c.sessionID, nil
}

// idlePrompt is the message for a kept container: its session already holds
// the conversation, so only the new message goes in.
func (o *Orchestrator) idlePrompt(ex *Execution, message string) string {
	if o.store.ExecutionWorkstreamID(ex.ID) != "" {
		return "New message for you:\n" + message +
			"\n\nContinue the assignment from where you stopped. Do not repeat steps you already completed."
	}
	return message
}

// runResumedTurn runs one resumed turn in c and records it: the reply joins
// the chat log, the session is preserved, and the container is released.
// Workstream agents run like a first turn (prompt_async and permission
// gates); other executions send one message.
func (o *Orchestrator) runResumedTurn(ex *Execution, message, prompt string, relayReady <-chan struct{}, c turnContainer) {
	handedOff := false // the turn moved to a fresh container, which reports its own end
	defer func() {
		if !handedOff {
			o.notifyResumeDone(ex.ID)
		}
	}()
	if relayReady != nil {
		<-relayReady
	}
	bgCtx := context.Background()
	var resp json.RawMessage
	var err error
	if o.store.ExecutionWorkstreamID(ex.ID) != "" {
		resp, err = o.runAgentWithGates(bgCtx, c.oc, c.addr, c.sessionID, prompt, ex)
		var gateErr *GateError
		if errors.As(err, &gateErr) {
			if ex.State == StateExecuting {
				// Park in awaiting_approval with the container left up.
				// Approving the gate replies to this container and
				// continues the turn; record where it lives.
				if c.sandboxID != "" {
					ex.SandboxID = c.sandboxID
				}
				ex.SessionID = c.sessionID
				o.handlePermissionGate(ex, gateErr.Gate)
				return
			}
			// A woken lead stays completed, so there is no state to park
			// in. Refuse the request so the agent does not hang.
			if rerr := c.oc.RespondPermission(bgCtx, c.addr, c.sessionID, gateErr.Gate.ID, "reject"); rerr != nil {
				log.Printf("continue %s: reject gate: %v", shortID(ex.ID), rerr)
			}
			err = fmt.Errorf("permission gate (%s) on a resumed %s turn is not supported", gateErr.Gate.ToolType, ex.State)
		}
	} else {
		resp, err = c.oc.SendMessage(bgCtx, c.addr, c.sessionID, prompt)
	}
	if err != nil && c.kept && ex.SessionPath != "" {
		// The kept container did not take the prompt (seen: prompt_async
		// never answering). Redo the turn from the preserved session in a
		// fresh sc- container rather than fail it.
		log.Printf("continue %s: kept container %s failed (%v); restoring in a fresh container", shortID(ex.ID), c.name, err)
		o.dropTurnContainer(ex, c)
		addr, pw, sid, rerr := o.continueWithRestore(bgCtx, ex, message, nil)
		if rerr == nil {
			handedOff = true
			if o.chatRelay != nil && o.store.ExecutionWorkstreamID(ex.ID) != "" {
				o.chatRelay.StopRelay(ex.ID)
				o.chatRelay.StartRelay(ex.ID, addr, pw, sid)
			}
			return
		}
		err = fmt.Errorf("%v; restore fallback: %w", err, rerr)
		c.sandboxID = "" // already dropped
	}
	if err != nil {
		log.Printf("continue %s: send message: %v", shortID(ex.ID), err)
		o.noteResumeErr(ex.ID, err)
		o.dropTurnContainer(ex, c)
		if o.chatRelay != nil {
			o.chatRelay.SendToBrowser(ex.ID, ChatClientEvent{
				Type:    "execution_error",
				Payload: map[string]interface{}{"error": err.Error()},
			})
		}
		return
	}
	_, newChatLog := o.collectOutput(bgCtx, c.oc, c.addr, c.sessionID, resp, nil)
	if len(newChatLog) > 0 {
		var existing []ChatMessage
		if len(ex.ChatLog) > 0 {
			json.Unmarshal(ex.ChatLog, &existing)
		}
		var fresh []ChatMessage
		if err := json.Unmarshal(newChatLog, &fresh); err == nil {
			for i, m := range fresh {
				if i == 0 && m.Role == "user" {
					fresh[i].Content = message
				}
			}
			existing = append(existing, fresh...)
			if b, err := json.Marshal(existing); err == nil {
				ex.ChatLog = b
			}
		}
	}
	// Clear stale Conversation so buildChatResponse uses the updated ChatLog.
	ex.Conversation = nil
	if err := o.persistConversation(ex); err != nil {
		log.Printf("continue %s: persist conversation: %v", shortID(ex.ID), err)
	}
	// Tell the browser to re-render the conversation from DB so the user's
	// question and the response show correctly (local appendUserMessage can be lost).
	if o.chatRelay != nil {
		o.chatRelay.SendToBrowser(ex.ID, ChatClientEvent{
			Type:    "conversation_updated",
			Payload: map[string]interface{}{},
		})
	}
	if err := o.manager.PreserveSession(bgCtx, ex, c.name, o.cfg.DataRoot); err != nil {
		log.Printf("continue %s: re-preserve session: %v", shortID(ex.ID), err)
	} else if ex.SessionPath != "" {
		if err := o.store.UpdateSessionPath(ex.ID, ex.SessionPath); err != nil {
			log.Printf("continue %s: update session path: %v", shortID(ex.ID), err)
		}
	}
	o.releaseTurnContainer(ex, c)
}

// releaseIdle removes execID's kept container, if any (a deleted workstream
// must not leave containers holding its working trees).
func (o *Orchestrator) releaseIdle(execID string) {
	ex, err := o.store.GetExecution(execID)
	if err != nil || ex == nil || ex.SandboxID == "" {
		return
	}
	sb, err := o.store.GetSandbox(ex.SandboxID)
	if err != nil || sb == nil || sb.IdleUntil.IsZero() {
		return
	}
	o.manager.StopContainer(containerNameFrom(ex, sb))
	o.store.DeleteSandbox(sb.ID)
}
