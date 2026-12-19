package internal

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// AgentConfig is a per-agent override of what a template configures: the model
// and extra skill and MCP server names. Only names travel: never keys. The LLM
// proxy keeps holding the provider key, and MCP servers are reached through the
// orchestrator's credential-gated /mcp-proxy.
type AgentConfig struct {
	Model  string   `json:"model,omitempty"`
	Skills []string `json:"skills,omitempty"`
	MCP    []string `json:"mcp,omitempty"`
}

func (c AgentConfig) IsZero() bool { return c.Model == "" && len(c.Skills) == 0 && len(c.MCP) == 0 }

// AgentAllow is the workstream's allow-list of overrides (settings key
// agent_allow). The default, empty, allows no override at all.
type AgentAllow struct {
	Models []string `json:"models,omitempty"`
	Skills []string `json:"skills,omitempty"`
	MCP    []string `json:"mcp,omitempty"`
}

var (
	modelNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@+-]{0,127}$`)
	plainNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

func (a AgentAllow) validate() error {
	for _, m := range a.Models {
		if !modelNameRe.MatchString(m) {
			return fmt.Errorf("agent_allow.models: invalid model name %q", m)
		}
	}
	for _, s := range a.Skills {
		if !plainNameRe.MatchString(s) {
			return fmt.Errorf("agent_allow.skills: invalid skill name %q", s)
		}
	}
	for _, s := range a.MCP {
		if !plainNameRe.MatchString(s) {
			return fmt.Errorf("agent_allow.mcp: invalid mcp name %q", s)
		}
	}
	return nil
}

// checkAgentConfig rejects any override that is not on the allow-list.
func checkAgentConfig(allow AgentAllow, c AgentConfig) error {
	if c.Model != "" && !hasString(allow.Models, c.Model) {
		return fmt.Errorf("model %q is not on this workstream's allow-list (agent_allow.models)", c.Model)
	}
	for _, s := range c.Skills {
		if !hasString(allow.Skills, s) {
			return fmt.Errorf("skill %q is not on this workstream's allow-list (agent_allow.skills)", s)
		}
	}
	for _, s := range c.MCP {
		if !hasString(allow.MCP, s) {
			return fmt.Errorf("mcp server %q is not on this workstream's allow-list (agent_allow.mcp)", s)
		}
	}
	return nil
}

func dedupe(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// SetExecutionAgentConfig stores an execution's override.
func (s *Store) SetExecutionAgentConfig(execID string, c AgentConfig) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE executions SET agent_config = ? WHERE id = ?`, string(b), execID)
	return err
}

// GetExecutionAgentConfig returns an execution's override (zero when none).
func (s *Store) GetExecutionAgentConfig(execID string) AgentConfig {
	var raw sql.NullString
	var c AgentConfig
	if err := s.db.QueryRow(`SELECT agent_config FROM executions WHERE id = ?`, execID).Scan(&raw); err == nil && raw.String != "" {
		_ = json.Unmarshal([]byte(raw.String), &c)
	}
	return c
}

// agentOverrideEnv is the docker environment that carries an override into the
// sandbox. Names only; the sandbox's key stays the per-sandbox proxy token.
func agentOverrideEnv(c AgentConfig) []string {
	var env []string
	if c.Model != "" {
		env = append(env, "AGENT_MODEL_OVERRIDE="+c.Model)
	}
	if len(c.Skills) > 0 {
		env = append(env, "AGENT_SKILLS_OVERRIDE="+strings.Join(c.Skills, ","))
	}
	if len(c.MCP) > 0 {
		env = append(env, "AGENT_MCP_OVERRIDE="+strings.Join(c.MCP, ","))
	}
	return env
}

// AgentInfo is one row of the agents list.
type AgentInfo struct {
	ExecutionID string      `json:"execution_id"`
	Role        string      `json:"role"`
	TaskID      string      `json:"task_id,omitempty"`
	TaskTitle   string      `json:"task_title,omitempty"`
	Template    string      `json:"template"`
	State       string      `json:"state"`
	Error       string      `json:"error,omitempty"` // why a failed or dead-lettered agent stopped
	Model       string      `json:"model"`           // effective model: override, else the template's
	ModelSource string      `json:"model_source"`    // "override" or "template"
	Skills      []string    `json:"skills"`          // extra skills from the override
	MCP         []string    `json:"mcp"`             // extra MCP servers from the override
	Idle        bool        `json:"idle,omitempty"`  // completed worker that message_agent can resume
	Config      AgentConfig `json:"config"`
}

// ListAgents lists the workstream's executions (newest first) with their model
// and skills.
func (w *WorkstreamManager) ListAgents(wsID string) ([]AgentInfo, error) {
	rows, err := w.store.db.Query(`SELECT id, COALESCE(role,''), COALESCE(task_id,''), template_id, state,
		COALESCE(session_path,''), COALESCE(error,'') FROM executions WHERE workstream_id = ? ORDER BY created_at DESC, rowid DESC`, wsID)
	if err != nil {
		return nil, err
	}
	type row struct{ id, role, task, tmpl, state, sess, errText string }
	var rs []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.role, &r.task, &r.tmpl, &r.state, &r.sess, &r.errText); err != nil {
			rows.Close()
			return nil, err
		}
		rs = append(rs, r)
	}
	rows.Close()
	out := []AgentInfo{}
	for _, r := range rs {
		cfg := w.store.GetExecutionAgentConfig(r.id)
		a := AgentInfo{ExecutionID: r.id, Role: r.role, TaskID: r.task, Template: r.tmpl, State: r.state,
			Error:  agentError(r.state, r.errText),
			Skills: append([]string{}, cfg.Skills...), MCP: append([]string{}, cfg.MCP...), Config: cfg}
		if t, _ := w.store.GetTask(wsID, r.task); t != nil && r.task != "" {
			a.TaskTitle = t.Title
		}
		if cfg.Model != "" {
			a.Model, a.ModelSource = cfg.Model, "override"
		} else {
			a.ModelSource = "template"
			if w.templates != nil {
				if t := w.templates.Get(r.tmpl); t != nil {
					a.Model = t.Model
				}
			}
		}
		a.Idle = r.role == RoleWorker && r.state == string(StateCompleted) && r.sess != ""
		out = append(out, a)
	}
	return out, nil
}

// agentOverrideScript applies an AGENT_*_OVERRIDE environment to the merged
// OpenCode config, after the template merge so the template's own model no
// longer wins. images/sandbox/entrypoint.sh carries the same block. Values are
// passed to jq with --arg, never spliced into the program. No key is touched:
// the config's apiKey stays the per-sandbox LLM proxy token.
const agentOverrideScript = `
OC_CONFIG=/home/agent/.config/opencode/opencode.json
if [ -n "$AGENT_MODEL_OVERRIDE" ]; then
  jq --arg m "$AGENT_MODEL_OVERRIDE" '.model = $m' "$OC_CONFIG" > "$OC_CONFIG.oc-model" && mv "$OC_CONFIG.oc-model" "$OC_CONFIG"
fi
if [ -n "$AGENT_SKILLS_OVERRIDE" ]; then
  jq --arg s "$AGENT_SKILLS_OVERRIDE" '.skills.paths = ((.skills.paths // []) + ($s | split(",") | map(select(length > 0) | "/home/agent/.templates/" + .)))' "$OC_CONFIG" > "$OC_CONFIG.oc-skills" && mv "$OC_CONFIG.oc-skills" "$OC_CONFIG"
fi
if [ -n "$AGENT_MCP_OVERRIDE" ]; then
  jq --arg s "$AGENT_MCP_OVERRIDE" --arg base "${ORCHESTRATOR_BASE_URL:-http://orchestrator:8080}" '.mcp = ((.mcp // {}) + ($s | split(",") | map(select(length > 0)) | map({key: ., value: {type: "remote", url: ($base + "/mcp-proxy/" + . + "/sse")}}) | from_entries))' "$OC_CONFIG" > "$OC_CONFIG.oc-mcp" && mv "$OC_CONFIG.oc-mcp" "$OC_CONFIG"
fi
`

// agentError is the error shown for an agent: only once it has failed (a
// retrying execution's error is its previous attempt's).
func agentError(state, errText string) string {
	switch ExecutionState(state) {
	case StateFailed, StateDeadLetter:
		return errText
	}
	return ""
}
