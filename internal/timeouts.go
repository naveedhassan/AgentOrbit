package internal

import (
	"time"

	"agentorbit/internal/factory"
)

// Default timeouts by workstream role: the activity timeout fires when an
// agent has been silent that long, the ceiling is a wall-clock limit. Other
// executions keep the global ExecutionTimeout for both. A template can
// override either with activity_timeout / ceiling_timeout.
const (
	LeadActivityTimeout   = 15 * time.Minute
	LeadCeilingTimeout    = 1 * time.Hour
	WorkerActivityTimeout = 30 * time.Minute
	WorkerCeilingTimeout  = 4 * time.Hour
)

// timeoutsFor returns the activity timeout and the hard ceiling for a role and template.
func timeoutsFor(cfg *Config, tmpl *AgentTemplate, role string) (activity, ceiling time.Duration) {
	activity, ceiling = cfg.ExecutionTimeout, cfg.ExecutionTimeout
	switch role {
	case RoleLead:
		activity, ceiling = LeadActivityTimeout, LeadCeilingTimeout
	case RoleWorker:
		activity, ceiling = WorkerActivityTimeout, WorkerCeilingTimeout
	}
	if tmpl != nil {
		if d, err := time.ParseDuration(tmpl.ActivityTimeout); err == nil && d > 0 {
			activity = d
		}
		if d, err := time.ParseDuration(tmpl.CeilingTimeout); err == nil && d > 0 {
			ceiling = d
		}
	}
	return activity, ceiling
}

// IdleTimeoutFor is how long the template's container stays up after a turn
// ends: min(x-agentorbit.idleTimeoutMinutes, MAX_IDLE_TIMEOUT). Factory
// workers carry idleTimeoutMinutes (10 unless set); a template without it
// (the built-in and hand-written ones) keeps today's behaviour, 0: the
// container is removed when the turn ends.
func IdleTimeoutFor(cfg *Config, tmpl *AgentTemplate) time.Duration {
	if tmpl == nil || tmpl.IdleTimeoutMinutes == nil || *tmpl.IdleTimeoutMinutes <= 0 {
		return 0
	}
	idle := time.Duration(*tmpl.IdleTimeoutMinutes) * time.Minute
	limit := time.Duration(factory.MaxIdleTimeoutMinutes) * time.Minute
	if cfg != nil && cfg.MaxIdleTimeout != 0 {
		limit = cfg.MaxIdleTimeout
	}
	if limit <= 0 {
		return 0
	}
	if idle > limit {
		idle = limit
	}
	return idle
}
