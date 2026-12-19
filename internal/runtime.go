package internal

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"time"
)

// ContainerRuntime is the subset of container operations the Orchestrator,
// Executor, servers, pool, and proxies call. It must not assume Docker: agent
// address, exec, copy, and sandbox identity are all runtime concerns, so a
// Kubernetes implementation can satisfy it. LocalDocker (*Manager) implements it.
type ContainerRuntime interface {
	CreateContainer(name, sandboxPassword, execID, templateID string, dataSources []string) (containerID string, containerIP string, err error)
	CreateContainerSuspended(name, sandboxPassword, execID, templateID string, dataSources []string) (containerID string, containerIP string, err error)
	// SelfStarting reports whether the template's containers start the agent
	// themselves (a runner image: the toolbox entrypoint bootstraps, clones,
	// runs setup and starts OpenCode), so they cannot be created suspended.
	SelfStarting(execID, templateID string) bool
	StopContainer(id string) error
	ForceRemoveContainer(id string) error
	IsRunning(id string) bool
	ContainerExists(id string) bool

	// Seams over the remaining docker exec / docker cp calls.
	SetupEnvironment(ctx context.Context, containerName string, cfg AgentConfig) error
	StartAgent(ctx context.Context, containerName string) error
	PreserveSession(ctx context.Context, ex *Execution, containerName, dataRoot string) error
	RestoreSession(ctx context.Context, ex *Execution, containerName, dataRoot string) error

	// AgentAddr returns the host:port the OpenCode API of sandbox id answers on.
	AgentAddr(id string) (string, error)
	// Exec runs cmd inside the sandbox and returns its combined output.
	Exec(ctx context.Context, id string, cmd []string, opts ExecOpts) ([]byte, error)
	// CopyIn copies hostSrc into the sandbox at ctrDst; CopyOut the reverse.
	CopyIn(ctx context.Context, id, hostSrc, ctrDst string) error
	CopyOut(ctx context.Context, id, ctrSrc, hostDst string) error
	// Identify maps an incoming proxy request to the sandbox that made it. The
	// token (X-Sandbox-Token, issued when the sandbox was created) is the
	// identity for sandboxes on remote hosts, whose source address says
	// nothing; with an empty token the source address is used (local Docker).
	Identify(remoteAddr, token string) (SandboxRef, bool)

	// RemoveWorkspace deletes a working tree (/workspace) by its key (the
	// execution id, or a task's key: Store.WorkspaceKey) once no execution
	// needs it for a resume.
	RemoveWorkspace(key string) error
	// ContainerExit reports whether container id has exited, with its exit
	// code and the tail of its output (exited=false while it runs or when
	// it cannot be inspected).
	ContainerExit(id string) (exited bool, code int, logs string)

	PauseContainer(id string) error
	UnpauseContainer(id string) error
	BuildImage(tag, dockerfileDir string) error
	ListContainers(prefixes ...string) ([]DockerContainer, error)
}

// ExecOpts are the optional parts of ContainerRuntime.Exec.
type ExecOpts struct {
	Stdin io.Reader // piped to the command when non-nil
	User  string    // run as this user (e.g. "0" for root); empty = image default
}

// SandboxRef identifies a sandbox without exposing runtime details.
type SandboxRef struct {
	ID          string // sandboxes.id
	ContainerID string
	TemplateID  string
}

// LocalDocker is the Docker CLI implementation of ContainerRuntime.
type LocalDocker = Manager

// agentAddr resolves a sandbox's agent address through the runtime.
func agentAddr(rt ContainerRuntime, id string) string {
	addr, err := rt.AgentAddr(id)
	if err != nil {
		log.Printf("agent addr for %s: %v", id, err)
	}
	return addr
}

// AgentClient is the subset of the OpenCode HTTP API the Orchestrator and
// recovery code call. *OpenCodeClient implements it.
type AgentClient interface {
	WaitForReady(ctx context.Context, addr string, timeout time.Duration) error
	CreateSession(ctx context.Context, addr string, title string) (string, error)
	SendMessage(ctx context.Context, addr, sessionID, prompt string) (json.RawMessage, error)
	// PromptAsync queues a prompt and returns at once (POST /session/{id}/prompt_async);
	// the caller waits for the session.idle event. It returns ErrPromptAsyncUnsupported
	// when the server has no such endpoint.
	PromptAsync(ctx context.Context, addr, sessionID, prompt string) error
	GetMessages(ctx context.Context, addr, sessionID string) ([]SessionMessagesResponse, error)
	SubscribeEvents(ctx context.Context, addr string, gateCh chan<- *PermissionEvent, idleCh chan<- struct{}) error
	WaitForAssistantReply(ctx context.Context, addr, sessionID string, timeout time.Duration) ([]SessionMessagesResponse, error)
	RespondPermission(ctx context.Context, addr, sessionID, permissionID, response string) error
	// AbortSession stops the session's running turn (POST /session/{id}/abort).
	AbortSession(ctx context.Context, addr, sessionID string) error
}

// ErrPromptAsyncUnsupported means the sandbox's OpenCode answered 404 or 405 to
// prompt_async; callers fall back to the blocking SendMessage.
var ErrPromptAsyncUnsupported = errors.New("prompt_async is not supported by this OpenCode server")

type activityHookKey struct{}

// withActivityHook returns a context whose SSE subscription calls fn for every
// OpenCode event; the executor uses it to track last_activity_at.
func withActivityHook(ctx context.Context, fn func()) context.Context {
	return context.WithValue(ctx, activityHookKey{}, fn)
}

func activityHookFrom(ctx context.Context) func() {
	fn, _ := ctx.Value(activityHookKey{}).(func())
	return fn
}

type eventHookKey struct{}

// withEventHook returns a context whose SSE subscription calls fn with the
// type and properties JSON of every OpenCode event; workstream leads use it to
// narrate their turn into the activity feed as it happens.
func withEventHook(ctx context.Context, fn func(typ, props string)) context.Context {
	return context.WithValue(ctx, eventHookKey{}, fn)
}

func eventHookFrom(ctx context.Context) func(typ, props string) {
	fn, _ := ctx.Value(eventHookKey{}).(func(typ, props string))
	return fn
}

// AgentClientFactory builds an AgentClient for a sandbox with the given password.
type AgentClientFactory func(password string) AgentClient

// Clock abstracts time for retry, timeout, and GC logic.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

func defaultAgentClientFactory(password string) AgentClient {
	return NewOpenCodeClient(password)
}

var (
	_ ContainerRuntime = (*Manager)(nil)
	_ AgentClient      = (*OpenCodeClient)(nil)
	_ Clock            = realClock{}
)
