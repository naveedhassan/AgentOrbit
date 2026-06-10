package internal

import (
	"log"
	"sync"
	"time"
)

type SSEBroker struct {
	mu          sync.RWMutex
	subscribers map[string]map[chan ExecutionState]struct{}
}

func NewSSEBroker() *SSEBroker {
	return &SSEBroker{
		subscribers: make(map[string]map[chan ExecutionState]struct{}),
	}
}

func (b *SSEBroker) Subscribe(executionID string) chan ExecutionState {
	ch := make(chan ExecutionState, 1)
	b.mu.Lock()
	if b.subscribers[executionID] == nil {
		b.subscribers[executionID] = make(map[chan ExecutionState]struct{})
	}
	b.subscribers[executionID][ch] = struct{}{}
	b.mu.Unlock()
	return ch
}

func (b *SSEBroker) Unsubscribe(executionID string, ch chan ExecutionState) {
	b.mu.Lock()
	if subs, ok := b.subscribers[executionID]; ok {
		delete(subs, ch)
		if len(subs) == 0 {
			delete(b.subscribers, executionID)
		}
	}
	b.mu.Unlock()
}

func (b *SSEBroker) Publish(executionID string, state ExecutionState) {
	b.mu.RLock()
	subs := b.subscribers[executionID]
	b.mu.RUnlock()
	for ch := range subs {
		select {
		case ch <- state:
		default:
		}
	}
}

func (b *SSEBroker) CleanupStaleSubscribers() {
	b.mu.Lock()
	for id, subs := range b.subscribers {
		if len(subs) == 0 {
			delete(b.subscribers, id)
		}
	}
	b.mu.Unlock()
}

func (b *SSEBroker) StartCleanupLoop() {
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			b.CleanupStaleSubscribers()
			log.Println("sse broker: cleaned stale subscribers")
		}
	}()
}
