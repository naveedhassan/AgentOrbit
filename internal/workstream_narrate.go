package internal

import (
	"encoding/json"
	"strings"
	"sync"
)

// leadNarrator returns the event hook that writes a lead's text into the
// activity feed while its turn runs, so the chat shows what the orchestrator
// says as it says it instead of one block when the turn ends. Workers return
// nil: their progress reaches the chat through report_status.
func (w *WorkstreamManager) leadNarrator(execID string) func(typ, props string) {
	role, wsID := w.store.ExecutionRoleWorkstream(execID)
	if role != RoleLead || wsID == "" {
		return nil
	}
	n := &narration{w: w, wsID: wsID, execID: execID, roles: map[string]string{}, done: map[string]bool{}, texts: map[string]string{}}
	return n.onEvent
}

// narration follows one turn's OpenCode events. A text part is written once,
// when it finishes; whatever is still open when the turn goes idle is flushed.
type narration struct {
	w      *WorkstreamManager
	wsID   string
	execID string

	mu    sync.Mutex
	roles map[string]string // message id -> role
	done  map[string]bool   // part ids already written
	order []string          // open part ids, oldest first
	texts map[string]string // open part id -> latest text
}

func (n *narration) onEvent(typ, props string) {
	switch typ {
	case "message.updated":
		var p struct {
			Info struct{ ID, Role string } `json:"info"`
		}
		if json.Unmarshal([]byte(props), &p) == nil && p.Info.ID != "" {
			n.mu.Lock()
			n.roles[p.Info.ID] = p.Info.Role
			n.mu.Unlock()
		}
	case "message.part.updated":
		var p struct {
			Part struct {
				ID        string `json:"id"`
				MessageID string `json:"messageID"`
				Type      string `json:"type"`
				Text      string `json:"text"`
				Time      struct {
					End float64 `json:"end"`
				} `json:"time"`
			} `json:"part"`
		}
		if json.Unmarshal([]byte(props), &p) != nil || p.Part.ID == "" {
			return
		}
		if p.Part.Type == "step-finish" {
			n.flush()
			return
		}
		if p.Part.Type != "text" {
			return
		}
		n.mu.Lock()
		if n.roles[p.Part.MessageID] != "assistant" || n.done[p.Part.ID] {
			n.mu.Unlock()
			return
		}
		if _, open := n.texts[p.Part.ID]; !open {
			n.order = append(n.order, p.Part.ID)
		}
		n.texts[p.Part.ID] = p.Part.Text
		finished := p.Part.Time.End > 0
		n.mu.Unlock()
		if finished {
			n.emit(p.Part.ID)
		}
	case "session.idle":
		n.flush()
	}
}

// flush writes every part still open, in the order they started.
func (n *narration) flush() {
	n.mu.Lock()
	ids := append([]string(nil), n.order...)
	n.mu.Unlock()
	for _, id := range ids {
		n.emit(id)
	}
}

// emit writes one part to the feed, once.
func (n *narration) emit(partID string) {
	n.mu.Lock()
	text := strings.TrimSpace(n.texts[partID])
	if n.done[partID] {
		n.mu.Unlock()
		return
	}
	n.done[partID] = true
	delete(n.texts, partID)
	for i, id := range n.order {
		if id == partID {
			n.order = append(n.order[:i], n.order[i+1:]...)
			break
		}
	}
	n.mu.Unlock()
	if text == "" {
		return
	}
	n.w.recordLeadText(n.wsID, n.execID, text, false)
}
