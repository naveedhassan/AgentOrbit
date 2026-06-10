package internal

import (
	"log"
	"net/http"
	"time"
)

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	templateID := r.URL.Query().Get("template_id")
	sinceStr := r.URL.Query().Get("since")

	q := `SELECT template_id, metric_name, COUNT(*) as count, AVG(metric_value) as avg_val,
	       SUM(metric_value) as total, MAX(metric_value) as max_val, MIN(metric_value) as min_val
	 FROM metrics WHERE 1=1`
	args := []any{}

	if templateID != "" {
		q += " AND template_id = ?"
		args = append(args, templateID)
	}
	if sinceStr != "" {
		since, err := time.Parse(time.RFC3339, sinceStr)
		if err == nil {
			q += " AND recorded_at >= ?"
			args = append(args, since.Format(time.RFC3339))
		}
	}

	q += " GROUP BY template_id, metric_name ORDER BY template_id, metric_name"

	rows, err := s.store.DB().Query(q, args...)
	if err != nil {
		log.Printf("metrics query: %v", err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	type metricRow struct {
		TemplateID string  `json:"template_id"`
		MetricName string  `json:"metric_name"`
		Count      int     `json:"count"`
		Avg        float64 `json:"avg"`
		Total      float64 `json:"total"`
		Max        float64 `json:"max"`
		Min        float64 `json:"min"`
	}

	var result []metricRow
	for rows.Next() {
		var r metricRow
		if err := rows.Scan(&r.TemplateID, &r.MetricName, &r.Count, &r.Avg, &r.Total, &r.Max, &r.Min); err != nil {
			log.Printf("metrics scan: %v", err)
			continue
		}
		result = append(result, r)
	}

	if result == nil {
		result = []metricRow{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"metrics": result,
	})
}
