package internal

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// EgressProxy is a forward proxy for sandbox containers, which sit on an
// internal Docker network with no route out. HTTPS goes through CONNECT
// tunnels; plain-HTTP GET and HEAD (apt and other package mirrors) are
// forwarded too. The sandbox is identified by source IP or token; the
// destination host must match the template's egress_allow list (or the global
// default list). Everything else is refused and logged.
type EgressProxy struct {
	store        *Store
	registry     *TemplateRegistry
	defaultAllow []string

	// Seams for tests.
	lookup       func(ctx context.Context, host string) ([]net.IP, error)
	dial         func(ctx context.Context, network, addr string) (net.Conn, error)
	allowPrivate bool
	allowedPorts []int
}

func NewEgressProxy(store *Store, registry *TemplateRegistry, defaultAllow []string) *EgressProxy {
	d := &net.Dialer{Timeout: 15 * time.Second}
	return &EgressProxy{
		store:        store,
		registry:     registry,
		defaultAllow: defaultAllow,
		lookup: func(ctx context.Context, host string) ([]net.IP, error) {
			return net.DefaultResolver.LookupIP(ctx, "ip", host)
		},
		dial:         d.DialContext,
		allowedPorts: []int{80, 443},
	}
}

// egressHostAllowed reports whether host matches an allowlist entry. An entry
// is an exact hostname or "*.example.com", which matches subdomains but not
// the apex. A bare "*" never matches.
func egressHostAllowed(host string, allow []string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" {
		return false
	}
	for _, a := range allow {
		a = strings.ToLower(strings.TrimSpace(a))
		switch {
		case a == "" || a == "*":
		case strings.HasPrefix(a, "*."):
			if strings.HasSuffix(host, a[1:]) && len(host) > len(a)-1 {
				return true
			}
		case host == a:
			return true
		}
	}
	return false
}

// isPrivateIP reports an address a sandbox must not reach: the same set
// notification webhooks may not (blockedNotifyIP), including 0.0.0.0/8 and
// the 100.64.0.0/10 shared range that Tailscale and other tunnels use.
func isPrivateIP(ip net.IP) bool {
	return ip == nil || blockedNotifyIP(ip)
}

// denyEgress refuses a CONNECT and says why. The sandbox's tools show this
// reply as the answer of the site ("403 Forbidden"), so a bare "egress denied"
// is easily read as the site refusing; the agent must be able to tell that its
// own sandbox blocked the request, and that retrying or guessing is pointless.
func denyEgress(w http.ResponseWriter, reason string) {
	msg := "Blocked by the sandbox network policy, not by the remote site: " + reason +
		". Outbound access is limited to allowed hosts; do not retry, and tell the user the request was blocked."
	w.Header().Set("X-Egress-Denied", reason)
	http.Error(w, msg, http.StatusForbidden)
}

func (p *EgressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	srcHost, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		http.Error(w, "bad remote address", http.StatusBadRequest)
		return
	}
	sb, _ := p.store.IdentifyRequest(r)
	if sb == nil {
		log.Printf("egress proxy: deny %s -> %s: unknown source", srcHost, r.Host)
		http.Error(w, "unknown sandbox", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodConnect {
		p.forwardHTTP(w, r, sb)
		return
	}

	host, portStr, err := net.SplitHostPort(r.Host)
	if err != nil {
		http.Error(w, "bad target", http.StatusBadRequest)
		return
	}
	ips, ok := p.admit(w, r, sb, host, portStr)
	if !ok {
		return
	}

	upstream, err := p.dial(r.Context(), "tcp", net.JoinHostPort(ips[0].String(), portStr))
	if err != nil {
		http.Error(w, "dial failed", http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		upstream.Close()
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		upstream.Close()
		return
	}
	client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	log.Printf("egress proxy: allow sandbox %s (template %s): %s", sb.ID, sb.TemplateID, r.Host)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if n := buf.Reader.Buffered(); n > 0 {
			b, _ := buf.Reader.Peek(n)
			upstream.Write(b)
		}
		io.Copy(upstream, client)
		if tc, ok := upstream.(*net.TCPConn); ok {
			tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		io.Copy(client, upstream)
		if tc, ok := client.(*net.TCPConn); ok {
			tc.CloseWrite()
		}
	}()
	wg.Wait()
	client.Close()
	upstream.Close()
}

// admit applies the egress policy to host:port for sandbox sb: an allowed
// port, a host on the allowlist, and (unless allowPrivate) only public
// addresses. It answers the request itself when it refuses, and returns the
// resolved addresses to dial (dialing them, not the name, keeps a second DNS
// answer from pointing somewhere else).
func (p *EgressProxy) admit(w http.ResponseWriter, r *http.Request, sb *Sandbox, host, portStr string) ([]net.IP, bool) {
	port, _ := strconv.Atoi(portStr)
	var err error

	allow := append([]string(nil), p.defaultAllow...)
	if tmpl := p.registry.Get(sb.TemplateID); tmpl != nil {
		allow = append(allow, tmpl.EgressAllow...)
	}
	portOK := false
	for _, ap := range p.allowedPorts {
		if ap == port {
			portOK = true
		}
	}
	if !portOK || !egressHostAllowed(host, allow) {
		log.Printf("egress proxy: deny sandbox %s (template %s): %s", sb.ID, sb.TemplateID, r.Host)
		reason := fmt.Sprintf("%s is not on the egress allowlist of template %q", host, sb.TemplateID)
		if !portOK {
			reason = fmt.Sprintf("port %d is not allowed", port)
		}
		denyEgress(w, reason)
		return nil, false
	}

	ips := []net.IP{net.ParseIP(host)}
	if ips[0] == nil {
		ips, err = p.lookup(r.Context(), host)
		if err != nil || len(ips) == 0 {
			http.Error(w, "resolve failed", http.StatusBadGateway)
			return nil, false
		}
	}
	if !p.allowPrivate {
		for _, ip := range ips {
			if isPrivateIP(ip) {
				log.Printf("egress proxy: deny sandbox %s: %s resolves to non-public address %s", sb.ID, host, ip)
				denyEgress(w, host+" resolves to a non-public address")
				return nil, false
			}
		}
	}

	return ips, true
}

// hopHeaders are not forwarded (RFC 9110 7.6.1), nor are the sandbox's own
// identity headers.
var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade", IdentityTokenHeader}

// forwardHTTP forwards a plain-HTTP GET or HEAD (absolute-form request URI)
// under the same policy as CONNECT. Redirects are returned to the client,
// which asks the proxy again, so every hop is checked.
func (p *EgressProxy) forwardHTTP(w http.ResponseWriter, r *http.Request, sb *Sandbox) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		log.Printf("egress proxy: deny sandbox %s: %s %s (only CONNECT, GET and HEAD)", sb.ID, r.Method, r.Host)
		http.Error(w, "only CONNECT, and GET or HEAD on http:// URLs, are supported", http.StatusMethodNotAllowed)
		return
	}
	if r.URL == nil || r.URL.Scheme != "http" || r.URL.Host == "" {
		http.Error(w, "plain-HTTP requests must use an absolute http:// URL", http.StatusBadRequest)
		return
	}
	host, portStr := r.URL.Hostname(), r.URL.Port()
	if portStr == "" {
		portStr = "80"
	}
	ips, ok := p.admit(w, r, sb, host, portStr)
	if !ok {
		return
	}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	for _, h := range hopHeaders {
		out.Header.Del(h)
	}
	if c := r.Header.Get("Connection"); c != "" {
		for _, f := range strings.Split(c, ",") {
			out.Header.Del(strings.TrimSpace(f))
		}
	}
	addr := net.JoinHostPort(ips[0].String(), portStr)
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           func(ctx context.Context, network, _ string) (net.Conn, error) { return p.dial(ctx, network, addr) },
		ResponseHeaderTimeout: 60 * time.Second,
		DisableKeepAlives:     true,
	}
	defer tr.CloseIdleConnections()
	resp, err := tr.RoundTrip(out)
	if err != nil {
		http.Error(w, "upstream request failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, h := range hopHeaders {
		resp.Header.Del(h)
	}
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
	log.Printf("egress proxy: allow sandbox %s (template %s): %s http://%s", sb.ID, sb.TemplateID, r.Method, net.JoinHostPort(host, portStr))
}
