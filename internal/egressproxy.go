package internal

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// EgressProxy is an HTTP CONNECT forward proxy for sandbox containers, which
// sit on an internal Docker network with no route out. The sandbox is
// identified by source IP; the destination host must match the template's
// egress_allow list (or the global default list). Everything else is refused
// and logged.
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

func isPrivateIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast()
}

func (p *EgressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	srcHost, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		http.Error(w, "bad remote address", http.StatusBadRequest)
		return
	}
	sb, _ := p.store.GetSandboxByContainerIP(srcHost)
	if sb == nil {
		log.Printf("egress proxy: deny %s -> %s: unknown source", srcHost, r.Host)
		http.Error(w, "unknown sandbox", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodConnect {
		log.Printf("egress proxy: deny sandbox %s: %s %s (only CONNECT is supported)", sb.ID, r.Method, r.Host)
		http.Error(w, "only CONNECT is supported", http.StatusMethodNotAllowed)
		return
	}

	host, portStr, err := net.SplitHostPort(r.Host)
	if err != nil {
		http.Error(w, "bad target", http.StatusBadRequest)
		return
	}
	port, _ := strconv.Atoi(portStr)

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
		http.Error(w, "egress denied", http.StatusForbidden)
		return
	}

	ips := []net.IP{net.ParseIP(host)}
	if ips[0] == nil {
		ips, err = p.lookup(r.Context(), host)
		if err != nil || len(ips) == 0 {
			http.Error(w, "resolve failed", http.StatusBadGateway)
			return
		}
	}
	if !p.allowPrivate {
		for _, ip := range ips {
			if isPrivateIP(ip) {
				log.Printf("egress proxy: deny sandbox %s: %s resolves to non-public address %s", sb.ID, host, ip)
				http.Error(w, "egress denied", http.StatusForbidden)
				return
			}
		}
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
