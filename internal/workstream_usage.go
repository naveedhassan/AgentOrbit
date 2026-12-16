package internal

import (
	"fmt"
	"log"
	"net/http"
	"strings"
)

// UsageRow is token usage for one execution. USD is nil when no price applies.
type UsageRow struct {
	ExecutionID string `json:"execution_id"`
	Role        string `json:"role"`
	TaskID      string `json:"task_id,omitempty"`
	// Model is the model the execution ran (its override, else its template's).
	Model string `json:"model,omitempty"`
	// PriceAssumed is true when Model has no entry in the price table and the
	// default price_model's price was used instead.
	PriceAssumed     bool     `json:"price_assumed,omitempty"`
	PromptTokens     float64  `json:"prompt_tokens"`
	CompletionTokens float64  `json:"completion_tokens"`
	Requests         float64  `json:"requests"`
	Estimated        bool     `json:"estimated"`
	USD              *float64 `json:"usd"`
}

// UsageTotals sums rows.
type UsageTotals struct {
	PromptTokens     float64  `json:"prompt_tokens"`
	CompletionTokens float64  `json:"completion_tokens"`
	Requests         float64  `json:"requests"`
	USD              *float64 `json:"usd"`
}

// WorkstreamUsage is the roll-up returned by GET /api/workstreams/{id}/usage.
type WorkstreamUsage struct {
	Executions []UsageRow             `json:"executions"`
	Roles      map[string]UsageTotals `json:"roles"`
	Total      UsageTotals            `json:"total"`
	PriceModel string                 `json:"price_model"`
	Priced     bool                   `json:"priced"`
	BudgetUSD  float64                `json:"budget_usd"`
	OverBudget bool                   `json:"over_budget"`
}

func (p ModelPrice) cost(prompt, completion float64) float64 {
	return (prompt*p.In + completion*p.Out) / 1e6
}

// priceFor returns the price for the workstream's default price model.
func (st WorkstreamSettings) priceFor() (ModelPrice, bool) {
	p, ok := st.Prices[st.PriceModel]
	return p, ok && st.PriceModel != ""
}

// priceForModel prices one execution by the model it ran. A model missing from
// the table falls back to the default price_model, and assumed says so.
func (st WorkstreamSettings) priceForModel(model string) (p ModelPrice, ok, assumed bool) {
	if model != "" {
		if p, ok := st.Prices[model]; ok {
			return p, true, false
		}
	}
	p, ok = st.priceFor()
	return p, ok, ok && model != "" && model != st.PriceModel
}

func addUSD(dst **float64, v float64) {
	if *dst == nil {
		z := 0.0
		*dst = &z
	}
	**dst += v
}

// Usage joins metrics to the workstream's executions and prices each
// execution's tokens from the settings price table by the model it ran.
// templateModel gives a template's default model; it may be nil.
func (s *Store) Usage(wsID string, templateModel func(templateID string) string) (*WorkstreamUsage, error) {
	st, err := s.GetSettings(wsID)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT e.id, e.role, COALESCE(e.task_id, ''), e.template_id, m.metric_name, SUM(m.metric_value)
		FROM executions e JOIN metrics m ON m.execution_id = e.id
		WHERE e.workstream_id = ? AND m.metric_name IN
		  ('llm_tokens_prompt','llm_tokens_prompt_estimated','llm_tokens_completion','llm_tokens_completion_estimated','llm_requests')
		GROUP BY e.id, e.role, e.task_id, e.template_id, m.metric_name ORDER BY MIN(e.created_at), e.id`, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := &WorkstreamUsage{Executions: []UsageRow{}, Roles: map[string]UsageTotals{},
		PriceModel: st.PriceModel, BudgetUSD: st.BudgetUSD}
	_, out.Priced = st.priceFor()
	idx := map[string]int{}
	tmplOf := map[string]string{}
	for rows.Next() {
		var id, role, task, tmpl, name string
		var v float64
		if err := rows.Scan(&id, &role, &task, &tmpl, &name, &v); err != nil {
			return nil, err
		}
		i, ok := idx[id]
		if !ok {
			i = len(out.Executions)
			idx[id] = i
			tmplOf[id] = tmpl
			out.Executions = append(out.Executions, UsageRow{ExecutionID: id, Role: role, TaskID: task})
		}
		r := &out.Executions[i]
		switch name {
		case "llm_tokens_prompt", "llm_tokens_prompt_estimated":
			r.PromptTokens += v
		case "llm_tokens_completion", "llm_tokens_completion_estimated":
			r.CompletionTokens += v
		case "llm_requests":
			r.Requests += v
		}
		if strings.HasSuffix(name, "_estimated") {
			r.Estimated = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close() // the store has one connection: release it before the per-execution lookups below
	for i := range out.Executions {
		r := &out.Executions[i]
		r.Model = s.GetExecutionAgentConfig(r.ExecutionID).Model
		if r.Model == "" && templateModel != nil {
			r.Model = templateModel(tmplOf[r.ExecutionID])
		}
		rt := out.Roles[r.Role]
		rt.PromptTokens += r.PromptTokens
		rt.CompletionTokens += r.CompletionTokens
		rt.Requests += r.Requests
		out.Total.PromptTokens += r.PromptTokens
		out.Total.CompletionTokens += r.CompletionTokens
		out.Total.Requests += r.Requests
		if price, ok, assumed := st.priceForModel(r.Model); ok {
			out.Priced = true
			c := price.cost(r.PromptTokens, r.CompletionTokens)
			r.USD, r.PriceAssumed = &c, assumed
			addUSD(&rt.USD, c)
			addUSD(&out.Total.USD, c)
		}
		out.Roles[r.Role] = rt
	}
	out.OverBudget = st.BudgetUSD > 0 && out.Total.USD != nil && *out.Total.USD >= st.BudgetUSD
	return out, nil
}

// Usage is Store.Usage with template models resolved from the loaded templates.
func (w *WorkstreamManager) Usage(wsID string) (*WorkstreamUsage, error) {
	return w.store.Usage(wsID, func(id string) string {
		if w.templates != nil {
			if t := w.templates.Get(id); t != nil {
				return t.Model
			}
		}
		return ""
	})
}

// ErrBudgetExceeded blocks start_worker when spend has reached budget_usd.
var ErrBudgetExceeded = fmt.Errorf("workstream budget exceeded")

// checkBudget returns ErrBudgetExceeded (and logs an activity row) when the
// workstream's computed spend has reached its budget.
func (w *WorkstreamManager) checkBudget(wsID string) error {
	st, err := w.store.GetSettings(wsID)
	if err != nil || st.BudgetUSD <= 0 {
		return err
	}
	u, err := w.Usage(wsID)
	if err != nil {
		return err
	}
	if !u.OverBudget {
		return nil
	}
	msg := fmt.Sprintf("start_worker blocked: spend $%.4f reached budget $%.2f", *u.Total.USD, st.BudgetUSD)
	if _, ierr := w.store.InsertActivity(Activity{WorkstreamID: wsID, Role: RoleLead, Kind: ActivityStateChange,
		Name: "budget_exceeded", Summary: truncateActivity(msg), CreatedAt: w.clock.Now().UTC()}); ierr != nil {
		log.Printf("workstream %s: log budget block: %v", wsID, ierr)
	}
	w.publish(wsID, WorkstreamChange{Kind: "activity"})
	return fmt.Errorf("%w: %s", ErrBudgetExceeded, msg)
}

func (s *Server) handleWorkstreamUsage(w http.ResponseWriter, r *http.Request, id string) {
	ws, ok := s.loadWorkstream(w, r, id)
	if !ok {
		return
	}
	u, err := s.workstreams.Usage(ws.ID)
	if err != nil {
		log.Printf("usage %s: %v", ws.ID, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, u)
}
