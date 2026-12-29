package internal

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// HostCredentials is the secret material for reaching a remote Docker daemon.
// It is stored encrypted in the credential store (service host:<id>), is write
// only through the hosts API, and must never be logged, returned or passed into
// a sandbox. String and GoString redact it so a stray %v prints nothing useful.
type HostCredentials struct {
	// docker-ssh
	SSHPrivateKey string `json:"ssh_private_key,omitempty"` // PEM
	SSHPassphrase string `json:"ssh_passphrase,omitempty"`
	SSHHostKey    string `json:"ssh_host_key,omitempty"` // authorized_keys format public key of the server (pinned)
	// docker-tls
	TLSCA   string `json:"tls_ca,omitempty"`   // PEM
	TLSCert string `json:"tls_cert,omitempty"` // PEM
	TLSKey  string `json:"tls_key,omitempty"`  // PEM
}

func (HostCredentials) String() string   { return "HostCredentials{redacted}" }
func (HostCredentials) GoString() string { return "HostCredentials{redacted}" }

// Validate checks that the credential carries what the kind needs.
func (c *HostCredentials) Validate(kind string) error {
	switch kind {
	case HostKindDockerSSH:
		if c.SSHPrivateKey == "" || c.SSHHostKey == "" {
			return fmt.Errorf("%w: an ssh host needs ssh_private_key and ssh_host_key (the server's public key, pinned)", ErrInvalidHost)
		}
		if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(c.SSHHostKey)); err != nil {
			return fmt.Errorf("%w: ssh_host_key is not a public key in authorized_keys format", ErrInvalidHost)
		}
		if _, err := c.signer(); err != nil {
			return fmt.Errorf("%w: ssh_private_key cannot be read (wrong passphrase or format)", ErrInvalidHost)
		}
	case HostKindDockerTLS:
		if c.TLSCA == "" || c.TLSCert == "" || c.TLSKey == "" {
			return fmt.Errorf("%w: a tls host needs tls_ca, tls_cert and tls_key", ErrInvalidHost)
		}
		if _, err := c.tlsConfig(""); err != nil {
			return fmt.Errorf("%w: TLS material cannot be read", ErrInvalidHost)
		}
	default:
		return fmt.Errorf("%w: this kind takes no credential", ErrInvalidHost)
	}
	return nil
}

func (c *HostCredentials) signer() (ssh.Signer, error) {
	if c.SSHPassphrase != "" {
		return ssh.ParsePrivateKeyWithPassphrase([]byte(c.SSHPrivateKey), []byte(c.SSHPassphrase))
	}
	return ssh.ParsePrivateKey([]byte(c.SSHPrivateKey))
}

func (c *HostCredentials) tlsConfig(serverName string) (*tls.Config, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(c.TLSCA)) {
		return nil, errors.New("no CA certificate found")
	}
	cert, err := tls.X509KeyPair([]byte(c.TLSCert), []byte(c.TLSKey))
	if err != nil {
		return nil, errors.New("client certificate and key do not match")
	}
	return &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12, ServerName: serverName}, nil
}

// SaveHostCredentials stores (replacing) a host's credential.
func SaveHostCredentials(cs CredentialStore, hostID string, c *HostCredentials) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	svc := HostCredentialService(hostID)
	if err := cs.DeleteCredential(svc); err != nil {
		return err
	}
	// AllowedTemplates stays empty: no template, and so no sandbox, may use it.
	return cs.CreateCredential(&Credential{ServiceName: svc, AuthType: "host", Token: b, AllowedTemplates: []string{}, Scopes: json.RawMessage(`{}`)})
}

// LoadHostCredentials reads a host's credential (nil, nil when none is stored).
func LoadHostCredentials(cs CredentialStore, hostID string) (*HostCredentials, error) {
	c, err := cs.GetCredential(HostCredentialService(hostID))
	if err != nil || c == nil {
		return nil, err
	}
	var out HostCredentials
	if err := json.Unmarshal(c.Token, &out); err != nil {
		return nil, errors.New("stored host credential is unreadable")
	}
	return &out, nil
}

// transport implementations ---------------------------------------------------

type httpDockerTransport struct {
	client *http.Client
	base   string
}

func (t *httpDockerTransport) Do(req *http.Request) (*http.Response, error) { return t.client.Do(req) }
func (t *httpDockerTransport) BaseURL() string                              { return t.base }

// NewDockerTransport builds the real transport for a host: mutual TLS to a
// tcp:// endpoint, or an SSH connection that dials the daemon's unix socket.
func NewDockerTransport(h *Host, c *HostCredentials) (DockerTransport, error) {
	if c == nil {
		return nil, fmt.Errorf("host %q has no credential stored", h.Name)
	}
	u, err := url.Parse(h.Endpoint)
	if err != nil {
		return nil, err
	}
	switch h.Kind {
	case HostKindDockerTLS:
		cfg, err := c.tlsConfig(u.Hostname())
		if err != nil {
			return nil, errors.New("TLS material cannot be read")
		}
		port := u.Port()
		if port == "" {
			port = "2376"
		}
		tr := &http.Transport{TLSClientConfig: cfg, MaxIdleConnsPerHost: 4, IdleConnTimeout: 90 * time.Second}
		return &httpDockerTransport{client: &http.Client{Transport: tr}, base: "https://" + net.JoinHostPort(u.Hostname(), port)}, nil
	case HostKindDockerSSH:
		d, err := newSSHDialer(u, c, h.Options.DockerSocket)
		if err != nil {
			return nil, err
		}
		tr := &http.Transport{DialContext: d.dialContext, MaxIdleConnsPerHost: 4, IdleConnTimeout: 60 * time.Second}
		return &httpDockerTransport{client: &http.Client{Transport: tr}, base: "http://docker"}, nil
	}
	return nil, fmt.Errorf("kind %q has no Docker transport", h.Kind)
}

// sshDialer keeps one SSH connection and dials the Docker socket through it.
type sshDialer struct {
	addr   string
	sock   string
	config *ssh.ClientConfig
	mu     sync.Mutex
	client *ssh.Client
}

func newSSHDialer(u *url.URL, c *HostCredentials, sock string) (*sshDialer, error) {
	signer, err := c.signer()
	if err != nil {
		return nil, errors.New("ssh private key cannot be read")
	}
	hostKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(c.SSHHostKey))
	if err != nil {
		return nil, errors.New("ssh host key cannot be read")
	}
	port := u.Port()
	if port == "" {
		port = "22"
	}
	if sock == "" {
		sock = "/var/run/docker.sock"
	}
	return &sshDialer{
		addr: net.JoinHostPort(u.Hostname(), port),
		sock: sock,
		config: &ssh.ClientConfig{
			User:            u.User.Username(),
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
			HostKeyCallback: ssh.FixedHostKey(hostKey), // pinned: never InsecureIgnoreHostKey
			Timeout:         15 * time.Second,
		},
	}, nil
}

func (d *sshDialer) conn() (*ssh.Client, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.client != nil {
		return d.client, nil
	}
	cl, err := ssh.Dial("tcp", d.addr, d.config)
	if err != nil {
		return nil, fmt.Errorf("ssh connect: %w", err)
	}
	d.client = cl
	return cl, nil
}

func (d *sshDialer) reset(cl *ssh.Client) {
	d.mu.Lock()
	if d.client == cl {
		d.client = nil
	}
	d.mu.Unlock()
	cl.Close()
}

func (d *sshDialer) dialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	for attempt := 0; ; attempt++ {
		cl, err := d.conn()
		if err != nil {
			return nil, err
		}
		c, err := cl.Dial("unix", d.sock)
		if err == nil {
			return c, nil
		}
		d.reset(cl) // the connection may have dropped; retry once with a fresh one
		if attempt >= 1 || ctx.Err() != nil {
			return nil, fmt.Errorf("ssh dial docker socket: %w", err)
		}
	}
}

// NewRemoteDockerFactory returns the RuntimeFactory that builds a RemoteDocker
// for docker-ssh and docker-tls hosts from the credential store.
func NewRemoteDockerFactory(cs CredentialStore, deps RemoteDockerDeps) RuntimeFactory {
	return func(h *Host) (ContainerRuntime, error) {
		if cs == nil {
			return nil, errors.New("credential store unavailable (set CREDENTIAL_MASTER_KEY)")
		}
		creds, err := LoadHostCredentials(cs, h.ID)
		if err != nil {
			return nil, errors.New("host credential cannot be read")
		}
		tr, err := NewDockerTransport(h, creds)
		if err != nil {
			return nil, err
		}
		return NewRemoteDocker(h, tr, deps), nil
	}
}
