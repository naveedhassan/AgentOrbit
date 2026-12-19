package internal

import (
	"errors"
	"fmt"
	"log"
	"strings"

	"agentorbit/internal/factory"
)

// A workstream whose lead execution ends failed (or dead-lettered) can do
// nothing more: the lead is what wakes on events. The workstream is marked
// failed, the reason goes to its chat as a lead_failed card, and Retry starts
// a new lead, optionally on a newer published version of the factory.

// WorkstreamFailed: the lead failed; Retry starts a new one.
const WorkstreamFailed = "failed"

// ActivityLeadFailed names the activity row behind the chat's failure card.
const ActivityLeadFailed = "lead_failed"

// NotifyLeadFailed is the notification sent when the lead fails.
const NotifyLeadFailed = "lead_failed"

// ErrNotFailed: Retry was asked of a workstream whose lead has not failed.
var ErrNotFailed = errors.New("the workstream's lead has not failed")

// onLeadFailed marks the workstream failed and explains why in its chat.
func (w *WorkstreamManager) onLeadFailed(wsID string, ex *Execution) {
	ws, err := w.store.GetWorkstream(wsID)
	if err != nil || ws == nil || ws.LeadExecutionID != ex.ID {
		return // a lead that a retry has already replaced
	}
	if ws.State == WorkstreamArchived || ws.State == WorkstreamFailed {
		return
	}
	text := w.leadFailureText(ws, ex)
	if err := w.store.UpdateWorkstreamState(wsID, WorkstreamFailed); err != nil {
		log.Printf("workstream %s: mark failed: %v", wsID, err)
		return
	}
	if _, err := w.store.InsertActivity(Activity{WorkstreamID: wsID, ExecutionID: ex.ID, Role: RoleLead,
		Kind: ActivityEvent, Name: ActivityLeadFailed, Summary: text, CreatedAt: w.clock.Now()}); err != nil {
		log.Printf("workstream %s: record lead failure: %v", wsID, err)
	}
	w.publish(wsID, WorkstreamChange{Kind: "workstream", ID: wsID})
	w.publish(wsID, WorkstreamChange{Kind: "activity"})
	w.notify(wsID, NotifyLeadFailed, "Lead failed", text, ex.ID)
}

// leadFailureText says whether the lead failed to start or while working,
// on which runner and image, and the execution's error.
func (w *WorkstreamManager) leadFailureText(ws *Workstream, ex *Execution) string {
	// No agent session yet: it failed while its sandbox was starting
	// (image, bootstrap, setup or readiness), before any work.
	what := "The lead failed"
	if ex.SessionID == "" && ex.SessionPath == "" {
		what = "The lead couldn't start"
	}
	if r := w.leadRunner(ws); r != nil {
		img := r.Image
		if img == "" {
			img = "the default sandbox image"
		}
		what += fmt.Sprintf(" (runner %s, image %s)", r.Name, img)
	}
	reason := strings.TrimSpace(ex.Error)
	if reason == "" {
		reason = "no error was recorded (state " + string(ex.State) + ")"
	}
	return truncateActivity(what + ": " + reason)
}

// leadRunner is the pinned factory's foreman runner (nil: default sandbox
// or an unpinned workstream).
func (w *WorkstreamManager) leadRunner(ws *Workstream) *factory.CompiledRunner {
	if ws.FactoryVersionID == "" || w.factories == nil {
		return nil
	}
	c, err := w.compiledFor(ws)
	if err != nil || c == nil {
		return nil
	}
	if fw := c.Workers[c.Foreman]; fw != nil {
		return fw.Runner
	}
	return nil
}

// FactoryVersionRef names a factory version for the UI.
type FactoryVersionRef struct {
	ID string `json:"id"`
	N  int    `json:"n"`
}

// PinnedAndNewer returns the workstream's pinned version and the factory's
// published version when that is newer (nil otherwise).
func (w *WorkstreamManager) PinnedAndNewer(ws *Workstream) (pinned, newer *FactoryVersionRef) {
	if ws.FactoryVersionID == "" || w.factories == nil {
		return nil, nil
	}
	st := w.factories.Store()
	v, err := st.GetVersion(ws.FactoryVersionID)
	if err != nil {
		return nil, nil
	}
	pinned = &FactoryVersionRef{ID: v.ID, N: v.N}
	_, pub, err := st.Published(v.FactoryID)
	if err == nil && pub != nil && pub.ID != v.ID && pub.N > v.N {
		newer = &FactoryVersionRef{ID: pub.ID, N: pub.N}
	}
	return pinned, newer
}

// RetryLead starts a new lead for a failed workstream. A non-empty versionID
// re-pins the workstream first; it must be the factory's current published
// version.
func (w *WorkstreamManager) RetryLead(wsID, versionID string) (*Workstream, error) {
	ws, err := w.store.GetWorkstream(wsID)
	if err != nil {
		return nil, err
	}
	if ws.State != WorkstreamFailed {
		return nil, ErrNotFailed
	}
	pinned, newer := w.PinnedAndNewer(ws)
	from := ""
	if versionID != "" && (pinned == nil || versionID != pinned.ID) {
		if newer == nil || versionID != newer.ID {
			return nil, fmt.Errorf("%w: factory_version_id must be the factory's current published version", ErrInvalidWorkstream)
		}
		if pinned != nil {
			from = fmt.Sprintf(" (factory v%d -> v%d)", pinned.N, newer.N)
		}
	}
	// Claim the retry: only one caller moves failed -> active.
	ok, err := w.store.SwapWorkstreamState(wsID, WorkstreamFailed, WorkstreamActive)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotFailed
	}
	if from != "" {
		if err := w.store.SetWorkstreamFactoryVersion(wsID, versionID); err != nil {
			w.store.UpdateWorkstreamState(wsID, WorkstreamFailed)
			return nil, err
		}
		ws.FactoryVersionID = versionID
	}
	ws.State = WorkstreamActive
	if err := w.startLead(ws); err != nil {
		w.store.UpdateWorkstreamState(wsID, WorkstreamFailed)
		w.publish(wsID, WorkstreamChange{Kind: "workstream", ID: wsID})
		return nil, err
	}
	w.store.InsertActivity(Activity{WorkstreamID: wsID, ExecutionID: ws.LeadExecutionID, Role: "human",
		Kind: ActivityStateChange, Name: "retry_lead", Summary: "Retrying the lead" + from, CreatedAt: w.clock.Now()})
	w.publish(wsID, WorkstreamChange{Kind: "workstream", ID: wsID})
	w.publish(wsID, WorkstreamChange{Kind: "activity"})
	return w.store.GetWorkstream(wsID)
}

// SwapWorkstreamState sets the state to `to` only if it is `from`.
func (s *Store) SwapWorkstreamState(id, from, to string) (bool, error) {
	res, err := s.db.Exec(`UPDATE workstreams SET state = ?, updated_at = ? WHERE id = ? AND state = ?`,
		to, now().Format(timeFormat), id, from)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// SetWorkstreamFactoryVersion re-pins the workstream.
func (s *Store) SetWorkstreamFactoryVersion(id, versionID string) error {
	_, err := s.db.Exec(`UPDATE workstreams SET factory_version_id = ?, updated_at = ? WHERE id = ?`,
		versionID, now().Format(timeFormat), id)
	return err
}
