package factory

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// doc is one parsed YAML document (a whole YAML file or a frontmatter block).
type doc struct {
	path   string
	root   *yaml.Node // the top-level mapping node (nil when the document is empty)
	value  any        // JSON-compatible value of root
	offset int        // lines before the YAML text inside the file (1 for frontmatter)
	body   string     // Markdown body for frontmatter files
}

// line returns the file line of n.
func (d *doc) line(n *yaml.Node) int {
	if n == nil || n.Line == 0 {
		return 0
	}
	return n.Line + d.offset
}

// lineAt returns the file line of the value at the JSON-pointer-like token
// path. For a mapping key it returns the key's line; for a missing tail it
// returns the deepest existing node's line.
func (d *doc) lineAt(tokens ...string) int {
	if d.root == nil {
		return d.offset + 1
	}
	n := d.root
	line := d.line(n)
	for _, tok := range tokens {
		n = resolveAlias(n)
		switch n.Kind {
		case yaml.MappingNode:
			var next *yaml.Node
			for i := 0; i+1 < len(n.Content); i += 2 {
				if n.Content[i].Value == tok {
					line = d.line(n.Content[i])
					next = n.Content[i+1]
					break
				}
			}
			if next == nil {
				return line
			}
			n = next
		case yaml.SequenceNode:
			i, err := strconv.Atoi(tok)
			if err != nil || i < 0 || i >= len(n.Content) {
				return line
			}
			n = n.Content[i]
			line = d.line(n)
		default:
			return line
		}
	}
	return line
}

// findKey returns the token path of the first mapping key named name
// (depth-first, document order), or nil.
func (d *doc) findKey(name string) []string {
	var walk func(n *yaml.Node, path []string) []string
	walk = func(n *yaml.Node, path []string) []string {
		n = resolveAlias(n)
		if n == nil {
			return nil
		}
		switch n.Kind {
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				p := append(append([]string{}, path...), n.Content[i].Value)
				if n.Content[i].Value == name {
					return p
				}
				if r := walk(n.Content[i+1], p); r != nil {
					return r
				}
			}
		case yaml.SequenceNode:
			for i, c := range n.Content {
				if r := walk(c, append(append([]string{}, path...), strconv.Itoa(i))); r != nil {
					return r
				}
			}
		}
		return nil
	}
	return walk(d.root, nil)
}

// nodeAt returns the value node at the token path, or nil.
func (d *doc) nodeAt(tokens ...string) *yaml.Node {
	n := d.root
	for _, tok := range tokens {
		if n == nil {
			return nil
		}
		n = resolveAlias(n)
		switch n.Kind {
		case yaml.MappingNode:
			var next *yaml.Node
			for i := 0; i+1 < len(n.Content); i += 2 {
				if n.Content[i].Value == tok {
					next = n.Content[i+1]
					break
				}
			}
			n = next
		case yaml.SequenceNode:
			i, err := strconv.Atoi(tok)
			if err != nil || i < 0 || i >= len(n.Content) {
				return nil
			}
			n = n.Content[i]
		default:
			return nil
		}
	}
	if n != nil {
		n = resolveAlias(n)
	}
	return n
}

func resolveAlias(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

// parserErrors are yaml.v3 parser messages whose line is 0-based.
var parserErrors = map[string]bool{
	"did not find expected <document start>": true,
	"did not find expected node content":     true,
	"did not find expected key":              true,
	"did not find expected '-' indicator":    true,
	"did not find expected ',' or ']'":       true,
	"did not find expected ',' or '}'":       true,
}

var yamlLineRe = regexp.MustCompile(`^yaml: line (\d+): (.*)$`)

// parseYAML parses src as a single YAML mapping document. offset is added to
// every line number (the number of file lines before src).
func parseYAML(path string, src []byte, offset int) (*doc, []Problem) {
	d := &doc{path: path, offset: offset}
	var top yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(src))
	if err := dec.Decode(&top); err != nil {
		if err.Error() == "EOF" { // empty document → empty mapping
			d.value = map[string]any{}
			return d, nil
		}
		return nil, []Problem{yamlErrorProblem(path, err, offset)}
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err == nil {
		return nil, []Problem{{Path: path, Line: extra.Line + offset, Message: "file must contain a single YAML document"}}
	}
	root := &top
	if root.Kind == yaml.DocumentNode {
		if len(root.Content) == 0 {
			d.value = map[string]any{}
			return d, nil
		}
		root = root.Content[0]
	}
	if r := resolveAlias(root); r.Kind == yaml.ScalarNode && r.ShortTag() == "!!null" {
		d.value = map[string]any{}
		return d, nil
	}
	d.root = root
	var probs []Problem
	v := d.toValue(root, &probs, 0)
	if len(probs) > 0 {
		return nil, probs
	}
	if _, ok := v.(map[string]any); !ok {
		return nil, []Problem{{Path: path, Line: d.line(root), Message: "document must be a YAML mapping"}}
	}
	d.value = v
	return d, nil
}

func yamlErrorProblem(path string, err error, offset int) Problem {
	msg := err.Error()
	if te, ok := err.(*yaml.TypeError); ok && len(te.Errors) > 0 {
		msg = te.Errors[0]
	}
	if m := yamlLineRe.FindStringSubmatch(msg); m != nil {
		n, _ := strconv.Atoi(m[1])
		// yaml.v3 reports parser (not scanner) errors at the 0-based line of
		// the enclosing structure; make those 1-based.
		if parserErrors[m[2]] {
			n++
		}
		return Problem{Path: path, Line: n + offset, Message: "invalid YAML: " + m[2]}
	}
	return Problem{Path: path, Message: "invalid YAML: " + strings.TrimPrefix(msg, "yaml: ")}
}

// toValue converts a YAML node into a JSON-compatible value (map[string]any,
// []any, string, bool, json.Number, nil), rejecting duplicate and non-string
// mapping keys.
func (d *doc) toValue(n *yaml.Node, probs *[]Problem, depth int) any {
	if depth > 100 {
		*probs = append(*probs, Problem{Path: d.path, Line: d.line(n), Message: "YAML nesting too deep"})
		return nil
	}
	n = resolveAlias(n)
	switch n.Kind {
	case yaml.MappingNode:
		m := make(map[string]any, len(n.Content)/2)
		seen := map[string]int{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := resolveAlias(n.Content[i])
			if k.Kind == yaml.ScalarNode && k.ShortTag() == "!!merge" {
				*probs = append(*probs, Problem{Path: d.path, Line: d.line(k), Message: "YAML merge keys (<<) are not supported"})
				continue
			}
			if k.Kind != yaml.ScalarNode {
				*probs = append(*probs, Problem{Path: d.path, Line: d.line(k), Message: "mapping keys must be plain strings"})
				continue
			}
			if first, dup := seen[k.Value]; dup {
				*probs = append(*probs, Problem{Path: d.path, Line: d.line(k),
					Message: fmt.Sprintf("duplicate key %q (first defined on line %d)", k.Value, first)})
				continue
			}
			seen[k.Value] = d.line(k)
			m[k.Value] = d.toValue(n.Content[i+1], probs, depth+1)
		}
		return m
	case yaml.SequenceNode:
		out := make([]any, 0, len(n.Content))
		for _, c := range n.Content {
			out = append(out, d.toValue(c, probs, depth+1))
		}
		return out
	case yaml.ScalarNode:
		switch n.ShortTag() {
		case "!!null":
			return nil
		case "!!bool":
			var b bool
			if err := n.Decode(&b); err == nil {
				return b
			}
			return n.Value
		case "!!int":
			var i int64
			if err := n.Decode(&i); err == nil {
				return json.Number(strconv.FormatInt(i, 10))
			}
			return json.Number(n.Value)
		case "!!float":
			var f float64
			if err := n.Decode(&f); err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
				*probs = append(*probs, Problem{Path: d.path, Line: d.line(n), Message: fmt.Sprintf("unsupported number %q", n.Value)})
				return nil
			}
			return json.Number(strconv.FormatFloat(f, 'g', -1, 64))
		default: // !!str, !!timestamp, !!binary and custom tags keep their text
			return n.Value
		}
	}
	*probs = append(*probs, Problem{Path: d.path, Line: d.line(n), Message: "unsupported YAML node"})
	return nil
}

// splitFrontmatter splits a Markdown file into its YAML frontmatter and body.
// The file must start with a "---" line and contain a closing "---" line.
func splitFrontmatter(src string) (front, body string, ok bool) {
	if !strings.HasPrefix(src, "---\n") && src != "---" {
		return "", "", false
	}
	rest := strings.TrimPrefix(src, "---\n")
	if strings.HasPrefix(rest, "---\n") || rest == "---" {
		return "", strings.TrimPrefix(strings.TrimPrefix(rest, "---"), "\n"), true
	}
	idx := strings.Index(rest, "\n---\n")
	if idx < 0 {
		if strings.HasSuffix(rest, "\n---") {
			return rest[:len(rest)-len("\n---")+1], "", true
		}
		return "", "", false
	}
	return rest[:idx+1], rest[idx+len("\n---\n"):], true
}

// normalizeNewlines converts CRLF and CR line endings to LF.
func normalizeNewlines(b []byte) []byte {
	b = bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
	return bytes.ReplaceAll(b, []byte("\r"), []byte("\n"))
}
