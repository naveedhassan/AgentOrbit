package internal

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

type ChatClientEvent struct {
	Type    string      `json:"type"`
	Payload interface{} `json:"payload"`
	TS      string      `json:"ts"`
}

type OpenCodeSSEEvent struct {
	Directory string          `json:"directory"`
	Project   string          `json:"project"`
	Payload   OpenCodePayload `json:"payload"`
}

type OpenCodePayload struct {
	ID         string          `json:"id"`
	Type       string          `json:"type"`
	Properties json.RawMessage `json:"properties"`
}

type relayState struct {
	cancel      context.CancelFunc
	subscribers map[string]map[chan ChatClientEvent]struct{}
	subMu       sync.RWMutex
	eventLog    []ChatClientEvent
	logMu       sync.RWMutex
}

type ChatRelay struct {
	store  *Store
	broker *SSEBroker
	mu     sync.RWMutex
	relays map[string]*relayState
}

func NewChatRelay(store *Store, broker *SSEBroker) *ChatRelay {
	return &ChatRelay{
		store:  store,
		broker: broker,
		relays: make(map[string]*relayState),
	}
}

func (r *ChatRelay) Subscribe(executionID string, w http.ResponseWriter, flusher http.Flusher, ctx context.Context, skipReplay bool) error {
	r.mu.RLock()
	rs, ok := r.relays[executionID]
	r.mu.RUnlock()
	if !ok {
		rs = r.initRelay(executionID)
	}

	// Use a large buffer so events arriving during log replay aren't dropped.
	ch := make(chan ChatClientEvent, 256)

	// Subscribe and snapshot the event log atomically under subMu so no
	// events are missed between the two operations.
	rs.subMu.Lock()
	if rs.subscribers == nil {
		rs.subscribers = make(map[string]map[chan ChatClientEvent]struct{})
	}
	subKey := fmt.Sprintf("%p", w)
	if rs.subscribers[subKey] == nil {
		rs.subscribers[subKey] = make(map[chan ChatClientEvent]struct{})
	}
	rs.subscribers[subKey][ch] = struct{}{}
	var pastEvents []ChatClientEvent
	if !skipReplay {
		rs.logMu.RLock()
		pastEvents = make([]ChatClientEvent, len(rs.eventLog))
		copy(pastEvents, rs.eventLog)
		rs.logMu.RUnlock()
	}
	rs.subMu.Unlock()

	defer func() {
		rs.subMu.Lock()
		delete(rs.subscribers[subKey], ch)
		if len(rs.subscribers[subKey]) == 0 {
			delete(rs.subscribers, subKey)
		}
		rs.subMu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// Replay past events so a returning browser tab sees the full conversation.
	for _, event := range pastEvents {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		data, _ := json.Marshal(event)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.Type, data)
	}
	if len(pastEvents) > 0 {
		flusher.Flush()
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case event, ok := <-ch:
			if !ok {
				return nil
			}
			data, _ := json.Marshal(event)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.Type, data)
			flusher.Flush()
		}
	}
}

func (r *ChatRelay) initRelay(executionID string) *relayState {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rs, ok := r.relays[executionID]; ok {
		return rs
	}
	rs := &relayState{}
	r.relays[executionID] = rs
	return rs
}

func (r *ChatRelay) StartRelay(execID, containerAddr, sandboxPassword, sessionID string) {
	r.mu.Lock()

	existing, ok := r.relays[execID]
	if ok && existing.cancel != nil {
		r.mu.Unlock()
		return
	}

	ctx, cancel := context.WithCancel(context.Background())

	var rs *relayState
	if existing != nil {
		existing.cancel = cancel
		rs = existing
	} else {
		rs = &relayState{
			cancel:      cancel,
			subscribers: make(map[string]map[chan ChatClientEvent]struct{}),
		}
		r.relays[execID] = rs
	}

	r.mu.Unlock()
	go r.relayLoop(ctx, execID, containerAddr, sandboxPassword, sessionID, rs)
}

func (r *ChatRelay) StopRelay(executionID string) {
	r.mu.Lock()
	rs, ok := r.relays[executionID]
	if ok {
		if rs.cancel != nil {
			rs.cancel()
		}
		delete(r.relays, executionID)
	}
	r.mu.Unlock()
}

func (r *ChatRelay) SendToBrowser(executionID string, event ChatClientEvent) {
	r.mu.RLock()
	rs, ok := r.relays[executionID]
	r.mu.RUnlock()
	if !ok {
		return
	}

	event.TS = time.Now().UTC().Format(time.RFC3339)

	rs.logMu.Lock()
	rs.eventLog = append(rs.eventLog, event)
	if len(rs.eventLog) > 2000 {
		rs.eventLog = rs.eventLog[len(rs.eventLog)-2000:]
	}
	rs.logMu.Unlock()

	rs.subMu.RLock()
	defer rs.subMu.RUnlock()
	for _, subs := range rs.subscribers {
		for ch := range subs {
			select {
			case ch <- event:
			default:
			}
		}
	}
}

func (r *ChatRelay) relayLoop(ctx context.Context, execID, containerAddr, sandboxPassword, sessionID string, rs *relayState) {
	sseExited := false
	defer func() {
		r.mu.Lock()
		if r.relays[execID] == rs {
			if sseExited {
				// SSE connection died — keep rs in map with cancel=nil so StartRelay
				// can reconnect for a follow-up while preserving existing subscribers.
				rs.cancel = nil
			} else {
				delete(r.relays, execID)
			}
		}
		r.mu.Unlock()
	}()

	brokerCh := r.broker.Subscribe(execID)
	defer r.broker.Unsubscribe(execID, brokerCh)

	eventCh := make(chan OpenCodeSSEEvent, relayQueueSize)

	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()

	go func() {
		defer close(eventCh)
		body, err := r.connectSSE(connCtx, containerAddr, sandboxPassword)
		if err != nil {
			log.Printf("relay %s: connect SSE: %v", execID[:8], err)
			return
		}
		defer body.Close()
		parseDataOnlySSE(connCtx, body, eventCh)
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case state, ok := <-brokerCh:
			if !ok {
				continue
			}
			event := ChatClientEvent{
				Type: "state_change",
				Payload: map[string]interface{}{
					"state":     string(state),
					"timestamp": time.Now().UTC().Format(time.RFC3339),
				},
				TS: time.Now().UTC().Format(time.RFC3339),
			}
			r.SendToBrowser(execID, event)
		case rawEvent, ok := <-eventCh:
			if !ok {
				sseExited = true
				return
			}
			clientEvent := transformEvent(rawEvent, sessionID)
			if clientEvent == nil {
				continue
			}
			r.SendToBrowser(execID, *clientEvent)
		}
	}
}

func (r *ChatRelay) connectSSE(ctx context.Context, containerAddr, password string) (io.ReadCloser, error) {
	url := fmt.Sprintf("http://%s/global/event", containerAddr)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("sse request: %w", err)
	}
	req.SetBasicAuth("opencode", password)
	req.Header.Set("Accept", "text/event-stream")

	client := &http.Client{Timeout: 0}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sse connect: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("sse: status %d", resp.StatusCode)
	}

	return resp.Body, nil
}

// relayQueueSize buffers OpenCode events between the SSE reader and the
// relay loop (which only does in-memory work and never blocks on browsers).
const relayQueueSize = 1024

// relayFullWait bounds how long the reader waits for room for an event the
// chat needs; the agent itself never waits on the relay.
var relayFullWait = 2 * time.Second

// relayEventTypes are the OpenCode events transformEvent turns into chat
// events. Everything else (sync, session.diff, session.updated, file and lsp
// notices...) is dropped as it is read, before it can fill the queue:
// OpenCode 1.19 emits those in bursts large enough to crowd out the chat.
var relayEventTypes = map[string]bool{
	"message.part.delta":   true,
	"message.part.updated": true,
	"message.updated":      true,
	"session.status":       true,
	"session.error":        true,
}

// relayFilter keeps the events the chat needs, and coalesces
// message.updated, which OpenCode repeats on every change to a message while
// the chat only needs its first (message_start: id and role).
type relayFilter struct {
	started map[string]string // message id -> role already forwarded
	ignored map[string]bool   // types already logged as ignored
}

func (f *relayFilter) keep(ev OpenCodeSSEEvent) bool {
	t := ev.Payload.Type
	if !relayEventTypes[t] {
		if t != "" && !f.ignored[t] {
			if f.ignored == nil {
				f.ignored = map[string]bool{}
			}
			f.ignored[t] = true
			log.Printf("relay: ignoring %s events (not shown in the chat)", truncatePayload(t, 80))
		}
		return false
	}
	if t == "message.updated" {
		var p struct {
			Info struct{ ID, Role string } `json:"info"`
		}
		if json.Unmarshal(ev.Payload.Properties, &p) == nil && p.Info.ID != "" {
			if f.started == nil {
				f.started = map[string]string{}
			}
			if role, seen := f.started[p.Info.ID]; seen && role == p.Info.Role {
				return false
			}
			f.started[p.Info.ID] = p.Info.Role
		}
	}
	return true
}

// enqueueRelayEvent queues ev for the relay loop. When the queue is full it
// waits a little (the loop drains it in memory) and only then drops.
func enqueueRelayEvent(ctx context.Context, eventCh chan<- OpenCodeSSEEvent, ev OpenCodeSSEEvent) {
	select {
	case eventCh <- ev:
		return
	default:
	}
	t := time.NewTimer(relayFullWait)
	defer t.Stop()
	select {
	case eventCh <- ev:
	case <-ctx.Done():
	case <-t.C:
		log.Printf("relay: dropped event %s (queue full for %s)", ev.Payload.Type, relayFullWait)
	}
}

func parseDataOnlySSE(ctx context.Context, body io.ReadCloser, eventCh chan<- OpenCodeSSEEvent) {
	defer body.Close()
	var f relayFilter

	scanner := bufio.NewScanner(body)
	// A session.diff line carries whole file diffs; the default 64KB line
	// limit would end the stream ("token too long").
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
	var dataBuf strings.Builder

	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return
		default:
		}

		line := scanner.Text()

		if strings.HasPrefix(line, "data: ") {
			dataBuf.WriteString(strings.TrimPrefix(line, "data: "))
		} else if line == "" && dataBuf.Len() > 0 {
			var event OpenCodeSSEEvent
			if err := json.Unmarshal([]byte(dataBuf.String()), &event); err == nil && f.keep(event) {
				enqueueRelayEvent(ctx, eventCh, event)
			}
			dataBuf.Reset()
		} else if line == "" {
			dataBuf.Reset()
		}
	}

	if err := scanner.Err(); err != nil {
		if !strings.Contains(err.Error(), "context canceled") {
			log.Printf("relay: sse scanner error: %v", err)
		}
	}
}

func transformEvent(raw OpenCodeSSEEvent, sessionID string) *ChatClientEvent {
	payloadType := raw.Payload.Type
	if payloadType == "" {
		return nil
	}

	props := raw.Payload.Properties
	var propsMap map[string]interface{}
	if len(props) > 0 {
		json.Unmarshal(props, &propsMap)
	}

	evtSessionID := extractSessionID(propsMap)
	if evtSessionID == "" || evtSessionID != sessionID {
		if evtSessionID != "" {
			log.Printf("relay: dropped event %s (session mismatch: %s != %s)", payloadType, evtSessionID, sessionID)
		}
		return nil
	}

	switch payloadType {
	case "message.part.delta":
		return &ChatClientEvent{
			Type: "message_delta",
			Payload: map[string]interface{}{
				"message_id": extractString(propsMap, "messageID"),
				"part_id":    extractString(propsMap, "partID"),
				"content":    extractString(propsMap, "delta"),
			},
		}

	case "message.part.updated":
		partType := extractNestedString(propsMap, "part", "type")
		status := extractNestedString(propsMap, "part", "state", "status")

		if partType == "tool" && status == "pending" {
			toolName := extractNestedString(propsMap, "part", "tool")
			inputRaw := extractNestedRaw(propsMap, "part", "state", "input")
			return &ChatClientEvent{
				Type: "tool_start",
				Payload: map[string]interface{}{
					"call_id":   extractNestedString(propsMap, "part", "callID"),
					"tool_name": toolName,
					"tool_args": string(inputRaw),
				},
			}
		}

		if partType == "tool" && status == "completed" {
			startMs := extractNestedFloat(propsMap, "part", "time", "start")
			endMs := extractNestedFloat(propsMap, "part", "time", "end")
			var durationMs float64
			if startMs > 0 && endMs > 0 {
				durationMs = endMs - startMs
			}
			inputRaw := extractNestedRaw(propsMap, "part", "state", "input")
			payload := map[string]interface{}{
				"call_id":   extractNestedString(propsMap, "part", "callID"),
				"result":    extractNestedString(propsMap, "part", "state", "output"),
				"tool_args": string(inputRaw),
				"success":   true,
			}
			if durationMs > 0 {
				payload["duration_ms"] = durationMs
			}
			return &ChatClientEvent{
				Type:    "tool_complete",
				Payload: payload,
			}
		}

		if partType == "tool" && status == "running" {
			return &ChatClientEvent{
				Type: "tool_delta",
				Payload: map[string]interface{}{
					"call_id": extractNestedString(propsMap, "part", "callID"),
					"output":  extractNestedString(propsMap, "part", "state", "output"),
				},
			}
		}

		if partType == "step-finish" {
			return &ChatClientEvent{
				Type: "step_complete",
				Payload: map[string]interface{}{
					"reason": extractNestedString(propsMap, "part", "reason"),
				},
			}
		}

		return nil

	case "message.updated":
		return &ChatClientEvent{
			Type: "message_start",
			Payload: map[string]interface{}{
				"message_id": extractString(propsMap, "info", "id"),
				"role":       extractString(propsMap, "info", "role"),
			},
		}

	case "session.status":
		statusType := extractString(propsMap, "type")
		var clientType string
		var stateStr string
		if statusType == "busy" {
			clientType = "state_change"
			stateStr = "executing"
		} else {
			clientType = "state_change"
			stateStr = "idle"
		}
		return &ChatClientEvent{
			Type: clientType,
			Payload: map[string]interface{}{
				"state":     stateStr,
				"timestamp": time.Now().UTC().Format(time.RFC3339),
			},
		}

	case "session.error":
		return &ChatClientEvent{
			Type: "agent_warning",
			Payload: map[string]interface{}{
				"message": extractNestedString(propsMap, "error", "data"),
			},
		}

	default:
		log.Printf("relay: unknown event type %s (payload truncated)", truncatePayload(payloadType, 80))
		return nil
	}
}

func extractSessionID(props map[string]interface{}) string {
	if props == nil {
		return ""
	}
	if sid, ok := props["sessionID"].(string); ok && sid != "" {
		return sid
	}
	if part, ok := props["part"].(map[string]interface{}); ok {
		if sid, ok := part["sessionID"].(string); ok && sid != "" {
			return sid
		}
	}
	return ""
}

func extractString(props map[string]interface{}, keys ...string) string {
	if props == nil {
		return ""
	}
	current := props
	for i, key := range keys {
		if i == len(keys)-1 {
			if v, ok := current[key].(string); ok {
				return v
			}
			return ""
		}
		if next, ok := current[key].(map[string]interface{}); ok {
			current = next
		} else {
			return ""
		}
	}
	return ""
}

func extractNestedString(props map[string]interface{}, keys ...string) string {
	if props == nil || len(keys) == 0 {
		return ""
	}
	current := props
	for i, key := range keys {
		if i == len(keys)-1 {
			if v, ok := current[key].(string); ok {
				return v
			}
			return ""
		}
		if next, ok := current[key].(map[string]interface{}); ok {
			current = next
		} else {
			return ""
		}
	}
	return ""
}

func extractNestedRaw(props map[string]interface{}, keys ...string) json.RawMessage {
	if props == nil || len(keys) == 0 {
		return nil
	}
	current := props
	for i, key := range keys {
		if i == len(keys)-1 {
			b, _ := json.Marshal(current[key])
			return b
		}
		if next, ok := current[key].(map[string]interface{}); ok {
			current = next
		} else {
			return nil
		}
	}
	return nil
}

func extractNestedFloat(props map[string]interface{}, keys ...string) float64 {
	if props == nil || len(keys) == 0 {
		return 0
	}
	current := props
	for i, key := range keys {
		if i == len(keys)-1 {
			switch v := current[key].(type) {
			case float64:
				return v
			case int:
				return float64(v)
			case int64:
				return float64(v)
			}
			return 0
		}
		if next, ok := current[key].(map[string]interface{}); ok {
			current = next
		} else {
			return 0
		}
	}
	return 0
}

func truncatePayload(payloadType string, maxLen int) string {
	if len(payloadType) > maxLen {
		return payloadType[:maxLen] + "..."
	}
	return payloadType
}
