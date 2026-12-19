package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const unauthorizedInfo = `{"role":"assistant","time":{"created":1,"completed":2},"error":{"name":"APIError","data":{"message":"Unauthorized: invalid sandbox token","statusCode":401}}}`

func erroredReply() SessionMessagesResponse {
	var info MessageInfo
	if err := json.Unmarshal([]byte(unauthorizedInfo), &info); err != nil {
		panic(err)
	}
	return SessionMessagesResponse{Info: info}
}

func TestSendMessageReturnsTurnErrorFromInfoError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"info":` + unauthorizedInfo + `,"parts":[]}`))
	}))
	defer srv.Close()
	c := NewOpenCodeClient("pw")
	_, err := c.SendMessage(context.Background(), strings.TrimPrefix(srv.URL, "http://"), "ses", "hi")
	var te *AgentTurnError
	if !errors.As(err, &te) {
		t.Fatalf("err = %v, want AgentTurnError", err)
	}
	if te.Status != 401 || !strings.Contains(te.Error(), "invalid sandbox token") {
		t.Errorf("err = %v", te)
	}
}

func TestSendMessageOKWhenNoError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"info":{"role":"assistant","time":{"created":1,"completed":2}},"parts":[]}`))
	}))
	defer srv.Close()
	c := NewOpenCodeClient("pw")
	if _, err := c.SendMessage(context.Background(), strings.TrimPrefix(srv.URL, "http://"), "ses", "hi"); err != nil {
		t.Fatal(err)
	}
}

func TestAssistantResponseSkipsUnfinishedAndSurfacesErrors(t *testing.T) {
	unfinished := assistantReply("working")
	unfinished.Info.Time = &MessageTime{Created: 1}
	if _, ok, err := assistantResponse([]SessionMessagesResponse{userMsg("go"), unfinished}); ok || err != nil {
		t.Errorf("unfinished: ok=%v err=%v", ok, err)
	}
	if _, ok, err := assistantResponse([]SessionMessagesResponse{userMsg("go"), erroredReply()}); ok || err == nil {
		t.Errorf("errored: ok=%v err=%v", ok, err)
	}
	if _, ok, err := assistantResponse([]SessionMessagesResponse{userMsg("go"), assistantReply("done")}); !ok || err != nil {
		t.Errorf("finished: ok=%v err=%v", ok, err)
	}
}

func TestAsyncTurnThatEndedInModelErrorFailsTheRun(t *testing.T) {
	w := newWSEnv(t)
	ex := w.newExec(t, RoleWorker, StateExecuting)
	w.store.SetExecutionWorkstream(ex.ID, "ws-1", RoleWorker, "")
	w.agent.asyncFn = func(ctx context.Context) error { return nil }
	w.agent.idleOnSub = true
	w.agent.messages = []SessionMessagesResponse{userMsg("go"), erroredReply()}

	_, err := w.o.runAgentWithGates(context.Background(), w.agent, "addr:4096", "ses-1", "go", ex)
	var te *AgentTurnError
	if !errors.As(err, &te) {
		t.Fatalf("err = %v, want AgentTurnError", err)
	}
}

func TestModelErrorFailsTheExecutionWithItsMessage(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateExecuting)
	e.o.handleExecutionError(ex, fmt.Errorf("send message: %w", &AgentTurnError{Name: "APIError", Message: "Unauthorized", Status: 401}))
	got := e.get(t, ex.ID)
	if got.State != StateFailed {
		t.Fatalf("state = %s, want failed", got.State)
	}
	if !strings.Contains(got.Error, "Unauthorized") {
		t.Errorf("error = %q", got.Error)
	}
}

// OpenCode reports an unknown model only as session.error, after accepting
// prompt_async, and never replies: the turn must end with that error.
func TestSessionErrorEndsAnAsyncTurnThatNeverReplies(t *testing.T) {
	w := newWSEnv(t)
	ex := w.newExec(t, RoleWorker, StateExecuting)
	w.store.SetExecutionWorkstream(ex.ID, "ws-1", RoleWorker, "")
	w.agent.asyncFn = func(ctx context.Context) error { return nil }
	w.agent.events = [][2]string{
		// Another session's error is not this turn's.
		{"session.error", `{"sessionID":"ses-other","error":{"name":"APIError","data":{"message":"not mine"}}}`},
		{"session.error", `{"sessionID":"ses-1","error":{"name":"ProviderModelNotFoundError","data":{"message":"Model not found: auto/."}}}`},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := w.o.runAgentWithGates(ctx, w.agent, "addr:4096", "ses-1", "go", ex)
	var te *AgentTurnError
	if !errors.As(err, &te) || te.Name != "ProviderModelNotFoundError" || te.Message != "Model not found: auto/." {
		t.Fatalf("err = %v, want the session error", err)
	}
	if isRetryable(fmt.Errorf("send message: %w", te)) {
		t.Error("an unknown model must not be retried")
	}
}

func TestSessionErrorFor(t *testing.T) {
	if sessionErrorFor(`{"sessionID":"a"}`, "a") != nil {
		t.Error("no error field: want nil")
	}
	if sessionErrorFor(`not json`, "a") != nil {
		t.Error("bad json: want nil")
	}
	if te := sessionErrorFor(`{"error":{"data":{"message":"m"}}}`, "a"); te == nil || te.Name != "SessionError" || te.Message != "m" {
		t.Errorf("no session id or name: %+v", te)
	}
}
