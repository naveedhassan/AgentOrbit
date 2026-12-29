package internal

import (
	"agentorbit/internal/factory"
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestEgressHostAllowed(t *testing.T) {
	allow := []string{"pypi.org", "*.npmjs.org", "*"}
	cases := map[string]bool{
		"pypi.org":           true,
		"PyPI.org.":          true,
		"registry.npmjs.org": true,
		"npmjs.org":          false, // wildcard does not match the apex
		"evilpypi.org":       false,
		"pypi.org.evil.com":  false,
		"example.com":        false,
		"":                   false,
		"xnpmjs.org":         false,
	}
	for host, want := range cases {
		if got := egressHostAllowed(host, allow); got != want {
			t.Errorf("egressHostAllowed(%q) = %v, want %v", host, got, want)
		}
	}
}

type egressEnv struct {
	proxy *EgressProxy
	srv   *httptest.Server
	echo  net.Listener
}

// newEgressEnv starts the proxy (reached from "sandbox" 127.0.0.1) and a TCP
// echo server standing in for the internet.
func newEgressEnv(t *testing.T, tmplAllow []string) *egressEnv {
	t.Helper()
	store := newTestStore(t)
	reg := NewTemplateRegistry()
	reg.templates["t1"] = &AgentTemplate{ID: "t1", EgressAllow: tmplAllow}
	if err := store.CreateSandbox(&Sandbox{
		ID: "sb1", Subdomain: "sb1", ContainerIP: "127.0.0.1", TemplateID: "t1",
		Password: "pw", Status: "running", LastActive: now(), CreatedAt: now(),
	}); err != nil {
		t.Fatal(err)
	}
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { echo.Close() })
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	p := NewEgressProxy(store, reg, nil)
	p.allowPrivate = true
	p.allowedPorts = []int{echo.Addr().(*net.TCPAddr).Port}
	p.lookup = func(_ context.Context, host string) ([]net.IP, error) { return []net.IP{net.ParseIP("127.0.0.1")}, nil }
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	return &egressEnv{proxy: p, srv: srv, echo: echo}
}

func (e *egressEnv) connect(t *testing.T, target string) (*http.Response, net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", e.srv.Listener.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(conn, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: "CONNECT"})
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp, conn, br
}

func TestEgressProxyAllowsListedHost(t *testing.T) {
	// The proxy rewrites nothing: the Host in the CONNECT line is matched, the
	// dial goes to the (faked) resolved address.
	e := newEgressEnv(t, []string{"*.example.org"})
	port := e.echo.Addr().(*net.TCPAddr).Port
	target := "pkg.example.org:" + strconv.Itoa(port)
	resp, conn, br := e.connect(t, target)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	io.WriteString(conn, "ping\n")
	line, err := br.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ping" {
		t.Fatalf("echo = %q, %v", line, err)
	}
}

func TestEgressProxyDeniesUnlistedHost(t *testing.T) {
	e := newEgressEnv(t, []string{"pypi.org"})
	port := e.echo.Addr().(*net.TCPAddr).Port
	resp, _, _ := e.connect(t, "example.com:"+strconv.Itoa(port))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
}

// The refusal must say it is the sandbox's policy: agents read a bare 403 as
// "the repository is private".
func TestEgressDenialSaysWhoBlockedAndWhy(t *testing.T) {
	e := newEgressEnv(t, []string{"pypi.org"})
	port := e.echo.Addr().(*net.TCPAddr).Port
	check := func(target, want string) {
		t.Helper()
		resp, _, _ := e.connect(t, target)
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s: status = %d", target, resp.StatusCode)
		}
		if !strings.Contains(string(body), "Blocked by the sandbox network policy, not by the remote site") ||
			!strings.Contains(string(body), want) || !strings.Contains(string(body), "do not retry") {
			t.Errorf("%s: body = %q, want the policy notice naming %q", target, body, want)
		}
		if h := resp.Header.Get("X-Egress-Denied"); !strings.Contains(h, want) {
			t.Errorf("%s: X-Egress-Denied = %q, want %q", target, h, want)
		}
	}
	check("github.com:"+strconv.Itoa(port), "github.com is not on the egress allowlist")
	check("pypi.org:22", "port 22 is not allowed")
}

func TestEgressProxyDeniesNoAllowlist(t *testing.T) {
	e := newEgressEnv(t, nil)
	port := e.echo.Addr().(*net.TCPAddr).Port
	resp, _, _ := e.connect(t, "pypi.org:"+strconv.Itoa(port))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (no egress_allow means deny all)", resp.StatusCode)
	}
}

func TestEgressProxyDeniesDisallowedPort(t *testing.T) {
	e := newEgressEnv(t, []string{"pypi.org"})
	resp, _, _ := e.connect(t, "pypi.org:22")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
}

func TestEgressProxyDeniesPrivateResolution(t *testing.T) {
	e := newEgressEnv(t, []string{"pypi.org"})
	e.proxy.allowPrivate = false // allowlisted name that resolves to loopback
	port := e.echo.Addr().(*net.TCPAddr).Port
	resp, _, _ := e.connect(t, "pypi.org:"+strconv.Itoa(port))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
}

func TestEgressProxyRejectsUnknownSourceAndPlainHTTP(t *testing.T) {
	e := newEgressEnv(t, []string{"pypi.org"})
	// A plain request that is not proxy-shaped (no absolute URL).
	resp, err := http.Get(e.srv.URL + "/anything")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("origin-form status = %d, want 400", resp.StatusCode)
	}
	// Plain HTTP other than GET and HEAD.
	post := httptest.NewRequest(http.MethodPost, "http://pypi.org/upload", strings.NewReader("x"))
	post.RemoteAddr = "127.0.0.1:1234"
	rec0 := httptest.NewRecorder()
	e.proxy.ServeHTTP(rec0, post)
	if rec0.Code != http.StatusMethodNotAllowed {
		t.Fatalf("plain POST status = %d, want 405", rec0.Code)
	}
	// Source IP that is not a sandbox.
	req := httptest.NewRequest(http.MethodConnect, "http://pypi.org:443", nil)
	req.RemoteAddr = "10.9.9.9:1234"
	rec := httptest.NewRecorder()
	e.proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unknown source status = %d, want 403", rec.Code)
	}
}

func TestIsPrivateIP(t *testing.T) {
	for ip, want := range map[string]bool{
		"127.0.0.1": true, "10.1.2.3": true, "172.20.0.5": true, "192.168.1.1": true,
		"169.254.169.254": true, "::1": true, "8.8.8.8": false, "140.82.112.3": false,
		// Shared address space (Tailscale, CGNAT), "this network", IPv4-mapped
		// and unique-local IPv6.
		"100.64.0.1": true, "100.100.100.100": true, "100.127.255.254": true, "100.128.0.1": false,
		"0.0.0.0": true, "0.1.2.3": true, "::ffff:127.0.0.1": true, "::ffff:100.100.100.100": true,
		"fd7a:115c:a1e0::1": true, "2606:4700::1111": false,
	} {
		if got := isPrivateIP(net.ParseIP(ip)); got != want {
			t.Errorf("isPrivateIP(%s) = %v, want %v", ip, got, want)
		}
	}
}

// A factory worker's allow list (x-agentorbit.egressAllow + its
// networkPolicy.allowedHosts, merged at compile time) is what the proxy
// checks for sandboxes of that worker's template.
func TestEgressProxyUsesCompiledWorkerAllowList(t *testing.T) {
	e := newEgressEnv(t, nil)
	reg := e.proxy.registry
	if err := reg.InstallCompiled(&factory.CompiledWorker{TemplateID: "t1", FactoryName: "f", Worker: "coder",
		EgressAllow: []string{"registry.npmjs.org", "*.pypi.org"},
		Runner:      &factory.CompiledRunner{Image: "python:3.12-bookworm", VCPUs: 4, MemoryGb: 8, SetupCommands: []string{"pip install ."}},
	}); err != nil {
		t.Fatal(err)
	}
	tmpl := reg.Get("t1")
	want := &SandboxSpec{Image: "python:3.12-bookworm", CPUs: "4", Memory: "8g", SetupCommands: []string{"pip install ."}}
	if !reflect.DeepEqual(tmpl.Sandbox, want) {
		t.Errorf("sandbox spec = %+v", tmpl.Sandbox)
	}
	port := strconv.Itoa(e.echo.Addr().(*net.TCPAddr).Port)
	if resp, _, _ := e.connect(t, "files.pypi.org:"+port); resp.StatusCode != 200 {
		t.Errorf("allowed host: %d", resp.StatusCode)
	}
	if resp, _, _ := e.connect(t, "example.com:"+port); resp.StatusCode != http.StatusForbidden {
		t.Errorf("other host: %d", resp.StatusCode)
	}
	// A worker without a runner runs the default sandbox.
	reg.InstallCompiled(&factory.CompiledWorker{TemplateID: "t2", FactoryName: "f", Worker: "plain"})
	if reg.Get("t2").Sandbox != nil {
		t.Errorf("no runner: %+v", reg.Get("t2").Sandbox)
	}
}

// plainHTTPEnv is an egress env whose "internet" is an HTTP server, reached
// through the proxy as http://<name>:<port>/...
func plainHTTPEnv(t *testing.T, allow []string) (*egressEnv, *http.Client, int, chan http.Header) {
	t.Helper()
	e := newEgressEnv(t, allow)
	seen := make(chan http.Header, 4)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		w.Header().Set("X-Up", "yes")
		io.WriteString(w, "pkg:"+r.URL.Path)
	}))
	t.Cleanup(up.Close)
	upPort := up.Listener.Addr().(*net.TCPAddr).Port
	e.proxy.allowedPorts = []int{upPort}
	proxyURL, _ := url.Parse(e.srv.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	return e, client, upPort, seen
}

func TestEgressProxyForwardsPlainHTTPGetToAllowedHost(t *testing.T) {
	e, client, port, seen := plainHTTPEnv(t, []string{"ports.ubuntu.com"})
	// The sandbox presents its identity token, as remote sandboxes do.
	e.proxy.store.identify = func(_, token string) (SandboxRef, bool) {
		return SandboxRef{ID: "sb1"}, token == "secret-token"
	}
	req, _ := http.NewRequest(http.MethodGet, "http://ports.ubuntu.com:"+strconv.Itoa(port)+"/dists/noble/InRelease", nil)
	req.Header.Set(IdentityTokenHeader, "secret-token")
	req.Header.Set("Proxy-Authorization", "Basic c2I6c2VjcmV0LXRva2Vu") // sb:secret-token
	req.Header.Set("Accept", "text/plain")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "pkg:/dists/noble/InRelease" || resp.Header.Get("X-Up") != "yes" {
		t.Fatalf("status %d body %q headers %v", resp.StatusCode, body, resp.Header)
	}
	h := <-seen
	if h.Get(IdentityTokenHeader) != "" || h.Get("Proxy-Authorization") != "" {
		t.Errorf("identity headers reached the upstream: %v", h)
	}
	if h.Get("Accept") != "text/plain" {
		t.Errorf("ordinary headers must be forwarded: %v", h)
	}
	// HEAD works too.
	head, _ := http.NewRequest(http.MethodHead, "http://ports.ubuntu.com:"+strconv.Itoa(port)+"/x", nil)
	head.Header.Set(IdentityTokenHeader, "secret-token")
	if resp, err := client.Do(head); err != nil || resp.StatusCode != 200 {
		t.Fatalf("HEAD: %v %v", resp, err)
	}
}

func TestEgressProxyRefusesPlainHTTPToUnlistedOrPrivateHost(t *testing.T) {
	e, client, port, _ := plainHTTPEnv(t, []string{"ports.ubuntu.com"})
	resp, err := client.Get("http://evil.example:" + strconv.Itoa(port) + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get("X-Egress-Denied") == "" {
		t.Fatalf("unlisted host: status %d", resp.StatusCode)
	}
	e.proxy.allowPrivate = false // allowlisted name that resolves to loopback
	resp, err = client.Get("http://ports.ubuntu.com:" + strconv.Itoa(port) + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("private resolution: status %d, want 403", resp.StatusCode)
	}
}
