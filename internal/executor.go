package internal

import (
	"context"
	"log"
	"sync"
	"time"
)

type Executor struct {
	orchestrator *Orchestrator
	store        *Store
	cfg          *Config
	templates    *TemplateRegistry
	cancel       context.CancelFunc
	lastGC       time.Time
	// lastIdleSweep is when kept idle containers past their idle_until were
	// last removed; that sweep runs every idleSweepInterval, much more often
	// than the GCInterval sweep of stale last_active sandboxes.
	lastIdleSweep time.Time
	hosts         *HostScheduler // nil: every sandbox runs on the local daemon

	// wipInFlight holds timed-out workers whose WIP push is running in the
	// background; later ticks skip them. wipWG lets tests wait for pushes.
	wipInFlight sync.Map // execID -> struct{}
	wipWG       sync.WaitGroup
}

// SetHostScheduler turns on host placement: a queued execution starts only once
// a host with free capacity (and matching labels) is chosen for it.
func (e *Executor) SetHostScheduler(h *HostScheduler) { e.hosts = h }

// placeOnHost reports whether a queued execution has a host and may start.
// Pooled templates stay on the local daemon, where their pool lives.
func (e *Executor) placeOnHost(ex *Execution) bool {
	if e.hosts == nil {
		return true
	}
	localOnly := false
	if t := e.templates.Get(ex.TemplateID); t != nil && t.PoolSize > 0 {
		localOnly = true
	}
	_, ok, err := e.hosts.EnsureFor(ex.ID, e.store.ExecutionHostLabels(ex.ID), localOnly, e.store.ExecutionWorkstreamID(ex.ID) != "")
	if err != nil {
		log.Printf("exec %s: host placement: %v", ex.ID[:8], err)
		return false
	}
	return ok
}

func NewExecutor(o *Orchestrator, store *Store, cfg *Config, templates *TemplateRegistry) *Executor {
	return &Executor{
		orchestrator: o,
		store:        store,
		cfg:          cfg,
		templates:    templates,
	}
}

func (e *Executor) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	e.lastGC = e.orchestrator.now()
	go e.tickLoop(ctx)
	log.Println("executor started")
}

func (e *Executor) Stop() {
	if e.cancel != nil {
		e.cancel()
	}
}

func (e *Executor) tickLoop(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.tick(ctx)
		}
	}
}

func (e *Executor) tick(ctx context.Context) {
	e.processQueued(ctx)
	e.processRetrying(ctx)
	e.processDeliveryRetrying(ctx)
	e.processStaleDelivering(ctx)
	e.processTimedOut(ctx)
	e.processAwaitingApprovalExpiry(ctx)
	e.processGC(ctx)
	e.processIdleExpiry(ctx)
	e.processArtifactGC(ctx)
}

// idleSweepInterval is how often kept idle containers past their idle_until
// are removed: a kept container holds a host slot, so it should not outstay
// its timeout by up to a whole GCInterval.
const idleSweepInterval = 10 * time.Second

func (e *Executor) processArtifactGC(ctx context.Context) {
	_ = ctx
	processArtifactGC(e.store, e.cfg, e.templates, e.orchestrator.manager.RemoveWorkspace)
}

func (e *Executor) processQueued(ctx context.Context) {
	execs, err := e.store.GetByState(StateQueued, "")
	if err != nil {
		log.Printf("list queued: %v", err)
		return
	}
	started := map[string][]string{} // workers started this tick, per workstream
	for _, ex := range execs {
		// A workstream worker waits in queued while its workstream already
		// has its cap of workers running.
		wsID, active, workerCap, isWorker := e.store.WorkerSlots(ex.ID, started)
		if isWorker && active >= workerCap {
			continue
		}
		if !e.placeOnHost(ex) {
			continue // waits in the queue until a host frees up
		}
		select {
		case e.orchestrator.provisionSem <- struct{}{}:
			if isWorker {
				started[wsID] = append(started[wsID], ex.ID)
			}
			go e.orchestrator.provisionAndExecute(ctx, ex)
		default:
			return
		}
	}
}

func (e *Executor) processRetrying(ctx context.Context) {
	now := e.orchestrator.now()
	execs, err := e.store.GetByState(StateRetrying, "next_retry_at <= ? AND next_retry_at != ''", now.Format(timeFormat))
	if err != nil {
		log.Printf("list retrying: %v", err)
		return
	}
	for _, ex := range execs {
		e.orchestrator.transition(ex, StateQueued, "backoff elapsed", &Execution{
			NextRetryAt: nil,
		})
	}
}

func (e *Executor) processDeliveryRetrying(ctx context.Context) {
	now := e.orchestrator.now()
	execs, err := e.store.GetByState(StateDeliveryRetrying, "next_retry_at <= ? AND next_retry_at != ''", now.Format(timeFormat))
	if err != nil {
		log.Printf("list delivery_retrying: %v", err)
		return
	}
	for _, ex := range execs {
		if err := e.orchestrator.transition(ex, StateDelivering, "delivery retry", &Execution{
			NextRetryAt: nil,
		}); err != nil {
			continue
		}

		output := ex.Output
		if err := e.orchestrator.deliverOutput(ctx, ex, output); err != nil {
			log.Printf("exec %s: delivery retry failed: %v", ex.ID[:8], err)
			if isRetryable(err) && ex.Attempt < ex.MaxAttempts {
				nextAttempt := ex.Attempt + 1
				backoff := e.orchestrator.backoffDuration(nextAttempt)
				nextRetry := now.Add(backoff)
				e.orchestrator.transition(ex, StateDeliveryRetrying, "delivery retry: "+err.Error(), &Execution{
					Attempt:     nextAttempt,
					NextRetryAt: &nextRetry,
					Error:       err.Error(),
				})
			} else if !isRetryable(err) {
				e.orchestrator.transition(ex, StateFailed, "delivery non-retryable: "+err.Error(), &Execution{
					Error: err.Error(),
				})
			} else {
				e.orchestrator.transition(ex, StateDeadLetter, "delivery max attempts: "+err.Error(), &Execution{
					Error: err.Error(),
				})
			}
			continue
		}

		e.orchestrator.transition(ex, StateCompleted, "delivery retry success", nil)
	}
}

func (e *Executor) processStaleDelivering(ctx context.Context) {
	cutoff := e.orchestrator.now().Add(-5 * time.Minute)
	execs, err := e.store.GetByState(StateDelivering, "updated_at <= ?", cutoff.Format(timeFormat))
	if err != nil {
		log.Printf("list stale delivering: %v", err)
		return
	}
	for _, ex := range execs {
		if err := e.orchestrator.deliverOutput(ctx, ex, ex.Output); err != nil {
			log.Printf("exec %s: stale delivery failed: %v", ex.ID[:8], err)
			if isRetryable(err) && ex.Attempt < ex.MaxAttempts {
				nextAttempt := ex.Attempt + 1
				backoff := e.orchestrator.backoffDuration(nextAttempt)
				nextRetry := e.orchestrator.now().Add(backoff)
				e.orchestrator.transition(ex, StateDeliveryRetrying, "stale delivery: "+err.Error(), &Execution{
					Attempt:     nextAttempt,
					NextRetryAt: &nextRetry,
					Error:       err.Error(),
				})
			} else {
				e.orchestrator.transition(ex, StateFailed, "stale delivery failed: "+err.Error(), &Execution{
					Error: err.Error(),
				})
			}
			continue
		}
		e.orchestrator.transition(ex, StateCompleted, "stale delivery success", nil)
	}
}

func (e *Executor) processGC(ctx context.Context) {
	if e.orchestrator.now().Sub(e.lastGC) < e.cfg.GCInterval {
		return
	}
	e.lastGC = e.orchestrator.now()

	idle, err := e.store.ListIdleSandboxes(e.cfg.IdleTimeout)
	if err != nil {
		log.Printf("gc: list idle: %v", err)
		return
	}
	for _, sb := range idle {
		log.Printf("gc: stopping idle sandbox %s (subdomain=%s)", sb.ID, sb.Subdomain)
		e.orchestrator.manager.StopContainer(sb.ContainerID)
		e.store.UpdateSandboxStatus(sb.ID, "stopped")
	}
	if len(idle) > 0 {
		log.Printf("gc: stopped %d idle sandboxes", len(idle))
	}
}

// processIdleExpiry removes containers kept after a turn whose idle timeout
// ran out; the next resume restores the preserved session into a new
// container. It runs every idleSweepInterval.
func (e *Executor) processIdleExpiry(ctx context.Context) {
	_ = ctx
	now := e.orchestrator.now()
	if !e.lastIdleSweep.IsZero() && now.Sub(e.lastIdleSweep) < idleSweepInterval {
		return
	}
	e.lastIdleSweep = now
	expired, err := e.store.ListExpiredIdleSandboxes(now)
	if err != nil {
		log.Printf("gc: list expired idle: %v", err)
		return
	}
	for _, sb := range expired {
		log.Printf("gc: removing kept container %s (idle until %s)", sb.ContainerID, sb.IdleUntil.Format(time.RFC3339))
		if sb.ContainerID != "" {
			if err := e.orchestrator.manager.StopContainer(sb.ContainerID); err != nil {
				log.Printf("gc: stop %s: %v", sb.ContainerID, err)
			}
		}
		e.store.DeleteSandbox(sb.ID)
	}
}

func (e *Executor) processAwaitingApprovalExpiry(ctx context.Context) {
	cutoff := e.orchestrator.now().Add(-24 * time.Hour)
	execs, err := e.store.GetByState(StateAwaitingApproval, "updated_at <= ?", cutoff.Format(timeFormat))
	if err != nil {
		log.Printf("list awaiting_approval: %v", err)
		return
	}
	for _, ex := range execs {
		log.Printf("exec %s: approval expired (updated_at <= %s), transitioning to dead_letter", ex.ID[:8], cutoff.Format(timeFormat))
		e.orchestrator.transition(ex, StateTimedOut, "approval timeout", &Execution{
			Error: "approval timed out after 24h",
		})
		e.orchestrator.transition(ex, StateDeadLetter, "approval timeout", &Execution{
			Error: "approval timed out after 24h",
		})
		e.orchestrator.cleanupContainer(ex)
	}
}

// processTimedOut times out executing runs on silence (activity timeout) or
// on wall-clock age (ceiling), with per-role defaults from timeoutsFor. Time
// spent in awaiting_approval is not counted: transition shifts started_at and
// resets last_activity_at when a run resumes.
func (e *Executor) processTimedOut(ctx context.Context) {
	execs, err := e.store.GetByState(StateExecuting, "")
	if err != nil {
		log.Printf("list executing: %v", err)
		return
	}
	now := e.orchestrator.now()
	for _, ex := range execs {
		if _, busy := e.wipInFlight.Load(ex.ID); busy {
			continue // its WIP push is still running; it times out when that ends
		}
		start := ex.UpdatedAt
		if ex.StartedAt != nil && !ex.StartedAt.IsZero() {
			start = *ex.StartedAt
		}
		role, last := e.store.ExecutionTimeoutInfo(ex.ID)
		if last.IsZero() || last.Before(start) {
			last = start
		}
		activity, ceiling := timeoutsFor(e.cfg, e.templates.Get(ex.TemplateID), role)

		var reason string
		switch {
		case now.Sub(start) >= ceiling:
			reason = "execution timed out after " + ceiling.String()
		case now.Sub(last) >= activity:
			reason = "execution timed out: no agent activity for " + activity.String()
		default:
			continue
		}
		// A workstream worker that already reported done did its work; only
		// its turn failed to end. Complete it: failing it would tell the lead
		// the work was lost and show it as failed.
		if role == RoleWorker {
			if wsID := e.store.ExecutionWorkstreamID(ex.ID); wsID != "" && e.store.HasEventFrom(wsID, EventDone, ex.ID) {
				if err := e.orchestrator.transition(ex, StateCompleted, "timeout after its done report", nil); err == nil {
					e.orchestrator.cleanupContainer(ex)
					continue
				}
			}
		}
		if role == RoleWorker && e.orchestrator.needsWIP(ex) {
			// Save the worker's uncommitted work while its execution still
			// counts as running (the git proxy refuses ended ones). The push
			// can take a while, so it runs off the tick; the timeout is
			// applied when it ends.
			e.wipInFlight.Store(ex.ID, struct{}{})
			e.wipWG.Add(1)
			go func(ex *Execution, reason string) {
				defer e.wipWG.Done()
				defer e.wipInFlight.Delete(ex.ID)
				e.orchestrator.pushWIP(ex, wipReasonFor(StateTimedOut))
				// The worker may have ended on its own meanwhile.
				cur, err := e.store.GetExecution(ex.ID)
				if err != nil || cur == nil || cur.State != StateExecuting {
					return
				}
				e.applyTimeout(cur, role, reason)
			}(ex, reason)
			continue
		}
		e.applyTimeout(ex, role, reason)
	}
}

// applyTimeout ends a timed-out execution: a workstream worker fails at once,
// anything else retries while it has attempts left.
func (e *Executor) applyTimeout(ex *Execution, role, reason string) {
	e.orchestrator.transition(ex, StateTimedOut, "execution timeout", &Execution{Error: reason})
	e.orchestrator.cleanupContainer(ex)

	// A workstream worker that timed out fails at once. Running it again
	// from scratch repeats the same wait, and the lead, told by the
	// failure event, can start a fresh worker with a better brief.
	if role == RoleWorker {
		e.orchestrator.transition(ex, StateDeadLetter, "timeout: worker not retried", &Execution{Error: reason})
	} else if ex.Attempt < ex.MaxAttempts {
		nextAttempt := ex.Attempt + 1
		backoff := e.orchestrator.backoffDuration(nextAttempt)
		nextRetry := e.orchestrator.now().Add(backoff)
		e.orchestrator.transition(ex, StateRetrying, "timeout: retrying", &Execution{
			Attempt:     nextAttempt,
			NextRetryAt: &nextRetry,
			Error:       reason,
		})
	} else {
		e.orchestrator.transition(ex, StateDeadLetter, "timeout: max attempts", &Execution{Error: reason})
	}
}
