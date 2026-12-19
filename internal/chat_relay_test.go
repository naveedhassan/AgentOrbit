package internal

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func sseLine(typ, props string) string {
	return fmt.Sprintf("data: {\"payload\":{\"type\":%q,\"properties\":%s}}\n\n", typ, props)
}

// OpenCode 1.19 sends bursts of sync and session.diff events (and repeats
// message.updated) that used to fill the relay's 64-slot queue, so chat
// events were dropped ("relay: dropped event ... (channel full)"). Those are
// now dropped as they are read; the chat's events all get through even when
// nobody drains the queue during the burst.
func TestRelayParserKeepsChatEventsThroughNoiseBursts(t *testing.T) {
	var in strings.Builder
	for i := 0; i < 5000; i++ {
		in.WriteString(sseLine("sync", `{"x":1}`))
		in.WriteString(sseLine("session.diff", `{"sessionID":"s","diff":[]}`))
		in.WriteString(sseLine("message.updated", `{"sessionID":"s","info":{"id":"m1","role":"assistant"}}`))
	}
	want := 0
	for i := 0; i < relayQueueSize-2; i++ {
		in.WriteString(sseLine("message.part.delta", fmt.Sprintf(`{"sessionID":"s","messageID":"m1","partID":"p","delta":"%d"}`, i)))
		want++
	}
	in.WriteString(sseLine("session.status", `{"sessionID":"s","type":"idle"}`))
	want++

	ch := make(chan OpenCodeSSEEvent, relayQueueSize)
	done := make(chan struct{})
	go func() {
		parseDataOnlySSE(context.Background(), io.NopCloser(strings.NewReader(in.String())), ch)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the parser blocked")
	}
	close(ch)
	got := map[string]int{}
	for ev := range ch {
		got[ev.Payload.Type]++
	}
	if got["sync"] != 0 || got["session.diff"] != 0 {
		t.Errorf("noise was queued: %v", got)
	}
	if got["message.updated"] != 1 {
		t.Errorf("message.updated not coalesced: %d", got["message.updated"])
	}
	if got["message.part.delta"]+got["session.status"] != want {
		t.Errorf("chat events = %v, want %d", got, want)
	}
}

// A full queue makes the reader wait briefly for the loop instead of
// dropping a chat event at once.
func TestRelayEnqueueWaitsForRoom(t *testing.T) {
	ch := make(chan OpenCodeSSEEvent, 1)
	ch <- OpenCodeSSEEvent{}
	go func() { time.Sleep(50 * time.Millisecond); <-ch }()
	ev := OpenCodeSSEEvent{Payload: OpenCodePayload{Type: "message.part.delta"}}
	enqueueRelayEvent(context.Background(), ch, ev)
	select {
	case got := <-ch:
		if got.Payload.Type != "message.part.delta" {
			t.Fatalf("got %+v", got)
		}
	default:
		t.Fatal("event dropped although room appeared")
	}
	// Still full past the wait: dropped, the reader moves on.
	old := relayFullWait
	relayFullWait = 20 * time.Millisecond
	defer func() { relayFullWait = old }()
	ch <- OpenCodeSSEEvent{}
	start := time.Now()
	enqueueRelayEvent(context.Background(), ch, ev)
	if time.Since(start) > time.Second {
		t.Error("the reader waited too long")
	}
}

// A message.updated whose role changes is still forwarded.
func TestRelayFilterForwardsRoleChange(t *testing.T) {
	var f relayFilter
	mk := func(role string) OpenCodeSSEEvent {
		return OpenCodeSSEEvent{Payload: OpenCodePayload{Type: "message.updated", Properties: []byte(`{"info":{"id":"m","role":"` + role + `"}}`)}}
	}
	if !f.keep(mk("user")) || f.keep(mk("user")) || !f.keep(mk("assistant")) {
		t.Error("coalescing")
	}
}

// A session.diff line larger than bufio's default 64KB no longer ends the stream.
func TestRelayParserSurvivesHugeLines(t *testing.T) {
	big := sseLine("session.diff", `{"sessionID":"s","diff":"`+strings.Repeat("x", 200*1024)+`"}`)
	in := big + sseLine("session.status", `{"sessionID":"s","type":"busy"}`)
	ch := make(chan OpenCodeSSEEvent, 4)
	parseDataOnlySSE(context.Background(), io.NopCloser(strings.NewReader(in)), ch)
	if len(ch) != 1 {
		t.Fatalf("events after a huge line = %d, want 1", len(ch))
	}
}
