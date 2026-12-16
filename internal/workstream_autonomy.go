package internal

import (
	"errors"
	"strings"
)

// EventAgentQuestion is a worker's ask_lead question that the lead answers
// (medium and high autonomy). At low autonomy it goes to the human instead.
const EventAgentQuestion = "agent_question"

// autonomyGuidance is the text injected into the lead's prompt for a level.
func autonomyGuidance(level string) string {
	switch level {
	case AutonomyHigh:
		return "Autonomy: high. Answer workers' routine questions yourself (they reach you as agent_question; reply with message_agent). Use ask_user only for real decisions that change scope, cost or direction. PRs that are approved, green and small may be merged automatically."
	case AutonomyMedium:
		return "Autonomy: medium. Answer workers' routine questions yourself (they reach you as agent_question; reply with message_agent). Use ask_user only for real decisions that change scope, cost or direction. The user approves merges."
	default:
		return "Autonomy: low. Workers' questions go to the user directly; the user approves merges and anything that changes scope. Use ask_user whenever you are unsure what the user wants."
	}
}

// AutoMergeEligible reports whether the workstream's autonomy allows merging
// without a human click. The auto_merge switch must also be on (the tracker
// checks it); approval, checks and size are checked per PR.
func AutoMergeEligible(st WorkstreamSettings) bool { return st.Autonomy == AutonomyHigh }

// AskLead is the ask_lead tool. Low autonomy: the question goes to the human
// like ask_user. Medium and high: it is an agent_question event for the lead.
// It reports which route was taken.
func (w *WorkstreamManager) AskLead(wsID, execID, taskID, question string) (route string, err error) {
	question = strings.TrimSpace(question)
	if question == "" {
		return "", errors.New("question is required")
	}
	st, err := w.store.GetSettings(wsID)
	if err != nil {
		return "", err
	}
	if st.Autonomy == AutonomyMedium || st.Autonomy == AutonomyHigh {
		err = w.onEvent(wsID, EventAgentQuestion, eventPayload{ExecutionID: execID, TaskID: taskID, Summary: question})
		return "lead", err
	}
	return "user", w.askHuman(wsID, execID, question, NotifyAskLead)
}
