package internal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type OpenCodeClient struct {
	httpClient *http.Client
	password   string
}

func NewOpenCodeClient(password string) *OpenCodeClient {
	return &OpenCodeClient{
		httpClient: &http.Client{Timeout: 30 * time.Second},
		password:   password,
	}
}

func (c *OpenCodeClient) doRequest(ctx context.Context, method, url string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth("opencode", c.password)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.httpClient.Do(req)
}

func (c *OpenCodeClient) WaitForReady(ctx context.Context, addr string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	healthURL := fmt.Sprintf("http://%s/global/health", addr)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	var last string
	for {
		select {
		case <-ctx.Done():
			if last != "" {
				return fmt.Errorf("%w (last health check: %s)", ctx.Err(), last)
			}
			return ctx.Err()
		case <-ticker.C:
			// OpenCode accepts connections before it answers: give each try its
			// own short deadline so one hung request cannot use up the whole wait.
			tryCtx, tryCancel := context.WithTimeout(ctx, 3*time.Second)
			resp, err := c.doRequest(tryCtx, "GET", healthURL, nil)
			if err != nil {
				tryCancel()
				last = err.Error()
				continue
			}
			resp.Body.Close()
			tryCancel()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			last = fmt.Sprintf("status %d", resp.StatusCode)
		}
	}
}

type CreateSessionRequest struct {
	Title string `json:"title,omitempty"`
}

type CreateSessionResponse struct {
	ID string `json:"id"`
}

func (c *OpenCodeClient) CreateSession(ctx context.Context, addr string, title string) (string, error) {
	url := fmt.Sprintf("http://%s/session", addr)
	body, _ := json.Marshal(CreateSessionRequest{Title: title})

	resp, err := c.doRequest(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("create session: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("create session: status %d: %s", resp.StatusCode, string(data))
	}

	var s CreateSessionResponse
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		return "", fmt.Errorf("decode session: %w", err)
	}
	if s.ID == "" {
		return "", fmt.Errorf("empty session id in response")
	}
	return s.ID, nil
}

type SendMessageRequest struct {
	Parts []MessagePart `json:"parts"`
}

type MessagePart struct {
	Type   string          `json:"type"`
	Text   string          `json:"text"`
	Tool   string          `json:"tool,omitempty"`
	CallID string          `json:"callID,omitempty"`
	State  *ToolPartState  `json:"state,omitempty"`
	Input  json.RawMessage `json:"input,omitempty"`
	Output string          `json:"output,omitempty"`
}

type ToolPartState struct {
	Status string `json:"status"`
}

type MessageResponse struct {
	Info  MessageInfo   `json:"info"`
	Parts []interface{} `json:"parts"`
}

type MessageInfo struct {
	ID    string          `json:"id"`
	Role  string          `json:"role"`
	Time  *MessageTime    `json:"time,omitempty"`
	Error json.RawMessage `json:"error,omitempty"`
}

// MessageTime holds OpenCode's message timestamps. Completed is zero while the
// assistant is still working on the message.
type MessageTime struct {
	Created   int64 `json:"created,omitempty"`
	Completed int64 `json:"completed,omitempty"`
}

// AgentTurnError is a turn that OpenCode ended with an error, for example a
// rejected model call. OpenCode still answers 200 and marks the assistant
// message complete, so the error is only visible in info.error.
type AgentTurnError struct {
	Name    string
	Message string
	Status  int
}

func (e *AgentTurnError) Error() string {
	s := "agent turn failed: " + e.Name
	if e.Message != "" {
		s += ": " + e.Message
	}
	if e.Status != 0 {
		s += fmt.Sprintf(" (status %d)", e.Status)
	}
	return s
}

// turnError returns the error recorded on an assistant message, or nil.
func (m MessageInfo) turnError() error {
	if len(m.Error) == 0 || string(m.Error) == "null" {
		return nil
	}
	var e struct {
		Name string `json:"name"`
		Data struct {
			Message    string `json:"message"`
			StatusCode int    `json:"statusCode"`
		} `json:"data"`
	}
	if err := json.Unmarshal(m.Error, &e); err != nil {
		return &AgentTurnError{Name: "unknown", Message: truncate(string(m.Error), 200)}
	}
	if e.Name == "" {
		e.Name = "unknown"
	}
	return &AgentTurnError{Name: e.Name, Message: e.Data.Message, Status: e.Data.StatusCode}
}

// responseError reports the error in a blocking /message response body.
func responseError(body []byte) error {
	var r struct {
		Info MessageInfo `json:"info"`
	}
	if json.Unmarshal(body, &r) != nil {
		return nil
	}
	return r.Info.turnError()
}

func (c *OpenCodeClient) SendMessage(ctx context.Context, addr, sessionID, prompt string) (json.RawMessage, error) {
	sendURL := fmt.Sprintf("http://%s/session/%s/message", addr, sessionID)
	body, _ := json.Marshal(SendMessageRequest{
		Parts: []MessagePart{{Type: "text", Text: prompt}},
	})

	req, err := http.NewRequestWithContext(ctx, "POST", sendURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth("opencode", c.password)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	httpClient := &http.Client{
		Timeout: 5 * time.Minute,
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("send message: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("send message: read body: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("send message: status %d: %s", resp.StatusCode, string(data))
	}

	if err := responseError(data); err != nil {
		return nil, err
	}
	return json.RawMessage(data), nil
}

// PromptAsync posts the prompt to /session/{id}/prompt_async, which accepts it
// (204) and returns without waiting for the agent.
func (c *OpenCodeClient) PromptAsync(ctx context.Context, addr, sessionID, prompt string) error {
	url := fmt.Sprintf("http://%s/session/%s/prompt_async", addr, sessionID)
	body, _ := json.Marshal(SendMessageRequest{
		Parts: []MessagePart{{Type: "text", Text: prompt}},
	})
	resp, err := c.doRequest(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("prompt async: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed:
		return ErrPromptAsyncUnsupported
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	}
	data, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("prompt async: status %d: %s", resp.StatusCode, string(data))
}

type SessionMessagesResponse struct {
	Info  MessageInfo   `json:"info"`
	Parts []MessagePart `json:"parts"`
}

func (c *OpenCodeClient) GetMessages(ctx context.Context, addr, sessionID string) ([]SessionMessagesResponse, error) {
	url := fmt.Sprintf("http://%s/session/%s/message", addr, sessionID)

	resp, err := c.doRequest(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("get messages: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("get messages: status %d: %s", resp.StatusCode, string(data))
	}

	var msgs []SessionMessagesResponse
	if err := json.NewDecoder(resp.Body).Decode(&msgs); err != nil {
		return nil, fmt.Errorf("decode messages: %w", err)
	}
	return msgs, nil
}

type PermissionEvent struct {
	Type      string         `json:"type"`
	ID        string         `json:"id"`
	ToolType  string         `json:"tool_type"`
	Pattern   string         `json:"pattern"`
	SessionID string         `json:"session_id"`
	MessageID string         `json:"message_id"`
	Title     string         `json:"title"`
	Metadata  map[string]any `json:"metadata"`
	Created   int64          `json:"created"`
}

func (c *OpenCodeClient) SubscribeEvents(ctx context.Context, addr string, gateCh chan<- *PermissionEvent, idleCh chan<- struct{}) error {
	url := fmt.Sprintf("http://%s/global/event", addr)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return fmt.Errorf("sse request: %w", err)
	}
	req.SetBasicAuth("opencode", c.password)
	req.Header.Set("Accept", "text/event-stream")

	client := &http.Client{Timeout: 0}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("sse connect: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return fmt.Errorf("sse: status %d", resp.StatusCode)
	}

	go c.readSSEEvents(ctx, resp.Body, gateCh, idleCh, activityHookFrom(ctx))
	return nil
}

func (c *OpenCodeClient) readSSEEvents(ctx context.Context, body io.ReadCloser, gateCh chan<- *PermissionEvent, idleCh chan<- struct{}, onActivity func()) {
	defer body.Close()

	scanner := bufio.NewScanner(body)
	var eventType string
	var dataBuf strings.Builder
	onEvent := eventHookFrom(ctx)

	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return
		default:
		}

		line := scanner.Text()

		if strings.HasPrefix(line, "event: ") {
			eventType = strings.TrimPrefix(line, "event: ")
			dataBuf.Reset()
		} else if strings.HasPrefix(line, "data: ") {
			dataBuf.WriteString(strings.TrimPrefix(line, "data: "))
		} else if line == "" {
			if onActivity != nil && (eventType != "" || dataBuf.Len() > 0) {
				onActivity()
			}
			data := dataBuf.String()
			if eventType == "" && data != "" {
				// Newer OpenCode servers put the type inside the JSON
				// ({"payload":{"type":...,"properties":{...}}}) and send no
				// "event:" line.
				eventType, data = unwrapSSEPayload(data)
			}
			if onEvent != nil && eventType != "" {
				onEvent(eventType, data)
			}
			switch eventType {
			case "permission.updated", "permission.replied", "permission.asked":
				var event PermissionEvent
				if err := json.Unmarshal([]byte(data), &event); err == nil {
					decodePermissionAliases(data, &event)
					event.Type = eventType
					select {
					case gateCh <- &event:
					default:
					}
				}
			case "session.idle":
				select {
				case idleCh <- struct{}{}:
				default:
				}
			}
			eventType = ""
			dataBuf.Reset()
		}
	}
}

type OpenCodeEvent struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

type SessionInfo struct {
	SessionID string `json:"session_id"`
	Title     string `json:"title"`
	ProjectID string `json:"project_id"`
	Directory string `json:"directory"`
}

func (c *OpenCodeClient) GetSession(ctx context.Context, addr, sessionID string) (*SessionInfo, error) {
	url := fmt.Sprintf("http://%s/session/%s", addr, sessionID)
	resp, err := c.doRequest(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("get session: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("get session: status %d: %s", resp.StatusCode, string(data))
	}
	var s SessionInfo
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		return nil, fmt.Errorf("decode session: %w", err)
	}
	return &s, nil
}

type SessionStatus struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// SessionBusy reports whether sessionID is running a turn: GET /session/status
// answers a map of the busy sessions ({} when all are idle).
func (c *OpenCodeClient) SessionBusy(ctx context.Context, addr, sessionID string) (bool, error) {
	resp, err := c.doRequest(ctx, "GET", fmt.Sprintf("http://%s/session/status", addr), nil)
	if err != nil {
		return false, fmt.Errorf("session status: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		return false, fmt.Errorf("session status: status %d: %s", resp.StatusCode, string(data))
	}
	var m map[string]struct {
		Type string `json:"type"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return false, fmt.Errorf("decode session status: %w", err)
	}
	st, ok := m[sessionID]
	return ok && st.Type != "" && st.Type != "idle", nil
}

func (c *OpenCodeClient) GetSessionStatus(ctx context.Context, addr string) (*SessionStatus, error) {
	url := fmt.Sprintf("http://%s/session/status", addr)
	resp, err := c.doRequest(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("session status: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("session status: status %d: %s", resp.StatusCode, string(data))
	}
	var s SessionStatus
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		return nil, fmt.Errorf("decode session status: %w", err)
	}
	return &s, nil
}

// WaitForAssistantReply polls GetMessages until an assistant message exists,
// indicating the agent has finished processing. Returns the full message list.
func (c *OpenCodeClient) WaitForAssistantReply(ctx context.Context, addr, sessionID string, timeout time.Duration) ([]SessionMessagesResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// Return whatever we have rather than an error — the agent may have
			// partially completed and we still want to surface any output.
			msgs, _ := c.GetMessages(ctx, addr, sessionID)
			return msgs, nil
		case <-ticker.C:
			msgs, err := c.GetMessages(ctx, addr, sessionID)
			if err != nil {
				continue
			}
			for _, m := range msgs {
				if m.Info.Role == "assistant" {
					return msgs, nil
				}
			}
		}
	}
}

func (c *OpenCodeClient) WaitForIdle(ctx context.Context, addr string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil // timeout is non-fatal; proceed with whatever content is available
		case <-ticker.C:
			s, err := c.GetSessionStatus(ctx, addr)
			if err != nil {
				continue
			}
			if s.Status == "idle" || s.Status == "" {
				return nil
			}
		}
	}
}

// permissionReplyTimeout bounds a permission reply. OpenCode can take 15s or
// more to answer one after the session has been parked for a while, which is
// longer than the client's default 30s.
const permissionReplyTimeout = 2 * time.Minute

func (c *OpenCodeClient) RespondPermission(ctx context.Context, addr, sessionID, permissionID, response string) error {
	url := fmt.Sprintf("http://%s/session/%s/permissions/%s", addr, sessionID, permissionID)
	body, _ := json.Marshal(map[string]string{"response": response})
	ctx, cancel := context.WithTimeout(ctx, permissionReplyTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("respond permission: %w", err)
	}
	req.SetBasicAuth("opencode", c.password)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return fmt.Errorf("respond permission: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		// A repeated reply, or one retried after a timeout, finds the request
		// already answered. That is the state the caller wanted.
		if resp.StatusCode == http.StatusNotFound && strings.Contains(string(data), "PermissionNotFoundError") {
			return nil
		}
		return fmt.Errorf("respond permission: status %d: %s", resp.StatusCode, string(data))
	}
	return nil
}

// abortRoute is the OpenCode route that stops a session's running turn
// (confirmed in the sandbox image's OpenAPI, opencode 1.19.6).
const abortRoute = "/session/%s/abort"

// AbortSession stops the session's running turn. Aborting an idle session is a no-op.
func (c *OpenCodeClient) AbortSession(ctx context.Context, addr, sessionID string) error {
	url := fmt.Sprintf("http://%s"+abortRoute, addr, sessionID)
	resp, err := c.doRequest(ctx, "POST", url, nil)
	if err != nil {
		return fmt.Errorf("abort session: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("abort session: status %d: %s", resp.StatusCode, string(data))
	}
	return nil
}

func (c *OpenCodeClient) DeleteSession(ctx context.Context, addr, sessionID string) error {
	url := fmt.Sprintf("http://%s/session/%s", addr, sessionID)
	resp, err := c.doRequest(ctx, "DELETE", url, nil)
	if err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("delete session: status %d: %s", resp.StatusCode, string(data))
	}
	return nil
}

// unwrapSSEPayload extracts the event type and its properties from a JSON-only
// SSE data line. It accepts both the global form {"payload":{...}} and the bare
// {"type":...,"properties":{...}} form. Unrecognised data returns ("", data).
func unwrapSSEPayload(data string) (string, string) {
	var env struct {
		Payload *struct {
			Type       string          `json:"type"`
			Properties json.RawMessage `json:"properties"`
		} `json:"payload"`
		Type       string          `json:"type"`
		Properties json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal([]byte(data), &env); err != nil {
		return "", data
	}
	typ, props := env.Type, env.Properties
	if env.Payload != nil {
		typ, props = env.Payload.Type, env.Payload.Properties
	}
	if typ == "" {
		return "", data
	}
	if len(props) == 0 {
		props = json.RawMessage("{}")
	}
	return typ, string(props)
}

// decodePermissionAliases fills PermissionEvent fields that newer servers
// spell in camelCase (sessionID, messageID).
func decodePermissionAliases(data string, ev *PermissionEvent) {
	// OpenCode 1.19 names the tool in "permission" and lists "patterns";
	// the command being asked about is in metadata.command.
	var alt struct {
		SessionID  string   `json:"sessionID"`
		MessageID  string   `json:"messageID"`
		Permission string   `json:"permission"`
		Patterns   []string `json:"patterns"`
	}
	if json.Unmarshal([]byte(data), &alt) != nil {
		return
	}
	if ev.ToolType == "" {
		ev.ToolType = alt.Permission
	}
	if ev.Pattern == "" {
		ev.Pattern = strings.Join(alt.Patterns, " ")
	}
	if ev.Title == "" {
		if cmd, ok := ev.Metadata["command"].(string); ok && cmd != "" {
			ev.Title = cmd
		} else {
			ev.Title = ev.Pattern
		}
	}
	if ev.SessionID == "" {
		ev.SessionID = alt.SessionID
	}
	if ev.MessageID == "" {
		ev.MessageID = alt.MessageID
	}
}

// sessionErrorFor decodes a session.error event's properties
// ({"sessionID":..., "error":{"name":..., "data":{"message":...}}}) into a
// turn error, or nil when it is about another session or carries no error.
// An abort (interrupt_agent) is reported like the blocking send reports it.
func sessionErrorFor(props, sessionID string) *AgentTurnError {
	var ev struct {
		SessionID string `json:"sessionID"`
		Error     *struct {
			Name string `json:"name"`
			Data struct {
				Message string `json:"message"`
			} `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(props), &ev); err != nil || ev.Error == nil {
		return nil
	}
	if ev.SessionID != "" && ev.SessionID != sessionID {
		return nil
	}
	name := ev.Error.Name
	if name == "" {
		name = "SessionError"
	}
	return &AgentTurnError{Name: name, Message: ev.Error.Data.Message}
}
