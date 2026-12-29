package internal

import "agentorbit/internal/connectors"

// callerForSandbox says who a sandbox's MCP call runs for: the sandbox's
// owner (the workstream owner for workstream runs, "" for triggers and
// webhooks), limited to the servers its template declares plus the
// execution's approved per-agent MCP overrides. Built-in services are
// served before resolution and need no entry.
//
// Allowed is never nil here: a template with no servers may call none.
func callerForSandbox(tmpls *TemplateRegistry, store *Store, sb *Sandbox, execID string) connectors.Caller {
	allowed := []string{}
	if tmpls != nil {
		if t := tmpls.Get(sb.TemplateID); t != nil {
			allowed = append(allowed, t.Connectors...)
		}
	}
	if execID != "" && store != nil {
		allowed = append(allowed, store.GetExecutionAgentConfig(execID).MCP...)
	}
	return connectors.Caller{UserID: sb.UserID, Allowed: allowed}
}

// callerForWorkstream says who an orchestrator-side GitHub call for ws runs
// for: the workstream's owner, falling back to the shared connection. It has
// no allowed list: these calls are not limited by a sandbox's factory. A nil
// workstream (no such call today) gets the shared connection only.
func callerForWorkstream(ws *Workstream) connectors.Caller {
	if ws == nil {
		return connectors.Caller{}
	}
	return connectors.Caller{UserID: ws.UserID}
}
