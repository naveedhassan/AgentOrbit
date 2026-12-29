package internal

import (
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"time"
)

// draftInterval is the least time between two drafts sent to open chats while
// the lead's text streams in. Tests set it to 0 to see every delta.
var draftInterval = 120 * time.Millisecond

// reasoningPara matches a paragraph where the model talks about the user in the
// third person ("The user wants me to...", "The user's asking..."): its
// thinking, not something said to the user.
var reasoningPara = regexp.MustCompile(`(?i)^\s*the user(\s|'s|\x{2019}s|:)`)

// cleanNarration drops leading paragraphs that are the model's reasoning, which
// some models write into ordinary text parts. When nothing else is left, the
// final text keeps its last paragraph (something must be shown) and a draft
// shows nothing yet.
func cleanNarration(text string, final bool) string {
	paras := strings.Split(strings.TrimSpace(text), "\n\n")
	i := 0
	for i < len(paras)-1 && reasoningPara.MatchString(paras[i]) {
		i++
	}
	kept := strings.TrimSpace(strings.Join(paras[i:], "\n\n"))
	if !final && reasoningPara.MatchString(kept) {
		return "" // still only reasoning; wait for the paragraph that follows
	}
	return kept
}

// leadNarrator returns the event hook that writes a lead's text into the
// activity feed while its turn runs, so the chat shows what the orchestrator
// says as it says it instead of one block when the turn ends. Workers return
// nil: their progress reaches the chat through report_status.
func (w *WorkstreamManager) leadNarrator(execID string) func(typ, props string) {
	role, wsID := w.store.ExecutionRoleWorkstream(execID)
	if role != RoleLead || wsID == "" {
		return nil
	}
	n := &narration{w: w, wsID: wsID, execID: execID, types: map[string]string{}, roles: map[string]string{}, done: map[string]bool{}, texts: map[string]string{}}
	return n.onEvent
}

// narration follows one turn's OpenCode events. A text part is written once,
// when it finishes; whatever is still open when the turn goes idle is flushed.
type narration struct {
	w      *WorkstreamManager
	wsID   string
	execID string

	mu    sync.Mutex
	types map[string]string // part id -> part type
	roles map[string]string // message id -> role
	done  map[string]bool   // part ids already written
	order []string          // open part ids, oldest first
	texts map[string]string // open part id -> latest text

	lastDraft time.Time
	timer     *time.Timer // a trailing draft, waiting out draftInterval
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
		n.mu.Lock()
		n.types[p.Part.ID] = p.Part.Type
		n.mu.Unlock()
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
	case "message.part.delta":
		var p struct {
			MessageID string `json:"messageID"`
			PartID    string `json:"partID"`
			Field     string `json:"field"`
			Delta     string `json:"delta"`
		}
		if json.Unmarshal([]byte(props), &p) != nil || p.PartID == "" || p.Delta == "" {
			return
		}
		n.mu.Lock()
		if n.types[p.PartID] != "text" || (p.Field != "" && p.Field != "text") ||
			n.roles[p.MessageID] != "assistant" || n.done[p.PartID] {
			n.mu.Unlock()
			return
		}
		if _, open := n.texts[p.PartID]; !open {
			n.order = append(n.order, p.PartID)
		}
		n.texts[p.PartID] += p.Delta
		n.mu.Unlock()
		n.draft(p.PartID)
	case "session.idle":
		n.flush()
	}
}

// draft sends the part's text so far to open chats, at most once per
// draftInterval; a delta that arrives inside the interval is sent when it ends.
func (n *narration) draft(partID string) {
	n.mu.Lock()
	wait := draftInterval - time.Since(n.lastDraft)
	if wait > 0 {
		if n.timer == nil {
			n.timer = time.AfterFunc(wait, func() { n.draft(partID) })
		}
		n.mu.Unlock()
		return
	}
	n.timer = nil
	n.lastDraft = time.Now()
	text := cleanNarration(n.texts[partID], false)
	stale := n.done[partID]
	n.mu.Unlock()
	if text != "" && !stale {
		n.w.publishDraft(n.wsID, partID, text)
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
	if n.timer != nil {
		n.timer.Stop()
		n.timer = nil
	}
	n.mu.Unlock()
	if text != "" {
		n.w.recordLeadText(n.wsID, n.execID, text, false)
	}
	n.w.publishDraft(n.wsID, partID, "") // the finished message replaces the draft
}
