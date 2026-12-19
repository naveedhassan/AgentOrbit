package internal

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// A factory worker's runner picks the container it runs in: any Linux image
// with bash, git and glibc. Images other than the sandbox image get the
// toolbox volume at /opt/agentorbit (opencode, a static jq, gosu and the
// shared entrypoint) and start as root, so the entrypoint can create the
// agent user, run the runner's setupCommands, and drop to uid 1000.
//
// The sc- restore path needs nothing of its own: CreateContainerSuspended
// builds the same container from the same template (image, toolbox,
// entrypoint, limits, SETUP_COMMANDS), so preflight, clone and setup run
// again there; the setup and start execs that follow run as uid 1000 with
// HOME=/home/agent, and the readiness wait allows for setup time and fails
// fast when the entrypoint exits 42 or 43.

const (
	// ToolboxMount is where the toolbox volume is mounted.
	ToolboxMount = "/opt/agentorbit"
	// toolboxEntrypoint is the entrypoint used for runner images.
	toolboxEntrypoint = ToolboxMount + "/entrypoint.sh"
	// AgentUID is the user the agent runs as in every sandbox.
	AgentUID = "1000"
	// ExitPreflight: the image lacks bash, git or glibc.
	ExitPreflight = 42
	// ExitSetup: a runner setup command failed.
	ExitSetup = 43
)

// sandboxPATH puts the toolbox and the sandbox image's opencode first.
const sandboxPATH = ToolboxMount + "/bin:/home/agent/.opencode/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// agentExecPrelude makes an exec (which may run in a container started as
// root) behave like the agent's own shell.
const agentExecPrelude = "export HOME=/home/agent PATH=" + sandboxPATH + "\n"

// cacheEnv keeps package caches in the persistent working tree, so a
// restarted container (and its setupCommands) reuses them.
var cacheEnv = []string{
	"PIP_CACHE_DIR=" + WorkspaceMount + "/.cache/pip",
	"npm_config_cache=" + WorkspaceMount + "/.cache/npm",
	"GRADLE_USER_HOME=" + WorkspaceMount + "/.cache/gradle",
	"GOMODCACHE=" + WorkspaceMount + "/.cache/go-mod",
	"GOCACHE=" + WorkspaceMount + "/.cache/go-build",
}

// sandboxRun is a template's container, resolved against the defaults.
type sandboxRun struct {
	Image          string
	Toolbox        bool // mount the toolbox, use its entrypoint, start as root
	Limits         SandboxLimits
	Env            []string
	RegistrySecret string
	Setup          bool // has setup commands: readiness may take a while
}

// resolveSandbox applies spec (nil = default sandbox) to the default image
// and limits; max caps a runner's requested size (empty fields: no cap).
func resolveSandbox(spec *SandboxSpec, defImage string, def, max SandboxLimits, withWorkspace bool) sandboxRun {
	r := sandboxRun{Image: defImage, Limits: def}
	if withWorkspace {
		r.Env = append(r.Env, cacheEnv...)
	}
	if spec == nil {
		return r
	}
	if spec.Image != "" {
		r.Image = spec.Image
	}
	r.RegistrySecret = spec.RegistrySecret
	r.Setup = len(spec.SetupCommands) > 0 || len(spec.BootstrapCommands) > 0
	r.Toolbox = r.Image != defImage || r.Setup
	if spec.CPUs != "" {
		r.Limits.CPUs = capCPUs(spec.CPUs, max.CPUs)
	}
	if spec.Memory != "" {
		r.Limits.Memory = capMemory(spec.Memory, max.Memory)
	}
	if len(spec.SetupCommands) > 0 {
		b, _ := json.Marshal(spec.SetupCommands)
		r.Env = append(r.Env, "SETUP_COMMANDS="+string(b))
	}
	if len(spec.BootstrapCommands) > 0 {
		b, _ := json.Marshal(spec.BootstrapCommands)
		r.Env = append(r.Env, "BOOTSTRAP_COMMANDS="+string(b))
	}
	return r
}

func capCPUs(v, max string) string {
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || n <= 0 {
		return max
	}
	if m, err := strconv.ParseFloat(max, 64); err == nil && m > 0 && n > m {
		return max
	}
	return v
}

func capMemory(v, max string) string {
	n := parseMemory(v)
	if n <= 0 {
		return max
	}
	if m := parseMemory(max); m > 0 && n > m {
		return max
	}
	return v
}

// SandboxSetupError is a sandbox whose entrypoint gave up: the image cannot
// run the agent (42) or a setup command failed (43). It is not retried.
type SandboxSetupError struct {
	Code   int
	Detail string // the entrypoint's last output lines
}

func (e *SandboxSetupError) Error() string {
	what := "sandbox setup failed"
	switch e.Code {
	case ExitPreflight:
		what = "sandbox image cannot run the agent"
	case ExitSetup:
		what = "a runner setup command failed"
	}
	if d := strings.TrimSpace(e.Detail); d != "" {
		return fmt.Sprintf("%s (exit %d): %s", what, e.Code, d)
	}
	return fmt.Sprintf("%s (exit %d)", what, e.Code)
}

// isSandboxSetupError reports whether err is (or wraps) a SandboxSetupError.
func isSandboxSetupError(err error) bool {
	var se *SandboxSetupError
	return errors.As(err, &se)
}

// exitError turns an exited container into an error: a SandboxSetupError for
// the entrypoint's own codes, a plain error otherwise.
func exitError(code int, logs string) error {
	if code == ExitPreflight || code == ExitSetup {
		return &SandboxSetupError{Code: code, Detail: lastLines(logs, 5)}
	}
	return fmt.Errorf("sandbox exited with code %d: %s", code, lastLines(logs, 5))
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// registryHost is the registry an image reference is pulled from, in the
// form Docker keys credentials by.
func registryHost(image string) string {
	if i := strings.IndexByte(image, '/'); i > 0 {
		first := image[:i]
		if strings.ContainsAny(first, ".:") || first == "localhost" {
			return first
		}
	}
	return "https://index.docker.io/v1/"
}

// RegistryAuth resolves a runner's registryCredentialSecretName to a user
// and password. The credential's token is "user:password" (a bare token is
// used as the password with user "token").
type RegistryAuth func(secret string) (user, password string, err error)

// CredentialRegistryAuth reads registry credentials from the credential store.
func CredentialRegistryAuth(creds CredentialStore) RegistryAuth {
	return func(secret string) (string, string, error) {
		if creds == nil {
			return "", "", errors.New("no credential store")
		}
		c, err := creds.GetCredential(secret)
		if err != nil || c == nil {
			return "", "", fmt.Errorf("registry credential %q not found", secret)
		}
		tok := string(c.Token)
		if u, p, ok := strings.Cut(tok, ":"); ok {
			return u, p, nil
		}
		return "token", tok, nil
	}
}

// registryAuthHeader is the Engine API X-Registry-Auth value.
func registryAuthHeader(user, password, server string) string {
	b, _ := json.Marshal(map[string]string{"username": user, "password": password, "serveraddress": server})
	return base64.URLEncoding.EncodeToString(b)
}

// dockerConfigJSON is a CLI config.json holding one registry login.
func dockerConfigJSON(user, password, server string) []byte {
	auth := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
	b, _ := json.Marshal(map[string]any{"auths": map[string]any{server: map[string]string{"auth": auth}}})
	return b
}
