package internal

import (
	"bytes"
	"encoding/json"
	"os"
	"path"
	"regexp"
	"strings"
	"testing"
)

// opencode (1.19.x) evaluates permission rules with findLast: the last
// matching rule wins, and a tool whose last rule is "*": "deny" is disabled
// outright. A trailing "*": "deny" after the allows therefore denied
// /home/agent/** once the agent's cwd became /workspace, and switched off
// read, glob and grep entirely. The deny-all must come first.

type permRule struct{ pattern, action string }

// orderedRules decodes {"pattern": "action", ...} keeping key order.
func orderedRules(t *testing.T, raw json.RawMessage) []permRule {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	if _, err := dec.Token(); err != nil {
		t.Fatal(err)
	}
	var out []permRule
	for dec.More() {
		k, _ := dec.Token()
		v, _ := dec.Token()
		out = append(out, permRule{k.(string), v.(string)})
	}
	return out
}

// evalLast is opencode's evaluation: the last rule whose glob matches.
func evalLast(rules []permRule, target string) string {
	action := "ask"
	for _, r := range rules {
		re := "^" + strings.ReplaceAll(strings.ReplaceAll(regexp.QuoteMeta(r.pattern), `\*\*`, ".*"), `\*`, ".*") + "$"
		if regexp.MustCompile(re).MatchString(target) {
			action = r.action
		}
	}
	return action
}

func permissionBlock(t *testing.T, script string) map[string]json.RawMessage {
	t.Helper()
	i := strings.Index(script, `"permission": {`)
	if i < 0 {
		t.Fatal("no permission block")
	}
	body := script[i+len(`"permission": `):]
	depth, end := 0, 0
	for j, c := range body {
		if c == '{' {
			depth++
		} else if c == '}' {
			depth--
			if depth == 0 {
				end = j + 1
				break
			}
		}
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body[:end]), &m); err != nil {
		t.Fatalf("permission block: %v\n%s", err, body[:end])
	}
	return m
}

func TestOpenCodePermissionsAllowHomeAndWorkspaceUnderLastMatchWins(t *testing.T) {
	ep, err := os.ReadFile(path.Join("..", "images", "sandbox", "entrypoint.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{"setupEnvScript": setupEnvScript, "entrypoint.sh": string(ep)} {
		perms := permissionBlock(t, script)
		for _, tool := range []string{"read", "glob", "grep", "external_directory"} {
			rules := orderedRules(t, perms[tool])
			if len(rules) == 0 {
				t.Fatalf("%s: no %s rules", name, tool)
			}
			if last := rules[len(rules)-1]; last.pattern == "*" && last.action == "deny" {
				t.Errorf("%s: %s ends with \"*\": deny; opencode disables the tool", name, tool)
			}
			for target, want := range map[string]string{
				"/home/agent/shared/out/haiku.md": "allow",
				"/home/agent/output/report.md":    "allow",
				"/workspace/repo/main.go":         "allow",
				"/etc/passwd":                     "deny",
			} {
				if got := evalLast(rules, target); got != want {
					t.Errorf("%s: %s %s = %s, want %s", name, tool, target, got, want)
				}
			}
		}
	}
}
