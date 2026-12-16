package internal

import (
	"testing"
	"time"
)

func TestBackoffDuration(t *testing.T) {
	cfg := &Config{
		InitialBackoff:    5 * time.Second,
		MaxBackoff:        5 * time.Minute,
		BackoffMultiplier: 3.0,
	}
	o := &Orchestrator{cfg: cfg}

	tests := []struct {
		attempt  int
		expected time.Duration
	}{
		{1, 5 * time.Second},
		{2, 15 * time.Second},
		{3, 45 * time.Second},
		{4, 135 * time.Second},
		{5, 300 * time.Second},
		{6, 300 * time.Second},
	}

	for _, tt := range tests {
		got := o.backoffDuration(tt.attempt)
		if got != tt.expected {
			t.Errorf("attempt %d: expected %v, got %v", tt.attempt, tt.expected, got)
		}
	}
}

func TestIsRetryable(t *testing.T) {
	tests := []struct {
		err       string
		retryable bool
	}{
		{"docker: connection refused", true},
		{"docker: image not found", true},
		{"connection refused", true},
		{"context deadline exceeded", true},
		{"timeout", true},
		{"invalid template: explorer", false},
		{"non-retryable: auth error", false},
		{"bad request", false},
	}

	for _, tt := range tests {
		err := &testError{msg: tt.err}
		got := isRetryable(err)
		if got != tt.retryable {
			t.Errorf("isRetryable(%q) = %v, want %v", tt.err, got, tt.retryable)
		}
	}
}

type testError struct {
	msg string
}

func (e *testError) Error() string {
	return e.msg
}

func TestTerminalStates(t *testing.T) {
	terminals := []ExecutionState{StateCompleted, StateFailed, StateRejected, StateDeadLetter}
	for _, s := range terminals {
		if !s.IsTerminal() {
			t.Errorf("%s should be terminal", s)
		}
	}

	nonTerminals := []ExecutionState{StateReceived, StateQueued, StateProvisioning, StateExecuting,
		StateAwaitingApproval, StateCollecting, StateDelivering, StateRetrying, StateTimedOut}
	for _, s := range nonTerminals {
		if s.IsTerminal() {
			t.Errorf("%s should not be terminal", s)
		}
	}
}
