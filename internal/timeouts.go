package internal

import "time"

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
