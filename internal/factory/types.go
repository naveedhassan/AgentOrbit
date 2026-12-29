// Package factory parses and validates Open Factory Spec (OFS) 0.2.0 factory
// trees. A factory is always given as a map of slash-separated paths relative
// to the factory root to file contents, so the same parser serves the DB, zip
// import, seeding of built-ins and the validate-factory CLI.
package factory

import (
	"fmt"
	"time"

	"gopkg.in/yaml.v3"
)

// SchemaVersion is the only OFS version this package accepts.
const SchemaVersion = "0.2.0"

// ExtensionKey is AgentOrbit's namespaced OFS extension key.
const ExtensionKey = "x-agentorbit"

// Problem is one validation finding. Path is the factory-relative file path
// ("" for problems about the tree as a whole); Line is 1-based, 0 if unknown.
type Problem struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Message string `json:"message"`
}

func (p Problem) String() string {
	switch {
	case p.Path == "":
		return p.Message
	case p.Line > 0:
		return fmt.Sprintf("%s:%d: %s", p.Path, p.Line, p.Message)
	default:
		return fmt.Sprintf("%s: %s", p.Path, p.Message)
	}
}

// Factory is a parsed factory tree.
type Factory struct {
	SchemaVersion string
	Name          string
	Description   string
	CodeForges    []string
	Repositories  []Repository
	Secrets       []string
	MCPServers    map[string]MCPServer
	Hooks         []HookSource
	NetworkPolicy *NetworkPolicy
	Blueprint     *Blueprint

	// XAgentOrbit is factory.yaml's x-agentorbit block (zero value if absent).
	XAgentOrbit XAgentOrbit
	// Extensions holds every other top-level x-* key of factory.yaml, as
	// decoded YAML. They are kept for export but otherwise ignored.
	Extensions map[string]any

	Workers     map[string]*Worker     // keyed by directory name
	Runners     map[string]*Runner     // keyed by file name without .yaml
	Automations map[string]*Automation // keyed by directory name

	// Files is the input tree (CRLF normalised for text files).
	Files map[string][]byte
}

// Foreman returns the worker with workerRole: foreman, or nil.
func (f *Factory) Foreman() *Worker {
	for _, w := range f.Workers {
		if w.Role == RoleForeman {
			return w
		}
	}
	return nil
}

// Worker roles defined by OFS.
const (
	RoleForeman = "foreman"
	RoleCustom  = "custom"
)

// Repository is one factory.yaml repositories entry.
type Repository struct {
	Owner     string `yaml:"owner" json:"owner"`
	Name      string `yaml:"name" json:"name"`
	CodeForge string `yaml:"codeForge,omitempty" json:"codeForge,omitempty"`
	Deferred  bool   `yaml:"deferred,omitempty" json:"deferred,omitempty"`
}

// RepoRef is a requiredRepos entry.
type RepoRef struct {
	Owner     string `yaml:"owner" json:"owner"`
	Name      string `yaml:"name" json:"name"`
	CodeForge string `yaml:"codeForge,omitempty" json:"codeForge,omitempty"`
}

// MCPServer is one mcpServers entry (stdio command or remote url).
type MCPServer struct {
	Command string            `yaml:"command,omitempty" json:"command,omitempty"`
	Args    []string          `yaml:"args,omitempty" json:"args,omitempty"`
	Env     map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	URL     string            `yaml:"url,omitempty" json:"url,omitempty"`
	Headers map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
}

// HookSource is one hooks entry.
type HookSource struct {
	Format        string   `yaml:"format" json:"format"`
	Path          string   `yaml:"path" json:"path"`
	Repository    *RepoRef `yaml:"repository,omitempty" json:"repository,omitempty"`
	Strict        bool     `yaml:"strict,omitempty" json:"strict,omitempty"`
	OnAsk         string   `yaml:"onAsk,omitempty" json:"onAsk,omitempty"`
	AllowDeferred bool     `yaml:"allowDeferred,omitempty" json:"allowDeferred,omitempty"`
}

// NetworkPolicy is an OFS egress policy. A non-nil empty policy denies all
// non-platform egress.
type NetworkPolicy struct {
	AllowedHosts []string `yaml:"allowedHosts,omitempty" json:"allowedHosts,omitempty"`
	DeniedHosts  []string `yaml:"deniedHosts,omitempty" json:"deniedHosts,omitempty"`
}

// HarnessAuth selects where harness credentials come from.
type HarnessAuth struct {
	Source     string `yaml:"source" json:"source"`
	SecretName string `yaml:"secretName,omitempty" json:"secretName,omitempty"`
}

// Harness is the effective agent harness. `model: <id>` is represented as a
// Harness with an empty Type (the runtime's default harness).
type Harness struct {
	Type           string       `json:"type,omitempty"`
	Model          string       `json:"model,omitempty"`
	ReasoningLevel string       `json:"reasoningLevel,omitempty"`
	Auth           *HarnessAuth `json:"auth,omitempty"`
}

// Worker is one workers/<name>/worker.md.
type Worker struct {
	Name        string // directory name
	Path        string // workers/<name>/worker.md
	Role        string // effective role: foreman, custom, triage, …
	Description string
	// SpawnableBy is nil when omitted (foreman only), empty for "nobody".
	SpawnableBy []string
	// Prompt is the Markdown body after the frontmatter (the system prompt).
	Prompt string
	// XAgentOrbit is the worker's own x-agentorbit block (not merged).
	XAgentOrbit XAgentOrbit
	Extensions  map[string]any
	// Effective is the resolved configuration after OFS §4 inheritance.
	Effective Effective

	front map[string]any // decoded frontmatter, for inheritance
}

// Effective is a worker's (or automation's) configuration after inheritance
// from workerDefaults (and, for an automation, its worker).
type Effective struct {
	Harness       Harness
	Runner        string // "" when none applies
	Secrets       []string
	MCPServers    map[string]MCPServer
	Hooks         []HookSource // effective worker hooks followed by factory hooks
	NetworkPolicy *NetworkPolicy
	RequiredRepos []RepoRef
	// XAgentOrbit is factory x-agentorbit overlaid by the worker's.
	XAgentOrbit XAgentOrbit
}

// Model returns the effective model id.
func (e Effective) Model() string { return e.Harness.Model }

// Runner is one runners/<name>.yaml.
type Runner struct {
	Name          string
	Path          string
	Description   string         `yaml:"description"`
	SetupCommands []*string      `yaml:"setupCommands"`
	InstanceShape *InstanceShape `yaml:"instanceShape"`
	Capabilities  struct {
		ComputerUse bool `yaml:"computerUse"`
	} `yaml:"capabilities"`
	Platform struct {
		OS    string `yaml:"os"`
		Arch  string `yaml:"arch"`
		Linux *struct {
			DockerImage                  string `yaml:"dockerImage"`
			RegistryCredentialSecretName string `yaml:"registryCredentialSecretName"`
		} `yaml:"linux"`
		Mac *struct {
			Version string `yaml:"version"`
		} `yaml:"mac"`
	} `yaml:"platform"`
	// XAgentOrbit is the runner's x-agentorbit block (decoded separately).
	XAgentOrbit RunnerX `yaml:"-"`
}

// RunnerX is a runner's x-agentorbit block.
type RunnerX struct {
	// BootstrapCommands run as root before the git check and the clone, so
	// an image without git can install it (setupCommands run after the clone).
	BootstrapCommands []string `yaml:"bootstrapCommands"`
}

// InstanceShape is a runner's requested compute size.
type InstanceShape struct {
	VCPUs    int `yaml:"vcpus"`
	MemoryGb int `yaml:"memoryGb"`
}

// DockerImage returns platform.linux.dockerImage or "".
func (r *Runner) DockerImage() string {
	if r.Platform.Linux == nil {
		return ""
	}
	return r.Platform.Linux.DockerImage
}

// Automation is one automations/<name>/automation.md. Automations are stored,
// validated and exported but not run (see the structure outline).
type Automation struct {
	Name        string
	Path        string
	DisplayName string    `yaml:"displayName"`
	Enabled     *bool     `yaml:"enabled"`
	Worker      string    `yaml:"worker"`
	Stage       string    `yaml:"stage"`
	Triggers    []Trigger `yaml:"triggers"`
	Prompt      string    `yaml:"-"`
	Effective   Effective `yaml:"-"`

	front map[string]any
}

// Trigger is one automation trigger.
type Trigger struct {
	Provider string         `yaml:"provider"`
	Event    string         `yaml:"event"`
	Filter   map[string]any `yaml:"filter"`
	Schedule *struct {
		Name *string `yaml:"name"`
		Cron string  `yaml:"cron"`
	} `yaml:"schedule"`
}

// Blueprint is factory.yaml's blueprint (root scope).
type Blueprint struct {
	Extends string
	Worker  string
	Start   []Edge
	Stages  []*Stage // in declaration order
	Line    int
}

// Stage is one blueprint stage: a leaf (Prompt or PromptFile set) or a nested
// scope (Start and Stages set).
type Stage struct {
	Name        string
	DisplayName string
	Description string
	Worker      string
	Extends     string
	Inputs      string
	Outputs     string
	Prompt      string // inline prompt
	PromptFile  string // prompt: {file: …}
	Gates       []Gate // in declaration order
	To          []Edge
	Start       []Edge
	Stages      []*Stage
	Line        int
}

// Edge is one transition. When is empty for an unconditional edge.
type Edge struct {
	Stage string
	When  string
	Line  int
}

// Gate is a human-in-the-loop pause point on a stage.
type Gate struct {
	Name    string
	When    string
	Prompt  string
	Outputs string
}

// XAgentOrbit is AgentOrbit's extension block, allowed on factory.yaml and in
// worker.md frontmatter. Unknown keys are rejected.
type XAgentOrbit struct {
	Autonomy           string            `yaml:"autonomy" json:"autonomy,omitempty"`
	WorkerCap          *int              `yaml:"workerCap" json:"workerCap,omitempty"`
	MaxOpenPRs         *int              `yaml:"maxOpenPRs" json:"maxOpenPRs,omitempty"`
	HostLabels         map[string]string `yaml:"hostLabels" json:"hostLabels,omitempty"`
	EgressAllow        []string          `yaml:"egressAllow" json:"egressAllow,omitempty"`
	IdleTimeoutMinutes *int              `yaml:"idleTimeoutMinutes" json:"idleTimeoutMinutes,omitempty"` // 0..240
	ActivityTimeout    *Duration         `yaml:"activityTimeout" json:"activityTimeout,omitempty"`
	CeilingTimeout     *Duration         `yaml:"ceilingTimeout" json:"ceilingTimeout,omitempty"`
	GoalPrompt         string            `yaml:"goalPrompt" json:"goalPrompt,omitempty"`
	GoalHints          []string          `yaml:"goalHints" json:"goalHints,omitempty"`
	// Connectors names the catalog MCP servers (Connectors page) agents may
	// call. factory.yaml: a map of name → required | optional. worker.md: a
	// list of names that narrows the factory's ([] = none); absent = inherit
	// all. Not overlaid: a worker's Effective.XAgentOrbit keeps the factory's
	// map, and its own list stays on Worker.XAgentOrbit.
	Connectors *ConnectorSpec `yaml:"connectors" json:"connectors,omitempty"`
}

// MaxIdleTimeoutMinutes is the upper bound of idleTimeoutMinutes.
const MaxIdleTimeoutMinutes = 240

// DefaultIdleTimeoutMinutes is idleTimeoutMinutes when neither the factory nor
// the worker sets it.
const DefaultIdleTimeoutMinutes = 10

// overlay returns x with every field set in o replacing x's.
func (x XAgentOrbit) overlay(o XAgentOrbit) XAgentOrbit {
	if o.Autonomy != "" {
		x.Autonomy = o.Autonomy
	}
	if o.WorkerCap != nil {
		x.WorkerCap = o.WorkerCap
	}
	if o.MaxOpenPRs != nil {
		x.MaxOpenPRs = o.MaxOpenPRs
	}
	if o.HostLabels != nil {
		x.HostLabels = o.HostLabels
	}
	if o.EgressAllow != nil {
		x.EgressAllow = o.EgressAllow
	}
	if o.IdleTimeoutMinutes != nil {
		x.IdleTimeoutMinutes = o.IdleTimeoutMinutes
	}
	if o.ActivityTimeout != nil {
		x.ActivityTimeout = o.ActivityTimeout
	}
	if o.CeilingTimeout != nil {
		x.CeilingTimeout = o.CeilingTimeout
	}
	if o.GoalPrompt != "" {
		x.GoalPrompt = o.GoalPrompt
	}
	if o.GoalHints != nil {
		x.GoalHints = o.GoalHints
	}
	return x
}

// Duration is a time.Duration written as a Go duration string ("30m").
type Duration struct{ time.Duration }

// UnmarshalYAML parses a Go duration string.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q (use Go durations such as 30m or 4h)", s)
	}
	d.Duration = v
	return nil
}

// MarshalJSON writes the duration as a string.
func (d Duration) MarshalJSON() ([]byte, error) {
	return []byte(fmt.Sprintf("%q", d.Duration.String())), nil
}
