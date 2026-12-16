package internal

import (
	"testing"
	"time"
)

// Docker reuses container IPs. A stopped sandbox row that still holds an IP
// must not shadow the newer sandbox that now owns it, or the proxies check
// the wrong sandbox's token.
func TestGetSandboxByContainerIPPrefersNewestRunning(t *testing.T) {
	s := newTestStore(t)
	now := time.Now().UTC()
	old := &Sandbox{ID: "old-stopped", Subdomain: "old", ContainerIP: "172.25.0.6", TemplateID: "lead", Password: "p-old", Status: "stopped", LastActive: now, CreatedAt: now.Add(-time.Hour)}
	cur := &Sandbox{ID: "new-running", Subdomain: "new", ContainerIP: "172.25.0.6", TemplateID: "worker", Password: "p-new", Status: "running", LastActive: now, CreatedAt: now}
	for _, sb := range []*Sandbox{old, cur} {
		if err := s.CreateSandbox(sb); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.GetSandboxByContainerIP("172.25.0.6")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "new-running" {
		t.Fatalf("resolved %s, want new-running", got.ID)
	}
}

// A second continuation of the same execution reuses the sc-<id> container
// name and subdomain. The insert must succeed and the new sandbox must be the
// one its IP resolves to, not a stale row from the earlier continuation.
func TestCreateSandboxRetiresEarlierRowOfSameContinuation(t *testing.T) {
	s := newTestStore(t)
	now := time.Now().UTC()
	first := &Sandbox{ID: "first", Subdomain: "scx-abc", ContainerID: "sc-abc", ContainerIP: "172.25.0.6", TemplateID: "lead", Password: "p1", Status: "running", LastActive: now, CreatedAt: now.Add(-time.Minute)}
	second := &Sandbox{ID: "second", Subdomain: "scx-abc", ContainerID: "sc-abc", ContainerIP: "172.25.0.4", TemplateID: "lead", Password: "p2", Status: "running", LastActive: now, CreatedAt: now}
	if err := s.CreateSandbox(first); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSandbox(second); err != nil {
		t.Fatalf("second continuation insert: %v", err)
	}
	got, err := s.GetSandboxByContainerIP("172.25.0.4")
	if err != nil || got.ID != "second" || got.Password != "p2" {
		t.Fatalf("resolved %+v err=%v", got, err)
	}
	if old, err := s.GetSandboxByContainerIP("172.25.0.6"); err == nil && old != nil {
		t.Errorf("retired row still resolves by IP: %+v", old)
	}
}
