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
