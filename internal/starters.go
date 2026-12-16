package internal

import (
	"embed"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

//go:embed starters/*.json
var startersFS embed.FS

// Starter is a ready-made workstream setup offered by the creation wizard.
type Starter struct {
	ID          string         `json:"id"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	GoalPrompt  string         `json:"goal_prompt"`
	GoalHints   []string       `json:"goal_hints"`
	Templates   []string       `json:"templates"`  // template set (agent templates used)
	RoleGroup   string         `json:"role_group"` // label grouping the roles
	Settings    map[string]any `json:"settings"`   // defaults applied through the settings validator
}

// LoadStarters reads and validates the embedded starters, sorted by title.
func LoadStarters() ([]Starter, error) {
	entries, err := startersFS.ReadDir("starters")
	if err != nil {
		return nil, err
	}
	var out []Starter
	seen := map[string]bool{}
	for _, e := range entries {
		b, err := startersFS.ReadFile("starters/" + e.Name())
		if err != nil {
			return nil, err
		}
		var st Starter
		if err := json.Unmarshal(b, &st); err != nil {
			return nil, fmt.Errorf("starter %s: %w", e.Name(), err)
		}
		if err := st.validate(); err != nil {
			return nil, fmt.Errorf("starter %s: %w", e.Name(), err)
		}
		if seen[st.ID] {
			return nil, fmt.Errorf("starter %s: duplicate id %q", e.Name(), st.ID)
		}
		seen[st.ID] = true
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Title < out[j].Title })
	return out, nil
}

func (st Starter) validate() error {
	if strings.TrimSpace(st.ID) == "" || strings.TrimSpace(st.Title) == "" {
		return fmt.Errorf("id and title are required")
	}
	if strings.TrimSpace(st.GoalPrompt) == "" {
		return fmt.Errorf("goal_prompt is required")
	}
	if len(st.Templates) == 0 {
		return fmt.Errorf("templates must not be empty")
	}
	for _, t := range st.Templates {
		if strings.TrimSpace(t) == "" {
			return fmt.Errorf("template names must not be empty")
		}
	}
	if strings.TrimSpace(st.RoleGroup) == "" {
		return fmt.Errorf("role_group is required")
	}
	if _, err := settingsFromMap(st.Settings); err != nil {
		return err
	}
	return nil
}

// GetStarter returns the starter with the given id.
func GetStarter(id string) (*Starter, bool) {
	list, err := LoadStarters()
	if err != nil {
		return nil, false
	}
	for i := range list {
		if list[i].ID == id {
			return &list[i], true
		}
	}
	return nil, false
}
