package factory

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	jskind "github.com/santhosh-tekuri/jsonschema/v6/kind"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

// The OFS 0.2.0 JSON Schemas, vendored unmodified from
// github.com/warpdotdev/open-factory-spec@b1eb020 (MIT, see LICENSE there).
//
//go:embed schemas/0.2.0/*.json
var schemaFS embed.FS

const schemaBase = "https://agentorbit.invalid/ofs/0.2.0/"

// Schema kinds, named after their schema file.
const (
	kindFactory        = "factory"
	kindWorker         = "worker"
	kindRunner         = "runner"
	kindAutomation     = "automation"
	kindWebhook        = "webhook"
	kindScorer         = "scorer"
	kindBenchmarkSuite = "benchmark-suite"
	kindBenchmarkTask  = "benchmark-task"
)

var (
	schemasOnce sync.Once
	schemas     map[string]*jsonschema.Schema
	schemasErr  error
	printer     = message.NewPrinter(language.English)
)

func loadSchemas() (map[string]*jsonschema.Schema, error) {
	schemasOnce.Do(func() {
		c := jsonschema.NewCompiler()
		c.DefaultDraft(jsonschema.Draft2020)
		entries, err := schemaFS.ReadDir("schemas/0.2.0")
		if err != nil {
			schemasErr = err
			return
		}
		for _, e := range entries {
			b, err := schemaFS.ReadFile("schemas/0.2.0/" + e.Name())
			if err != nil {
				schemasErr = err
				return
			}
			v, err := jsonschema.UnmarshalJSON(bytes.NewReader(b))
			if err != nil {
				schemasErr = fmt.Errorf("schema %s: %w", e.Name(), err)
				return
			}
			if err := c.AddResource(schemaBase+e.Name(), v); err != nil {
				schemasErr = err
				return
			}
		}
		out := map[string]*jsonschema.Schema{}
		for _, k := range []string{kindFactory, kindWorker, kindRunner, kindAutomation, kindWebhook,
			kindScorer, kindBenchmarkSuite, kindBenchmarkTask} {
			s, err := c.Compile(schemaBase + k + ".schema.json")
			if err != nil {
				schemasErr = fmt.Errorf("compile %s schema: %w", k, err)
				return
			}
			out[k] = s
		}
		schemas = out
	})
	return schemas, schemasErr
}

// validateSchema checks d against the schema for kind and returns one problem
// per distinct leaf error, located at the offending YAML line.
func validateSchema(kind string, d *doc) []Problem {
	all, err := loadSchemas()
	if err != nil {
		return []Problem{{Path: d.path, Message: "internal error loading OFS schemas: " + err.Error()}}
	}
	err = all[kind].Validate(d.value)
	if err == nil {
		return nil
	}
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return []Problem{{Path: d.path, Message: err.Error()}}
	}
	type leaf struct {
		loc    []string // where the problem is (for the line)
		prefix []string // path shown before the message
		msg    string
	}
	var leaves []leaf
	var walk func(e *jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		loc := e.InstanceLocation
		switch k := e.ErrorKind.(type) {
		case *jskind.PropertyNames:
			// The key itself is wrong. jsonschema v6.0.3 does not copy the
			// instance location for propertyNames errors, so find the key.
			if found := d.findKey(k.Property); found != nil {
				loc = found
			}
			msg := fmt.Sprintf("invalid key %q", k.Property)
			if strings.Contains(e.SchemaURL, "blueprint") {
				msg = fmt.Sprintf("invalid stage name %q: must be non-empty, contain no /, and not be start, end or foreman", k.Property)
			}
			leaves = append(leaves, leaf{loc, nil, msg})
			return
		case *jskind.AdditionalProperties:
			for _, prop := range k.Properties {
				l := append(append([]string{}, loc...), prop)
				leaves = append(leaves, leaf{l, loc, fmt.Sprintf("unknown key %q (custom keys must start with x-)", prop)})
			}
			return
		case *jskind.Enum:
			// Show the value given and list allowed values without the null
			// that nullable enums (e.g. workerRole) include.
			var want []string
			for _, w := range k.Want {
				if w != nil {
					want = append(want, fmt.Sprintf("%q", w))
				}
			}
			leaves = append(leaves, leaf{loc, loc, fmt.Sprintf("%s is not allowed; use one of %s", jsonValue(k.Got), strings.Join(want, ", "))})
			return
		}
		if strings.HasSuffix(e.SchemaURL, "modelXorHarnessOptional") {
			leaves = append(leaves, leaf{loc, loc, "model and harness are mutually exclusive"})
			return
		}
		if strings.HasSuffix(e.SchemaURL, "modelXorHarnessRequired") {
			leaves = append(leaves, leaf{loc, loc, "declare exactly one of model or harness"})
			return
		}
		if len(e.Causes) == 0 {
			leaves = append(leaves, leaf{loc, loc, e.ErrorKind.LocalizedString(printer)})
			return
		}
		for _, c := range e.Causes {
			walk(c)
		}
	}
	walk(ve)
	seen := map[string]bool{}
	var probs []Problem
	for _, l := range leaves {
		msg := l.msg
		if len(l.prefix) > 0 {
			msg = strings.Join(l.prefix, ".") + ": " + msg
		}
		if seen[msg] {
			continue
		}
		seen[msg] = true
		probs = append(probs, Problem{Path: d.path, Line: d.lineAt(l.loc...), Message: msg})
	}
	sort.SliceStable(probs, func(i, j int) bool { return probs[i].Line < probs[j].Line })
	return probs
}

// jsonValue renders a schema instance value for an error message.
func jsonValue(v any) string {
	if s, ok := v.(string); ok {
		return fmt.Sprintf("%q", s)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}
