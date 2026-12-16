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
