package internal

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"golang.org/x/crypto/ssh"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// hostEnv has the local host (the testEnv's fakeRuntime) and one remote host
// "b" (its own fakeRuntime), both behind a HostRouter.
type hostEnv struct {
	*testEnv
	remote *fakeRuntime
	reg    *HostRegistry
	router *HostRouter
	sched  *HostScheduler
}

func newHostEnv(t *testing.T, remoteCap int) *hostEnv {
	t.Helper()
	e := newTestEnv(t)
	remote := newFakeRuntime()
	reg := NewHostRegistry(e.store, e.rt, func(h *Host) (ContainerRuntime, error) {
		if h.ID == "b" {
			return remote, nil
		}
		return nil, ErrHostNotFound
	})
	if err := e.store.CreateHost(&Host{ID: "b", Name: "box-b", Kind: HostKindDockerSSH, Endpoint: "ssh://u@10.0.0.5",
		Labels: map[string]string{"gpu": "yes"}, Capacity: remoteCap, Status: HostActive, CreatedAt: now(),
		Options: HostOptions{BindIP: "10.0.0.5"}}); err != nil {
		t.Fatal(err)
	}
	router := NewHostRouter(reg, e.store)
	e.o.manager = router
	return &hostEnv{testEnv: e, remote: remote, reg: reg, router: router, sched: NewHostScheduler(e.store)}
}

func (h *hostEnv) setLocalCap(t *testing.T, n int) {
	t.Helper()
	if _, err := h.store.db.Exec(`UPDATE hosts SET capacity = ? WHERE id = 'local'`, n); err != nil {
		t.Fatal(err)
	}
}

func TestSchedulePlacesByFreeCapacity(t *testing.T) {
	h := newHostEnv(t, 2)
	h.setLocalCap(t, 1)
	var got []string
	for i := 0; i < 4; i++ {
		ex := h.newExec(t, "auto", StateQueued)
		id, ok, err := h.sched.Ensure(ex.ID, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			got = append(got, "wait")
			continue
		}
		got = append(got, id)
		if h.store.ExecutionHost(ex.ID) != id {
			t.Fatalf("placement of %s not persisted", ex.ID)
		}
	}
	// b has 2 free, local 1: b, then both have 1 and the tie goes local, then b; then full.
	if want := "b,local,b,wait"; strings.Join(got, ",") != want {
		t.Fatalf("placements = %v, want %s", got, want)
	}
}

func TestScheduleLabelsAndStatus(t *testing.T) {
	h := newHostEnv(t, 5)
	ex := h.newExec(t, "auto", StateQueued)
	id, ok, _ := h.sched.Ensure(ex.ID, map[string]string{"gpu": "yes"}, false)
	if !ok || id != "b" {
		t.Fatalf("gpu placement = %q %v", id, ok)
	}
	ex2 := h.newExec(t, "auto", StateQueued)
	if _, err := h.sched.Choose(map[string]string{"gpu": "no"}, false); err != ErrNoMatchingHost {
		t.Fatalf("mismatched label: %v", err)
	}
	if _, ok, _ := h.sched.Ensure(ex2.ID, map[string]string{"zone": "x"}, false); ok {
		t.Fatal("placed on a host with no matching label")
	}
	// A draining or offline host takes no new work.
	h.store.SetHostStatus("b", HostDraining)
	if id, err := h.sched.Choose(map[string]string{"gpu": "yes"}, false); err == nil {
		t.Fatalf("placed on draining host %s", id)
	}
	// Pooled templates stay local.
	h.store.SetHostStatus("b", HostActive)
	if id, _ := h.sched.Choose(nil, true); id != LocalHostID {
		t.Fatalf("localOnly placed on %s", id)
	}
}

func TestScheduleGlobalLimitAndQueue(t *testing.T) {
	h := newHostEnv(t, 5)
	h.store.SetHostSetting(settingGlobalLimit, "2")
	ex := &Executor{store: h.store, templates: h.tmpls, hosts: h.sched, orchestrator: h.o, cfg: h.cfg}

	a, b, c := h.newExec(t, "auto", StateQueued), h.newExec(t, "auto", StateQueued), h.newExec(t, "auto", StateQueued)
	if !ex.placeOnHost(a) || !ex.placeOnHost(b) {
		t.Fatal("first two should be placed")
	}
	if ex.placeOnHost(c) {
		t.Fatal("third exceeds the global limit and must wait")
	}
	if got := h.store.ExecutionHost(c.ID); got != "" {
		t.Fatalf("waiting execution has host %q", got)
	}

	svc := NewHostService(h.store, nil, h.reg, h.sched)
	q, err := svc.Queue()
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Items) != 1 || q.Items[0].ExecutionID != c.ID || q.GlobalLimit != 2 || q.InUse != 2 ||
		!strings.Contains(q.Items[0].Reason, "global limit") {
		t.Fatalf("queue = %+v", q)
	}

	// One finishes: the slot frees and the waiting execution is placed.
	h.setState(t, a, StateCompleted, nil)
	if !ex.placeOnHost(c) {
		t.Fatal("c should be placed once a slot is free")
	}
	if q, _ := svc.Queue(); len(q.Items) != 0 {
		t.Fatalf("queue not empty: %+v", q.Items)
	}
}

func TestScheduleStickyAndReleasedWhenHostGone(t *testing.T) {
	h := newHostEnv(t, 5)
	ex := h.newExec(t, "auto", StateQueued)
	h.store.SetExecutionHost(ex.ID, "b")
	// A retry stays on its host, even draining (its session is there).
	h.store.SetHostStatus("b", HostDraining)
	if id, ok, _ := h.sched.Ensure(ex.ID, nil, false); !ok || id != "b" {
		t.Fatalf("sticky = %q %v", id, ok)
	}
	// An offline host releases it; it is placed again (locally).
	h.store.SetHostStatus("b", HostOffline)
	if id, ok, _ := h.sched.Ensure(ex.ID, nil, false); !ok || id != LocalHostID {
		t.Fatalf("re-place = %q %v", id, ok)
	}
}

func TestHostRouterRoutesByAssignment(t *testing.T) {
	h := newHostEnv(t, 5)
	ex := h.newExec(t, "auto", StateQueued)
	h.store.SetExecutionHost(ex.ID, "b")
	name := "sb-" + ex.ID
	if _, _, err := h.router.CreateContainer(name, "pw", ex.ID, "auto", nil); err != nil {
		t.Fatal(err)
	}
	if len(h.remote.created) != 1 || len(h.rt.created) != 0 {
		t.Fatalf("created remote=%v local=%v", h.remote.created, h.rt.created)
	}
	// A fresh router (an orchestrator restart) finds the host from the database.
	r2 := NewHostRouter(h.reg, h.store)
	if _, err := r2.Exec(context.Background(), name, []string{"true"}, ExecOpts{}); err != nil {
		t.Fatal(err)
	}
	if len(h.remote.execs) != 1 || len(h.rt.execs) != 0 {
		t.Fatalf("exec went remote=%v local=%v", h.remote.execs, h.rt.execs)
	}
	if err := r2.CopyOut(context.Background(), name, "/a", "/b"); err != nil || len(h.remote.copies) != 1 || len(h.rt.copies) != 0 {
		t.Fatalf("copy routing: %v %v %v", err, h.remote.copies, h.rt.copies)
	}
	// Unassigned work (pools, sandbox sessions, old executions) is local.
	if _, _, err := h.router.CreateContainer("pool-x-1", "pw", "", "auto", nil); err != nil || len(h.rt.created) != 1 {
		t.Fatalf("pool container: %v local=%v", err, h.rt.created)
	}
	if h.router.IsRunning("pool-x-1") != true || h.router.IsRunning(name) != true {
		t.Fatal("IsRunning not routed")
	}
}

func TestHostRecoveryRoutesToOriginalHost(t *testing.T) {
	h := newHostEnv(t, 5)
	ex := h.newExec(t, "auto", StateProvisioning)
	h.store.SetExecutionHost(ex.ID, "b")
	// The container lives only on host b.
	h.remote.setLive("sb-" + ex.ID)

	if err := h.o.RecoverOnStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := h.remote.removedList(); len(got) != 1 || got[0] != "sb-"+ex.ID {
		t.Fatalf("remote removed = %v", got)
	}
	if got := h.rt.removedList(); len(got) != 0 {
		t.Fatalf("local daemon was touched: %v", got)
	}
	got := h.get(t, ex.ID)
	if got.State != StateQueued {
		t.Fatalf("state = %s", got.State)
	}
	if h.store.ExecutionHost(ex.ID) != "b" {
		t.Fatal("the requeued execution lost its host")
	}
}

func TestHostIdentifyByToken(t *testing.T) {
	h := newHostEnv(t, 5)
	h.remote.tokens = map[string]SandboxRef{"tok-1": {ID: "sbx-9", ContainerID: "sb-9", TemplateID: "worker"}}
	h.rt.identities = map[string]SandboxRef{"10.9.0.4": {ID: "sbx-local"}}

	if ref, ok := h.router.Identify("203.0.113.7:5555", "tok-1"); !ok || ref.ID != "sbx-9" {
		t.Fatalf("token identify = %+v %v", ref, ok)
	}
	if _, ok := h.router.Identify("203.0.113.7:5555", "wrong"); ok {
		t.Fatal("bad token identified")
	}
	// A token never falls back to the source address, and the address alone
	// never identifies a remote sandbox.
	if _, ok := h.router.Identify("10.9.0.4:1", "wrong"); ok {
		t.Fatal("bad token fell back to source IP")
	}
	if ref, ok := h.router.Identify("10.9.0.4:1", ""); !ok || ref.ID != "sbx-local" {
		t.Fatalf("local by IP = %+v %v", ref, ok)
	}
	if _, ok := h.router.Identify("203.0.113.7:5555", ""); ok {
		t.Fatal("remote address without token identified")
	}

	// End to end through the store and proxies' request helper.
	h.store.SetIdentifier(h.router.Identify)
	sb := &Sandbox{ID: "sbx-9", Subdomain: "x", ContainerID: "sb-9", TemplateID: "worker", Password: "p", Status: "running", LastActive: now(), CreatedAt: now()}
	if err := h.store.CreateSandbox(sb); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/llm-proxy/x", nil)
	req.RemoteAddr = "203.0.113.7:1"
	if got, status, _ := h.store.proxySandbox(req); got != nil || status != http.StatusUnauthorized {
		t.Fatalf("no token: %+v %d", got, status)
	}
	req.Header.Set(IdentityTokenHeader, "tok-1")
	if got, _, _ := h.store.proxySandbox(req); got == nil || got.ID != "sbx-9" {
		t.Fatalf("with token: %+v", got)
	}
	// An HTTP proxy URL's credentials carry the token to the egress proxy.
	req2 := httptest.NewRequest("CONNECT", "example.com:443", nil)
	req2.RemoteAddr = "203.0.113.7:1"
	req2.SetBasicAuth("sandbox", "tok-1")
	req2.Header.Set("Proxy-Authorization", req2.Header.Get("Authorization"))
	req2.Header.Del("Authorization")
	if got, _ := h.store.IdentifyRequest(req2); got == nil || got.ID != "sbx-9" {
		t.Fatalf("proxy-authorization: %+v", got)
	}
}

func TestIdentityTokenSignature(t *testing.T) {
	secret := HostIdentitySecret([]byte("0123456789abcdef"))
	tok := MakeIdentityToken(secret, "b", "sb-123")
	if c, ok := ParseIdentityToken(secret, "b", tok); !ok || c != "sb-123" {
		t.Fatalf("parse = %q %v", c, ok)
	}
	if _, ok := ParseIdentityToken(secret, "other-host", tok); ok {
		t.Fatal("token valid on another host")
	}
	if _, ok := ParseIdentityToken(HostIdentitySecret([]byte("another-key-16by")), "b", tok); ok {
		t.Fatal("token valid under another key")
	}
	if _, ok := ParseIdentityToken(secret, "b", strings.Replace(tok, "sb-123", "sb-124", 1)); ok {
		t.Fatal("tampered container accepted")
	}
}

func TestValidateHost(t *testing.T) {
	ok := Host{Name: "n", Kind: HostKindDockerSSH, Endpoint: "ssh://me@box:22", Capacity: 2, Status: HostActive, Labels: map[string]string{"a": "b"},
		Options: HostOptions{BindIP: "10.0.0.5"}}
	if err := ValidateHost(&ok); err != nil {
		t.Fatal(err)
	}
	bad := map[string]func(h *Host){
		"password in endpoint": func(h *Host) { h.Endpoint = "ssh://me:secret@box" },
		"no user":              func(h *Host) { h.Endpoint = "ssh://box" },
		"wrong scheme":         func(h *Host) { h.Endpoint = "tcp://box:2376" },
		"zero capacity":        func(h *Host) { h.Capacity = 0 },
		"bad label":            func(h *Host) { h.Labels = map[string]string{"bad key": "x"} },
		"bad proxy url":        func(h *Host) { h.Options.ProxyURL = "ftp://x" },
		"bad bind ip":          func(h *Host) { h.Options.BindIP = "not-an-ip" },
		"no bind ip":           func(h *Host) { h.Options.BindIP = "" },
	}
	for name, mut := range bad {
		h := ok
		mut(&h)
		if err := ValidateHost(&h); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// ---- API ----

// testSSHKeys makes a throwaway ed25519 key pair: the private key in OpenSSH
// PEM and the matching public key in authorized_keys format (used as the
// "server" host key too; the test never connects).
func testSSHKeys(t *testing.T) (pemKey, pubLine string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	blk, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(blk)), strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp)))
}

func hostAPI(t *testing.T) (*Server, *hostEnv, *memCredStore) {
	t.Helper()
	h := newHostEnv(t, 2)
	newTestAccount(t, h.store, "alice", "tok-a", false)
	newTestAccount(t, h.store, "root", "tok-admin", true)
	creds := &memCredStore{creds: map[string]*Credential{}}
	s := NewServer(h.cfg, h.store, h.o, h.tmpls, nil, h.broker, NewMCPProxy(creds, nil, h.tmpls, h.store, nil, h.cfg), nil, nil, nil, nil, nil)
	s.SetHosts(NewHostService(h.store, creds, h.reg, h.sched))
	return s, h, creds
}

func TestHostsAPIIsAdminOnly(t *testing.T) {
	s, _, _ := hostAPI(t)
	for _, c := range [][2]string{{"GET", "/api/hosts"}, {"POST", "/api/hosts"}, {"GET", "/api/hosts/queue"}, {"PATCH", "/api/hosts/b"}, {"DELETE", "/api/hosts/b"}, {"PUT", "/api/hosts/limits"}} {
		if w := do(s, c[0], c[1], "tok-a", `{}`); w.Code != http.StatusForbidden {
			t.Errorf("%s %s as user = %d", c[0], c[1], w.Code)
		}
		if w := do(s, c[0], c[1], "", `{}`); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s anonymous = %d", c[0], c[1], w.Code)
		}
	}
	// A request that comes from a sandbox is refused even with an admin session.
	s2, h, _ := hostAPI(t)
	h.store.CreateSandbox(&Sandbox{ID: "sbx-1", Subdomain: "x", ContainerID: "sb-1", ContainerIP: "192.0.2.1", TemplateID: "worker", Password: "p", Status: "running", LastActive: now(), CreatedAt: now()})
	h.rt.identities = map[string]SandboxRef{"192.0.2.1": {ID: "sbx-1"}}
	h.store.SetIdentifier(h.rt.Identify)
	if w := do(s2, "GET", "/api/hosts", "tok-admin", ""); w.Code != http.StatusForbidden {
		t.Errorf("sandbox with an admin cookie = %d, want 403", w.Code)
	}
}

func TestHostsAPINeverReturnsCredentials(t *testing.T) {
	s, e, creds := hostAPI(t)
	testPEMKey, testHostKey := testSSHKeys(t)
	body, _ := json.Marshal(map[string]any{
		"name": "second", "kind": "docker-ssh", "endpoint": "ssh://deploy@192.0.2.10:22", "capacity": 3,
		"labels":     map[string]string{"region": "eu"},
		"options":    map[string]string{"proxy_url": "https://orch.example.net", "bind_ip": "10.0.0.9"},
		"credential": map[string]string{"ssh_private_key": testPEMKey, "ssh_host_key": testHostKey},
	})
	w := do(s, "POST", "/api/hosts", "tok-admin", string(body))
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	var created HostView
	decodeData(t, w.Body.Bytes(), &created)
	if !created.HasCredential || created.Capacity != 3 || created.Status != HostActive {
		t.Fatalf("created = %+v", created)
	}
	stored := creds.creds[HostCredentialService(created.ID)]
	if stored == nil || !strings.Contains(string(stored.Token), "ssh_private_key") {
		t.Fatal("credential not stored through the credential store")
	}
	if len(stored.AllowedTemplates) != 0 {
		t.Fatalf("host credential visible to templates: %v", stored.AllowedTemplates)
	}

	// No endpoint of the API may echo key material.
	for _, path := range []string{"/api/hosts", "/api/hosts/" + created.ID, "/api/hosts/queue"} {
		out := do(s, "GET", path, "tok-admin", "").Body.String()
		for _, secret := range []string{"OPENSSH PRIVATE KEY", "b3BlbnNzaC1rZXk", testHostKey, strings.Fields(testHostKey)[1], "ssh_private_key"} {
			if strings.Contains(out, secret) {
				t.Errorf("GET %s leaks %q", path, secret)
			}
		}
	}
	// The hosts table has no credential column at all.
	var cols string
	rows, _ := e.store.db.Query(`SELECT name FROM pragma_table_info('hosts')`)
	for rows.Next() {
		var n string
		rows.Scan(&n)
		cols += n + ","
	}
	rows.Close()
	if strings.Contains(cols, "cred") || strings.Contains(cols, "key") || strings.Contains(cols, "secret") {
		t.Fatalf("hosts columns = %s", cols)
	}
	// The general credentials API neither lists nor lets one touch host credentials.
	creds.creds["other"] = &Credential{ServiceName: "other", AuthType: "None", Token: []byte{}, AllowedTemplates: []string{"*"}}
	if w := do(s, "POST", "/api/credentials", "tok-admin", `{"service_name":"host:zzz","token":"x"}`); w.Code != http.StatusBadRequest {
		t.Errorf("creating host: credential = %d", w.Code)
	}
	if w := do(s, "DELETE", "/api/credentials/host:"+created.ID, "tok-admin", ""); w.Code != http.StatusBadRequest {
		t.Errorf("deleting host credential via credentials api = %d", w.Code)
	}
	// A sandbox asking the MCP proxy for it gets nothing, even if it names it.
	mp := s.mcpProxy
	pr := httptest.NewRequest("GET", "/mcp-proxy/host:"+created.ID+"/sse", nil)
	pr.RemoteAddr = "10.9.0.77:1"
	e.rt.identities = map[string]SandboxRef{}
	rec := httptest.NewRecorder()
	mp.ServeHTTP(rec, pr)
	if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "PRIVATE KEY") {
		t.Fatalf("mcp proxy served host credential: %d %s", rec.Code, rec.Body)
	}

	// PATCH keeps the credential unless a new one is sent, and never echoes it.
	w = do(s, "PATCH", "/api/hosts/"+created.ID, "tok-admin", `{"capacity":1,"status":"draining"}`)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "PRIVATE") {
		t.Fatalf("patch = %d %s", w.Code, w.Body)
	}
	var patched HostView
	decodeData(t, w.Body.Bytes(), &patched)
	if patched.Capacity != 1 || patched.Status != HostDraining || !patched.HasCredential {
		t.Fatalf("patched = %+v", patched)
	}
	// Validation: passwords in endpoints, bad credentials, offline status, local.
	for name, b := range map[string]string{
		"password endpoint": `{"name":"x","kind":"docker-ssh","endpoint":"ssh://u:pw@h","capacity":1,"credential":{"ssh_private_key":"k","ssh_host_key":"h"}}`,
		"unreadable key":    `{"name":"x","kind":"docker-ssh","endpoint":"ssh://u@h","capacity":1,"credential":{"ssh_private_key":"nope","ssh_host_key":"` + testHostKey + `"}}`,
		"no credential":     `{"name":"x","kind":"docker-ssh","endpoint":"ssh://u@h","capacity":1}`,
		"unknown field":     `{"name":"x","kind":"docker-ssh","endpoint":"ssh://u@h","capacity":1,"password":"p"}`,
		"local kind":        `{"name":"x","kind":"local"}`,
	} {
		if w := do(s, "POST", "/api/hosts", "tok-admin", b); w.Code != http.StatusBadRequest {
			t.Errorf("%s = %d %s", name, w.Code, w.Body)
		}
	}
	if w := do(s, "PATCH", "/api/hosts/"+created.ID, "tok-admin", `{"status":"offline"}`); w.Code != http.StatusBadRequest {
		t.Errorf("offline = %d", w.Code)
	}
	if w := do(s, "DELETE", "/api/hosts/local", "tok-admin", ""); w.Code != http.StatusBadRequest {
		t.Errorf("delete local = %d", w.Code)
	}
	// A host with live work cannot be deleted; an idle one can, credential too.
	ex := e.newExec(t, "auto", StateExecuting)
	e.store.SetExecutionHost(ex.ID, created.ID)
	if w := do(s, "DELETE", "/api/hosts/"+created.ID, "tok-admin", ""); w.Code != http.StatusConflict {
		t.Errorf("delete busy host = %d", w.Code)
	}
	e.setState(t, ex, StateCompleted, nil)
	if w := do(s, "DELETE", "/api/hosts/"+created.ID, "tok-admin", ""); w.Code != http.StatusOK {
		t.Errorf("delete idle host = %d %s", w.Code, w.Body)
	}
	if creds.creds[HostCredentialService(created.ID)] != nil {
		t.Error("credential survived host deletion")
	}
}

func TestHostsAPILimitsAndQueue(t *testing.T) {
	s, e, _ := hostAPI(t)
	if w := do(s, "PUT", "/api/hosts/limits", "tok-admin", `{"global_limit":-1}`); w.Code != http.StatusBadRequest {
		t.Fatalf("negative limit = %d", w.Code)
	}
	if w := do(s, "PUT", "/api/hosts/limits", "tok-admin", `{"global_limit":1}`); w.Code != http.StatusOK {
		t.Fatalf("set limit = %d", w.Code)
	}
	x := &Executor{store: e.store, templates: e.tmpls, hosts: e.sched, orchestrator: e.o, cfg: e.cfg}
	a, b := e.newExec(t, "auto", StateQueued), e.newExec(t, "auto", StateQueued)
	x.placeOnHost(a)
	x.placeOnHost(b)
	var q QueueView
	decodeData(t, do(s, "GET", "/api/hosts/queue", "tok-admin", "").Body.Bytes(), &q)
	if len(q.Items) != 1 || q.Items[0].ExecutionID != b.ID || q.GlobalLimit != 1 {
		t.Fatalf("queue = %+v", q)
	}
	var list []HostView
	decodeData(t, do(s, "GET", "/api/hosts", "tok-admin", "").Body.Bytes(), &list)
	if len(list) != 2 || list[0].ID != LocalHostID || list[0].Used+list[1].Used != 1 {
		t.Fatalf("hosts = %+v", list)
	}
}

// ---- RemoteDocker over a fake Docker daemon ----

type fakeDaemon struct {
	mu        sync.Mutex
	created   map[string]any
	exists    bool
	calls     []string
	archiveIn []string
	outTar    []byte
	execOut   string
	exitCode  int
	// creates: every container create body, in order; volumes and images
	// present on the host; pulls: X-Registry-Auth of each image pull.
	creates []map[string]any
	volumes map[string]bool
	images  map[string]bool
	pulls   []string
	// imageIDs: image inspect answers {"Id": ...} for these.
	imageIDs map[string]string
}

func (d *fakeDaemon) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.calls = append(d.calls, r.Method+" "+r.URL.Path)
		p := r.URL.Path
		switch {
		case p == "/_ping":
			w.Write([]byte("OK"))
		case r.Method == "GET" && strings.HasPrefix(p, "/volumes/"):
			if d.volumes[strings.TrimPrefix(p, "/volumes/")] {
				w.Write([]byte(`{}`))
				return
			}
			w.WriteHeader(404)
			w.Write([]byte(`{"message":"no such volume"}`))
		case r.Method == "GET" && strings.HasPrefix(p, "/images/") && strings.HasSuffix(p, "/json"):
			if id, ok := d.imageIDs[strings.TrimSuffix(strings.TrimPrefix(p, "/images/"), "/json")]; ok {
				w.Write([]byte(`{"Id":"` + id + `"}`))
				return
			}
			if d.images[strings.TrimSuffix(strings.TrimPrefix(p, "/images/"), "/json")] {
				w.Write([]byte(`{}`))
				return
			}
			w.WriteHeader(404)
			w.Write([]byte(`{"message":"no such image"}`))
		case r.Method == "POST" && p == "/images/create":
			d.pulls = append(d.pulls, r.URL.Query().Get("fromImage")+" auth="+r.Header.Get("X-Registry-Auth"))
			w.Write([]byte(`{"status":"Pulling"}` + "\n" + `{"status":"Done"}`))
		case r.Method == "POST" && strings.HasSuffix(p, "/wait"):
			w.Write([]byte(`{"StatusCode":0}`))
		case r.Method == "POST" && p == "/containers/create":
			d.created = nil
			json.NewDecoder(r.Body).Decode(&d.created)
			d.created["_name"] = r.URL.Query().Get("name")
			d.creates = append(d.creates, d.created)
			d.exists = true
			w.WriteHeader(201)
			w.Write([]byte(`{"Id":"cid1"}`))
		case strings.HasSuffix(p, "/start") && strings.HasPrefix(p, "/containers/"):
			w.WriteHeader(204)
		case r.Method == "GET" && strings.HasSuffix(p, "/json") && strings.HasPrefix(p, "/containers/") && !strings.HasPrefix(p, "/containers/json"):
			if !d.exists {
				w.WriteHeader(404)
				w.Write([]byte(`{"message":"no such container"}`))
				return
			}
			w.Write([]byte(`{"State":{"Running":true},"NetworkSettings":{"Ports":{"4096/tcp":[{"HostIp":"0.0.0.0","HostPort":"32768"}]}}}`))
		case r.Method == "POST" && strings.HasSuffix(p, "/exec"):
			var spec map[string]any
			json.NewDecoder(r.Body).Decode(&spec)
			b, _ := json.Marshal(spec["Cmd"])
			d.archiveIn = append(d.archiveIn, "exec "+string(b))
			w.WriteHeader(201)
			w.Write([]byte(`{"Id":"ex1"}`))
		case r.Method == "POST" && p == "/exec/ex1/start":
			payload := []byte(d.execOut)
			hdr := make([]byte, 8)
			hdr[0] = 1
			binary.BigEndian.PutUint32(hdr[4:], uint32(len(payload)))
			w.Write(append(hdr, payload...))
		case p == "/exec/ex1/json":
			w.Write([]byte(`{"ExitCode":` + string(rune('0'+d.exitCode)) + `}`))
		case r.Method == "PUT" && strings.HasSuffix(p, "/archive"):
			tr := tar.NewReader(r.Body)
			for {
				h, err := tr.Next()
				if err != nil {
					break
				}
				b := new(bytes.Buffer)
				b.ReadFrom(tr)
				d.archiveIn = append(d.archiveIn, "put "+r.URL.Query().Get("path")+" "+h.Name+"="+b.String())
			}
		case r.Method == "GET" && strings.HasSuffix(p, "/archive"):
			w.Write(d.outTar)
		case r.Method == "POST" && strings.HasSuffix(p, "/stop"):
			w.WriteHeader(204)
		case r.Method == "DELETE":
			d.exists = false
			w.WriteHeader(204)
		default:
			w.WriteHeader(404)
			w.Write([]byte(`{"message":"unhandled ` + p + `"}`))
		}
	})
}

type fakeTransport struct{ base string }

func (f fakeTransport) Do(r *http.Request) (*http.Response, error) { return http.DefaultClient.Do(r) }
func (f fakeTransport) BaseURL() string                            { return f.base }

func newRemoteDockerForTest(t *testing.T) (*RemoteDocker, *fakeDaemon, *Store) {
	t.Helper()
	d := &fakeDaemon{}
	srv := httptest.NewServer(d.handler())
	t.Cleanup(srv.Close)
	store := newTestStore(t)
	host := &Host{ID: "b", Name: "b", Kind: HostKindDockerSSH, Endpoint: "ssh://u@10.0.0.5", Capacity: 2, Status: HostActive,
		Options: HostOptions{BindIP: "10.0.0.5", ProxyURL: "https://orch.example.net", EgressProxyURL: "http://egress.example.net:3128"}}
	rd := NewRemoteDocker(host, fakeTransport{base: srv.URL}, RemoteDockerDeps{
		Image: "sandbox:latest", LLMBaseURL: "https://llm.example", DataRoot: t.TempDir(),
		IdentitySecret: HostIdentitySecret([]byte("0123456789abcdef")),
		LookupSandbox:  store.GetSandboxByContainerID,
	})
	return rd, d, store
}

func TestRemoteDockerCreateAddrAndIdentity(t *testing.T) {
	rd, d, store := newRemoteDockerForTest(t)
	id, _, err := rd.CreateContainerSuspended("sb-abc", "pw", "abc", "worker", nil)
	if err != nil || id != "cid1" {
		t.Fatalf("create = %q %v", id, err)
	}
	addr, err := rd.AgentAddr("sb-abc")
	if err != nil || addr != "10.0.0.5:32768" {
		t.Fatalf("addr = %q %v", addr, err)
	}
	env := strings.Join(toStrings(d.created["Env"]), "\n")
	token := rd.identityToken("sb-abc")
	for _, want := range []string{"SANDBOX_IDENTITY_TOKEN=" + token, "ORCHESTRATOR_BASE_URL=https://orch.example.net",
		"LLM_PROXY_BASE_URL=https://orch.example.net/llm-proxy/openrouter", "HTTPS_PROXY=http://sandbox:" + token + "@egress.example.net:3128"} {
		if !strings.Contains(env, want) {
			t.Errorf("env missing %q:\n%s", want, env)
		}
	}
	// The sandbox never receives host credentials or the signing secret.
	if strings.Contains(env, "PRIVATE KEY") || strings.Contains(env, "0123456789abcdef") {
		t.Fatalf("secret in sandbox env:\n%s", env)
	}
	if cmd := toStrings(d.created["Cmd"]); strings.Join(cmd, " ") != "sleep infinity" {
		t.Fatalf("suspended cmd = %v", cmd)
	}

	// Identify: needs the token and a sandbox row.
	if _, ok := rd.Identify("1.2.3.4:5", token); ok {
		t.Fatal("identified without a sandbox row")
	}
	store.CreateSandbox(&Sandbox{ID: "s1", Subdomain: "x", ContainerID: "sb-abc", TemplateID: "worker", Password: "pw", Status: "running", LastActive: now(), CreatedAt: now()})
	if ref, ok := rd.Identify("1.2.3.4:5", token); !ok || ref.ID != "s1" {
		t.Fatalf("identify = %+v %v", ref, ok)
	}
	if _, ok := rd.Identify("1.2.3.4:5", ""); ok {
		t.Fatal("empty token identified")
	}
	if _, ok := rd.Identify("1.2.3.4:5", rd.identityToken("sb-other")); ok {
		t.Fatal("token of a container without a row identified")
	}
}

func toStrings(v any) []string {
	var out []string
	if arr, ok := v.([]any); ok {
		for _, x := range arr {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func TestRemoteDockerRequiresReachableOrchestrator(t *testing.T) {
	rd, _, _ := newRemoteDockerForTest(t)
	rd.host.Options.ProxyURL = ""
	if _, _, err := rd.CreateContainer("sb-x", "pw", "x", "t", nil); err == nil || !strings.Contains(err.Error(), "proxy_url") {
		t.Fatalf("err = %v", err)
	}
	// The placeholder tunnel says plainly that it is not built.
	if _, err := (SSHReverseTunnel{}).Endpoint(context.Background(), rd.host); err == nil || !strings.Contains(err.Error(), "not implemented") {
		t.Fatalf("placeholder tunnel: %v", err)
	}
}

func TestRemoteDockerExecAndStdin(t *testing.T) {
	rd, d, _ := newRemoteDockerForTest(t)
	d.execOut = "hello"
	out, err := rd.Exec(context.Background(), "cid1", []string{"echo", "hi"}, ExecOpts{})
	if err != nil || string(out) != "hello" {
		t.Fatalf("exec = %q %v", out, err)
	}
	d.exitCode = 3
	if _, err := rd.Exec(context.Background(), "cid1", []string{"false"}, ExecOpts{}); err == nil {
		t.Fatal("non-zero exit not reported")
	}
	d.exitCode = 0
	d.archiveIn = nil
	if _, err := rd.Exec(context.Background(), "cid1", []string{"cat"}, ExecOpts{Stdin: strings.NewReader("DATA")}); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(d.archiveIn, "\n")
	if !strings.Contains(joined, "put /tmp .ao-stdin-") || !strings.Contains(joined, "=DATA") || !strings.Contains(joined, `"cat"`) {
		t.Fatalf("stdin not staged through the archive API:\n%s", joined)
	}
}

func TestRemoteDockerCopyOutIsSafe(t *testing.T) {
	rd, d, _ := newRemoteDockerForTest(t)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(name string, typ byte, body, link string) {
		tw.WriteHeader(&tar.Header{Name: name, Typeflag: typ, Size: int64(len(body)), Mode: 0o644, Linkname: link})
		tw.Write([]byte(body))
	}
	add("./", tar.TypeDir, "", "")
	add("./ok.txt", tar.TypeReg, "fine", "")
	add("./sub/", tar.TypeDir, "", "")
	add("./sub/in.txt", tar.TypeReg, "nested", "")
	add("../escape.txt", tar.TypeReg, "evil", "")
	add("./../../escape2.txt", tar.TypeReg, "evil", "")
	add("/abs.txt", tar.TypeReg, "evil", "")
	add("./link", tar.TypeSymlink, "", "/etc/passwd")
	tw.Close()
	d.outTar = buf.Bytes()

	base := t.TempDir()
	dst := filepath.Join(base, "out")
	if err := rd.CopyOut(context.Background(), "cid1", "/home/agent/output/.", dst); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"sub/in.txt"} {
		if b, err := os.ReadFile(filepath.Join(dst, rel)); err != nil || len(b) == 0 {
			t.Errorf("%s missing: %v", rel, err)
		}
	}
	// "./ok.txt" with the first component stripped has no name left: skipped, as
	// real daemons prefix entries with the directory name ("output/ok.txt").
	for _, bad := range []string{"escape.txt", "escape2.txt", "abs.txt", "link"} {
		for _, p := range []string{filepath.Join(dst, bad), filepath.Join(base, bad), filepath.Join(filepath.Dir(base), bad)} {
			if _, err := os.Lstat(p); err == nil {
				t.Errorf("unsafe entry written: %s", p)
			}
		}
	}
}

func TestRemoteDockerStopCollectsOutput(t *testing.T) {
	rd, d, _ := newRemoteDockerForTest(t)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{Name: "output/", Typeflag: tar.TypeDir, Mode: 0o755})
	tw.WriteHeader(&tar.Header{Name: "output/report.md", Typeflag: tar.TypeReg, Size: 2, Mode: 0o644})
	tw.Write([]byte("ok"))
	tw.Close()
	d.outTar = buf.Bytes()
	if err := rd.StopContainer("sb-exec1"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(rd.deps.DataRoot, "artifacts", "exec1", "report.md")); err != nil || string(b) != "ok" {
		t.Fatalf("output not brought back: %q %v", b, err)
	}
}

func TestRemoteDockerCopyInTar(t *testing.T) {
	rd, d, _ := newRemoteDockerForTest(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("A"), 0o644)
	os.MkdirAll(filepath.Join(dir, "d"), 0o755)
	os.WriteFile(filepath.Join(dir, "d", "b.txt"), []byte("B"), 0o644)
	if err := rd.CopyIn(context.Background(), "cid1", dir+"/.", "/home/agent/.local/share/opencode/"); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(d.archiveIn, "\n")
	for _, want := range []string{"put /home/agent/.local/share/opencode a.txt=A", "d/b.txt=B"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in\n%s", want, joined)
		}
	}
}

func TestHostCredentialsAreRedactedWhenFormatted(t *testing.T) {
	c := HostCredentials{SSHPrivateKey: "SECRET-KEY", TLSKey: "SECRET-TLS"}
	for _, s := range []string{fmtS(c), fmtS(&c), fmtV(c), fmtV(&c)} {
		if strings.Contains(s, "SECRET") {
			t.Fatalf("formatted credential leaks: %s", s)
		}
	}
}

func TestHostRegistryHealth(t *testing.T) {
	h := newHostEnv(t, 5)
	pr := &pingRuntime{fakeRuntime: h.remote}
	h.reg.rts["b"] = pr
	h.reg.CheckOnce(context.Background())
	if got, _ := h.store.GetHost("b"); got.Status != HostActive {
		t.Fatalf("status = %s", got.Status)
	}
	pr.err = context.DeadlineExceeded
	h.reg.CheckOnce(context.Background())
	if got, _ := h.store.GetHost("b"); got.Status != HostOffline {
		t.Fatalf("unreachable host status = %s", got.Status)
	}
	pr.err = nil
	h.reg.CheckOnce(context.Background())
	if got, _ := h.store.GetHost("b"); got.Status != HostActive {
		t.Fatalf("recovered host status = %s", got.Status)
	}
	_ = time.Second
}

type pingRuntime struct {
	*fakeRuntime
	err error
}

func (p *pingRuntime) Ping(context.Context) error { return p.err }

func fmtS(v any) string { return strings.TrimSpace(fmt.Sprint(v)) }
func fmtV(v any) string { return strings.TrimSpace(fmt.Sprintf("%+v %#v", v, v)) }

func TestRemoteDockerRefusesToPublishOnAllInterfaces(t *testing.T) {
	rd, _, _ := newRemoteDockerForTest(t)
	rd.host.Options.BindIP = "" // a legacy host created before bind_ip was required
	_, _, err := rd.CreateContainerSuspended("sb-abc", "pw", "abc", "worker", nil)
	if err == nil || !strings.Contains(err.Error(), "bind_ip") {
		t.Fatalf("create without bind_ip = %v", err)
	}
}

func TestScheduleWorkstreamExecutionsStayLocalUnlessAllowed(t *testing.T) {
	h := newHostEnv(t, 5)
	h.setLocalCap(t, 1)
	w := NewWorkstreamManager(h.store, h.cfg)
	ws, _ := w.CreateWorkstream("", "ws", "", "")
	n := 0
	wsExec := func() *Execution {
		n++
		ex := h.newExec(t, "auto", StateQueued)
		if err := h.store.SetExecutionWorkstream(ex.ID, ws.ID, "worker", fmt.Sprintf("TASK-%d", n)); err != nil {
			t.Fatal(err)
		}
		return ex
	}
	// Local first (1 slot), then the full local host makes the next one wait
	// even though remote b is free.
	a := wsExec()
	if id, ok, _ := h.sched.EnsureFor(a.ID, nil, false, true); !ok || id != LocalHostID {
		t.Fatalf("first workstream exec = %q %v", id, ok)
	}
	h.setState(t, a, StateExecuting, nil)
	b := wsExec()
	if id, ok, _ := h.sched.EnsureFor(b.ID, nil, false, true); ok {
		t.Fatalf("workstream exec went remote by default: %q", id)
	}
	// A plain execution is unaffected.
	if id, ok, _ := h.sched.Ensure(h.newExec(t, "auto", StateQueued).ID, nil, false); !ok || id != "b" {
		t.Fatalf("plain exec = %q %v", id, ok)
	}
	// The operator allows workstreams on b.
	host, _ := h.store.GetHost("b")
	host.Options.AllowWorkstreams = true
	if err := h.store.UpdateHost(host); err != nil {
		t.Fatal(err)
	}
	if id, ok, _ := h.sched.EnsureFor(b.ID, nil, false, true); !ok || id != "b" {
		t.Fatalf("allowed workstream exec = %q %v", id, ok)
	}
}

func TestRemoteDockerCopiesCompiledFactoryTemplate(t *testing.T) {
	rd, d, _ := newRemoteDockerForTest(t)
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "fv-12345678-worker"), 0755)
	os.WriteFile(filepath.Join(dir, "fv-12345678-worker", "AGENTS.md"), []byte("prompt"), 0644)
	os.MkdirAll(filepath.Join(dir, "fv-12345678-lead"), 0755)
	os.WriteFile(filepath.Join(dir, "fv-12345678-lead", "AGENTS.md"), []byte("lead prompt"), 0644)
	rd.deps.FactoryTemplatesDir = dir
	if _, _, err := rd.CreateContainerSuspended("sb-f", "pw", "f", "fv-12345678-worker", nil); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(d.archiveIn, "\n")
	if !strings.Contains(joined, "put /home/agent/.templates/fv-12345678-worker AGENTS.md=prompt") {
		t.Errorf("factory template not copied:\n%s", joined)
	}
	if strings.Contains(joined, "lead prompt") {
		t.Errorf("only the sandbox's own template is copied:\n%s", joined)
	}
}

func TestRemoteDockerMountsWorkspaceVolume(t *testing.T) {
	rd, d, _ := newRemoteDockerForTest(t)
	rd.deps.WorkspaceFor = func(execID string) WorkspaceSpec {
		return WorkspaceSpec{RepoPath: "/git-proxy/ws1/o/r", Branch: "ws-ws1/TASK-1", Dir: "/workspace/r", TaskID: "TASK-1"}
	}
	if _, _, err := rd.CreateContainerSuspended("sc-abc", "pw", "abc", "worker", nil); err != nil {
		t.Fatal(err)
	}
	hc, _ := d.created["HostConfig"].(map[string]any)
	mounts, _ := json.Marshal(hc["Mounts"])
	if string(mounts) != `[{"Source":"agentorbit_ws_abc","Target":"/workspace","Type":"volume"}]` {
		t.Errorf("mounts = %s", mounts)
	}
	env := strings.Join(toStrings(d.created["Env"]), "\n")
	for _, want := range []string{"WORKSPACE_REPO_URL=https://orch.example.net/git-proxy/ws1/o/r", "WORKSPACE_BRANCH=ws-ws1/TASK-1",
		"NO_PROXY=localhost,127.0.0.1,orch.example.net"} {
		if !strings.Contains(env, want) {
			t.Errorf("env missing %q:\n%s", want, env)
		}
	}
	if err := rd.RemoveWorkspace("abc"); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if last := d.calls[len(d.calls)-1]; last != "DELETE /volumes/agentorbit_ws_abc" {
		t.Errorf("last call = %q", last)
	}
}

func TestRemoteDockerMountsTaskWorkspaceVolume(t *testing.T) {
	rd, d, _ := newRemoteDockerForTest(t)
	rd.deps.WorkspaceFor = func(execID string) WorkspaceSpec {
		return WorkspaceSpec{Key: TaskWorkspaceKey("ws1", "TASK-1"), TaskID: "TASK-1"}
	}
	if _, _, err := rd.CreateContainerSuspended("sc-abc", "pw", "abc", "worker", nil); err != nil {
		t.Fatal(err)
	}
	hc, _ := d.created["HostConfig"].(map[string]any)
	mounts, _ := json.Marshal(hc["Mounts"])
	if string(mounts) != `[{"Source":"agentorbit_ws_task-ws1-TASK-1","Target":"/workspace","Type":"volume"}]` {
		t.Errorf("mounts = %s", mounts)
	}
}

func TestRemoteDockerRunsRunnerImageWithToolbox(t *testing.T) {
	rd, d, _ := newRemoteDockerForTest(t)
	rd.deps.ToolboxVolume = "agentorbit_toolbox"
	rd.deps.MaxLimits = SandboxLimits{CPUs: "4", Memory: "8g"}
	rd.deps.SpecFor = func(string) *SandboxSpec {
		return &SandboxSpec{Image: "ghcr.io/acme/py:3.12-bookworm", RegistrySecret: "GHCR", CPUs: "16", Memory: "2g",
			SetupCommands: []string{"pip install -r requirements.txt"}}
	}
	rd.deps.RegistryAuth = func(secret string) (string, string, error) { return "bot", "s3cret", nil }
	if _, _, err := rd.CreateContainer("sb-r", "pw", "r", "fv-1-coder", nil); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	// First the toolbox volume is filled from the host's sandbox image.
	if len(d.creates) != 2 {
		t.Fatalf("creates = %d, want toolbox fill + sandbox", len(d.creates))
	}
	fill := d.creates[0]
	if fill["Image"] != "sandbox:latest" || fill["_name"] != "agentorbit-toolbox-fill" {
		t.Errorf("fill container = %v", fill)
	}
	// The private image is pulled with its credential.
	if len(d.pulls) != 1 || !strings.HasPrefix(d.pulls[0], "ghcr.io/acme/py:3.12-bookworm auth=") {
		t.Fatalf("pulls = %v", d.pulls)
	}
	auth, _ := base64.URLEncoding.DecodeString(strings.SplitN(d.pulls[0], "auth=", 2)[1])
	if !strings.Contains(string(auth), `"serveraddress":"ghcr.io"`) || !strings.Contains(string(auth), `"password":"s3cret"`) {
		t.Errorf("registry auth = %s", auth)
	}
	c := d.creates[1]
	if c["Image"] != "ghcr.io/acme/py:3.12-bookworm" || c["User"] != "0" {
		t.Errorf("image/user = %v %v", c["Image"], c["User"])
	}
	if ep := toStrings(c["Entrypoint"]); len(ep) != 1 || ep[0] != "/opt/agentorbit/entrypoint.sh" {
		t.Errorf("entrypoint = %v", ep)
	}
	hc := c["HostConfig"].(map[string]any)
	mounts, _ := json.Marshal(hc["Mounts"])
	if !strings.Contains(string(mounts), `{"ReadOnly":true,"Source":"agentorbit_toolbox","Target":"/opt/agentorbit","Type":"volume"}`) {
		t.Errorf("mounts = %s", mounts)
	}
	if hc["NanoCpus"].(float64) != 4e9 || hc["Memory"].(float64) != 2<<30 {
		t.Errorf("limits = %v cpus, %v memory (want cpus capped at 4)", hc["NanoCpus"], hc["Memory"])
	}
	env := strings.Join(toStrings(c["Env"]), "\n")
	for _, want := range []string{`SETUP_COMMANDS=["pip install -r requirements.txt"]`, "PIP_CACHE_DIR=/workspace/.cache/pip"} {
		if !strings.Contains(env, want) {
			t.Errorf("env missing %q", want)
		}
	}
}

func TestRemoteDockerDefaultSandboxNeedsNoToolbox(t *testing.T) {
	rd, d, _ := newRemoteDockerForTest(t)
	rd.deps.SpecFor = func(string) *SandboxSpec { return nil }
	if _, _, err := rd.CreateContainer("sb-d", "pw", "d", "worker", nil); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.creates) != 1 || len(d.pulls) != 0 || d.created["User"] != nil || d.created["Entrypoint"] != nil {
		t.Errorf("default sandbox create = %v (pulls %v)", d.created, d.pulls)
	}
}

// A task's workers share one working tree, which lives on the host its
// earlier workers ran on: the next worker of the task waits for that host
// rather than start elsewhere without the files; a worker of another task
// goes wherever there is room.
func TestScheduleTaskWorkerFollowsItsWorkspaceHost(t *testing.T) {
	h := newHostEnv(t, 5)
	h.setLocalCap(t, 1)
	host, _ := h.store.GetHost("b")
	host.Options.AllowWorkstreams = true
	if err := h.store.UpdateHost(host); err != nil {
		t.Fatal(err)
	}
	w := NewWorkstreamManager(h.store, h.cfg)
	ws, _ := w.CreateWorkstream("", "ws", "", "")
	worker := func(task string) *Execution {
		ex := h.newExec(t, "auto", StateQueued)
		if err := h.store.SetExecutionWorkstream(ex.ID, ws.ID, "worker", task); err != nil {
			t.Fatal(err)
		}
		return ex
	}
	// The draft stage of TASK-1 runs on b (local is busy).
	busy := h.newExec(t, "auto", StateQueued)
	if id, _, _ := h.sched.Ensure(busy.ID, nil, true); id != LocalHostID {
		t.Fatalf("busy = %q", id)
	}
	h.setState(t, busy, StateExecuting, nil)
	draft := worker("TASK-1")
	if id, ok, _ := h.sched.EnsureFor(draft.ID, nil, false, true); !ok || id != "b" {
		t.Fatalf("draft = %q %v", id, ok)
	}
	h.setState(t, draft, StateCompleted, nil)
	// Local frees up and b fills: the review stage of TASK-1 waits for b
	// rather than start on the free local host without the draft's files.
	h.setState(t, busy, StateCompleted, nil)
	host.Capacity = 1
	h.store.UpdateHost(host)
	hog := h.newExec(t, "auto", StateQueued)
	h.sched.Ensure(hog.ID, map[string]string{}, false)
	if h.store.ExecutionHost(hog.ID) != "b" {
		h.store.SetExecutionHost(hog.ID, "b")
	}
	h.setState(t, hog, StateExecuting, nil)
	waiting := worker("TASK-1")
	if id, ok, _ := h.sched.EnsureFor(waiting.ID, nil, false, true); ok {
		t.Fatalf("review stage went to %q while b is full; want it to wait for b", id)
	}
	h.setState(t, hog, StateCompleted, nil)
	host.Capacity = 5
	h.store.UpdateHost(host)
	review := worker("TASK-1")
	if id, ok, _ := h.sched.EnsureFor(review.ID, nil, false, true); !ok || id != "b" {
		t.Fatalf("review stage = %q %v, want b (where TASK-1's workspace is)", id, ok)
	}
	if got := h.store.WorkspaceKey(review.ID); got != TaskWorkspaceKey(ws.ID, "TASK-1") || h.store.WorkspaceHost(got) != "b" {
		t.Fatalf("key %q on %q", got, h.store.WorkspaceHost(got))
	}
	// Another task is placed as usual.
	other := worker("TASK-2")
	if _, ok, _ := h.sched.EnsureFor(other.ID, nil, false, true); !ok {
		t.Fatal("other task not placed")
	}
}

// The toolbox volume is checked against the host's sandbox image id: once per
// id (no fill container while it is unchanged), and again after the image is
// rebuilt, passing the new id so the volume is refilled from it.
func TestRemoteDockerRefillsToolboxWhenSandboxImageChanges(t *testing.T) {
	rd, d, _ := newRemoteDockerForTest(t)
	rd.deps.ToolboxVolume = "tb_custom"
	rd.deps.SpecFor = func(string) *SandboxSpec { return &SandboxSpec{Image: "python:3.12-bookworm"} }
	d.mu.Lock()
	d.imageIDs = map[string]string{"sandbox:latest": "sha256:aaa"}
	d.images = map[string]bool{"python:3.12-bookworm": true}
	d.mu.Unlock()
	fills := func() (out []string) {
		d.mu.Lock()
		defer d.mu.Unlock()
		for _, c := range d.creates {
			if c["_name"] == "agentorbit-toolbox-fill" {
				cmd := toStrings(c["Cmd"])
				mounts, _ := json.Marshal(c["HostConfig"].(map[string]any)["Mounts"])
				if !strings.Contains(string(mounts), `"Source":"tb_custom"`) {
					t.Errorf("fill mounts = %s", mounts)
				}
				out = append(out, cmd[len(cmd)-1])
			}
		}
		return out
	}
	for i := 0; i < 2; i++ {
		if _, _, err := rd.CreateContainer(fmt.Sprintf("sb-%d", i), "pw", fmt.Sprintf("e%d", i), "t", nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := fills(); len(got) != 1 || got[0] != "sha256:aaa" {
		t.Fatalf("fills = %v, want one, stamped sha256:aaa", got)
	}
	d.mu.Lock()
	d.imageIDs["sandbox:latest"] = "sha256:bbb" // the sandbox image was rebuilt
	d.mu.Unlock()
	if _, _, err := rd.CreateContainer("sb-3", "pw", "e3", "t", nil); err != nil {
		t.Fatal(err)
	}
	if got := fills(); len(got) != 2 || got[1] != "sha256:bbb" {
		t.Fatalf("fills = %v, want a refill stamped sha256:bbb", got)
	}
}
