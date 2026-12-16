package internal

import (
	"encoding/json"
	"strings"
	"testing"
)

func resumeLog(t *testing.T) json.RawMessage {
	t.Helper()
	b, err := json.Marshal([]ChatMessage{
		{Role: "user", Content: "Workstream: demo\nGoal: write the word to word.txt"},
		{Role: "assistant", Content: "I will ask first."},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestWorkstreamResumeKeepsTheAssignmentAndSaysContinue(t *testing.T) {
	w := newWSEnv(t)
	ex := w.newExec(t, RoleLead, StateExecuting)
	w.store.SetExecutionWorkstream(ex.ID, "ws-1", RoleLead, "")
	ex.ChatLog = resumeLog(t)

	p := w.o.continuationPrompt(ex, "The user's answer: yes")
	for _, want := range []string{"Goal: write the word to word.txt", "I will ask first.", "The user's answer: yes", "Continue the assignment"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q:\n%s", want, p)
		}
	}
	for _, bad := range []string{"already done", "Do NOT re-execute"} {
		if strings.Contains(p, bad) {
			t.Errorf("workstream prompt still says %q", bad)
		}
	}
}

func TestChatFollowUpStillMasksTheOriginalTask(t *testing.T) {
	e := newTestEnv(t)
	ex := e.newExec(t, "auto", StateCompleted)
	ex.ChatLog = resumeLog(t)
	p := e.o.continuationPrompt(ex, "and now?")
	if !strings.Contains(p, "already done") || strings.Contains(p, "Goal: write the word") {
		t.Errorf("chat follow-up changed:\n%s", p)
	}
}
