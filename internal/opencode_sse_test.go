package internal

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

func runSSE(t *testing.T, stream string) (chan *PermissionEvent, chan struct{}) {
	t.Helper()
	gate := make(chan *PermissionEvent, 1)
	idle := make(chan struct{}, 1)
	c := NewOpenCodeClient("x")
	c.readSSEEvents(context.Background(), io.NopCloser(strings.NewReader(stream)), gate, idle, nil)
	return gate, idle
}

func TestSSEJSONOnlyIdleEvent(t *testing.T) {
	_, idle := runSSE(t, "data: {\"payload\":{\"id\":\"e1\",\"type\":\"session.idle\",\"properties\":{\"sessionID\":\"s\"}}}\n\n")
	select {
	case <-idle:
	case <-time.After(time.Second):
		t.Fatal("session.idle inside the JSON payload was not recognised")
	}
}

func TestSSEJSONOnlyPermissionEvent(t *testing.T) {
	gate, _ := runSSE(t, "data: {\"payload\":{\"type\":\"permission.updated\",\"properties\":{\"id\":\"p1\",\"title\":\"run ls\",\"sessionID\":\"s1\"}}}\n\n")
	select {
	case ev := <-gate:
		if ev.ID != "p1" || ev.Title != "run ls" || ev.SessionID != "s1" {
			t.Errorf("event = %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("permission event inside the JSON payload was not recognised")
	}
}

func TestSSELegacyEventLineStillWorks(t *testing.T) {
	_, idle := runSSE(t, "event: session.idle\ndata: {}\n\n")
	select {
	case <-idle:
	case <-time.After(time.Second):
		t.Fatal("legacy event: line form broke")
	}
}

func TestSSEUnknownJSONIgnored(t *testing.T) {
	gate, idle := runSSE(t, "data: {\"payload\":{\"type\":\"server.connected\",\"properties\":{}}}\n\ndata: not json\n\n")
	if len(gate) != 0 || len(idle) != 0 {
		t.Error("unrelated events must not fire gate or idle")
	}
}

// Shape of a permission.asked event from OpenCode 1.19.6, captured from a
// sandbox: the tool is "permission", the command is in metadata.
func TestPermissionAskedFromOpenCode119FillsToolAndTitle(t *testing.T) {
	data := `{"payload":{"type":"permission.asked","properties":{"id":"per_1","sessionID":"ses_1","permission":"bash","patterns":["echo hi > /tmp/x"],"metadata":{"command":"echo hi > /tmp/x"},"always":["echo *"],"tool":{"messageID":"msg_1","callID":"c1"}}}}`
	gate, _ := runSSE(t, "data: "+data+"\n\n")
	select {
	case ev := <-gate:
		if ev.ToolType != "bash" || ev.Title != "echo hi > /tmp/x" || ev.SessionID != "ses_1" {
			t.Errorf("gate = %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("no gate event")
	}
}

func TestSSEEventHookSeesEveryTypedEvent(t *testing.T) {
	var got []string
	ctx := withEventHook(context.Background(), func(typ, props string) { got = append(got, typ+" "+props) })
	stream := "data: {\"payload\":{\"type\":\"message.updated\",\"properties\":{\"info\":{\"id\":\"m1\",\"role\":\"assistant\"}}}}\n\n" +
		"event: session.idle\ndata: {}\n\n" +
		"data: not json\n\n"
	c := NewOpenCodeClient("x")
	c.readSSEEvents(ctx, io.NopCloser(strings.NewReader(stream)), make(chan *PermissionEvent, 1), make(chan struct{}, 1), nil)
	if len(got) != 2 || !strings.HasPrefix(got[0], "message.updated {") || got[1] != "session.idle {}" {
		t.Fatalf("hook saw %q", got)
	}
}
