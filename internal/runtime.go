package internal

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// ContainerRuntime is the subset of container operations the Orchestrator,
// Executor, and recovery code call. *Manager implements it.
type ContainerRuntime interface {
	CreateContainer(name, sandboxPassword, execID, templateID string, dataSources []string) (containerID string, containerIP string, err error)
	CreateContainerSuspended(name, sandboxPassword, execID, templateID string, dataSources []string) (containerID string, containerIP string, err error)
	StopContainer(id string) error
	ForceRemoveContainer(id string) error
	IsRunning(id string) bool
	ContainerExists(id string) bool

	// Seams over the remaining docker exec / docker cp calls.
	SetupEnvironment(ctx context.Context, containerName string) error
	StartAgent(ctx context.Context, containerName string) error
	PreserveSession(ctx context.Context, ex *Execution, containerName, dataRoot string) error
	RestoreSession(ctx context.Context, ex *Execution, containerName, dataRoot string) error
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
