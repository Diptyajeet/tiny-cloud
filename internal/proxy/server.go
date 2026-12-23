package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"

	"github.com/Diptyajeet/tiny-cloud/internal/pki"
	"github.com/Diptyajeet/tiny-cloud/internal/wire"
)

// Files the control plane places in the proxy's directory.
const (
	AdminSocket = "admin.sock"
	CAFile      = "ca.crt"
	// IdentityFile holds the proxy's certificate and private key.
	IdentityFile = "client.pem"
	// LocalCAFile is the authority for development certificates. Import it
	// into a browser to visit apps over HTTPS without a warning.
	LocalCAFile = "local-ca.crt"
	localKey    = "local-ca.key"
)

// Options configure the proxy process.
type Options struct {
	Dir       string
	HTTP      string // listen address
	HTTPS     string // empty turns HTTPS off
	ACMEURL   string // empty uses the local authority
	ACMEEmail string
	ACMERoot  string // extra root certificate, for a test ACME server
	Redirect  bool   // send HTTP visitors to HTTPS
	Log       *slog.Logger
}

// tunnelDialer connects directly, or through the container's agent.
func tunnelDialer(dir string) Dialer {
	return func(ctx context.Context, r wire.Route) (net.Conn, error) {
		if r.Tunnel == "" {
			return (&net.Dialer{}).DialContext(ctx, "tcp", r.Addr)
		}
		// Read for every new connection, so renewed certificates are used.
		caPEM, err := os.ReadFile(filepath.Join(dir, CAFile))
		if err != nil {
			return nil, err
		}
		ca, err := pki.ParseCert(caPEM)
		if err != nil {
			return nil, err
		}
		id, err := os.ReadFile(filepath.Join(dir, IdentityFile))
		if err != nil {
			return nil, err
		}
		cert, err := tls.X509KeyPair(id, id)
		if err != nil {
			return nil, err
		}
		cfg := pki.ClientConfig(ca, func() *tls.Certificate { return &cert }, pki.NodeName(r.Node))
		return wire.DialTunnel(ctx, r.Tunnel, r.ID, cfg)
	}
}

// Run serves until ctx ends, then lets running requests finish.
func Run(ctx context.Context, o Options) error {
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return err
	}
	p, err := New(o.Dir, tunnelDialer(o.Dir), o.Log)
	if err != nil {
		return err
	}
	sock := filepath.Join(o.Dir, AdminSocket)
	if err := os.Remove(sock); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	admin, err := net.Listen("unix", sock) // inside a 0700 directory
	if err != nil {
		return err
	}
	var handler http.Handler = p
	var tc *tls.Config
	if o.HTTPS != "" {
		if handler, tc, err = tlsSetup(p, o); err != nil {
			return err
		}
	}
	httpL, err := net.Listen("tcp", o.HTTP)
	if err != nil {
		return err
	}
	mk := func(h http.Handler) *http.Server {
		return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
			MaxHeaderBytes: 64 << 10, ErrorLog: slog.NewLogLogger(o.Log.Handler(), slog.LevelDebug)}
	}
	type pair struct {
		s *http.Server
		l net.Listener
	}
	servers := []pair{{mk(adminHandler(p)), admin}, {mk(handler), httpL}}
	o.Log.Info("proxy listening", "http", httpL.Addr().String(), "https", o.HTTPS)
	if tc != nil {
		l, err := net.Listen("tcp", o.HTTPS)
		if err != nil {
			return err
		}
		s := mk(p)
		s.TLSConfig = tc
		servers = append(servers, pair{s, tls.NewListener(l, tc)})
	}
	errs := make(chan error, len(servers))
	for _, s := range servers {
		go func() { errs <- s.s.Serve(s.l) }()
	}
	select {
	case err = <-errs:
	case <-ctx.Done():
		err = nil
	}
	sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, s := range servers {
		wg.Go(func() { _ = s.s.Shutdown(sctx) })
	}
	wg.Wait()
	return err
}

func adminHandler(p *Proxy) http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("PUT /routes", func(w http.ResponseWriter, r *http.Request) {
		var t wire.RouteTable
		if err := wire.ReadJSON(w, r, &t); err != nil {
			wire.WriteJSON(w, http.StatusBadRequest, wire.Error{Error: err.Error()})
			return
		}
		s, err := p.Apply(t)
		if err != nil {
			wire.WriteJSON(w, http.StatusInternalServerError, wire.Error{Error: err.Error()})
			return
		}
		wire.WriteJSON(w, http.StatusOK, s)
	})
	m.HandleFunc("GET /counts", func(w http.ResponseWriter, _ *http.Request) {
		total, failed := p.Counts()
		wire.WriteJSON(w, http.StatusOK, map[string]any{"total": total, "failed": failed})
	})
	return m
}

func tlsSetup(p *Proxy, o Options) (http.Handler, *tls.Config, error) {
	var h http.Handler = p
	if o.Redirect {
		_, port, err := net.SplitHostPort(o.HTTPS)
		if err != nil {
			return nil, nil, err
		}
		h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !p.Known(r.Host) {
				http.NotFound(w, r)
				return
			}
			host := r.Host
			if x, _, err := net.SplitHostPort(host); err == nil {
				host = x
			}
			if port != "443" {
				host = net.JoinHostPort(host, port)
			}
			http.Redirect(w, r, "https://"+host+r.URL.RequestURI(), http.StatusPermanentRedirect)
		})
	}
	if o.ACMEURL == "" {
		c, err := localCerts(p, o.Dir)
		return h, c, err
	}
	client := &acme.Client{DirectoryURL: o.ACMEURL}
	if o.ACMERoot != "" {
		b, err := os.ReadFile(o.ACMERoot)
		if err != nil {
			return nil, nil, err
		}
		root, err := pki.ParseCert(b)
		if err != nil {
			return nil, nil, err
		}
		cfg := pki.ClientConfig(root, func() *tls.Certificate { return &tls.Certificate{} }, "")
		client.HTTPClient = &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}, Timeout: 30 * time.Second}
	}
	m := &autocert.Manager{Prompt: autocert.AcceptTOS, Email: o.ACMEEmail, Client: client,
		Cache: autocert.DirCache(filepath.Join(o.Dir, "acme")),
		HostPolicy: func(_ context.Context, host string) error {
			if !p.Known(host) {
				return fmt.Errorf("no app is deployed at %q", host)
			}
			return nil
		}}
	c := m.TLSConfig()
	c.MinVersion = tls.VersionTLS12
	return m.HTTPHandler(h), c, nil
}

// localCerts signs certificates on demand with an authority made for this
// machine and restricted to the platform's domain.
func localCerts(p *Proxy, dir string) (*tls.Config, error) {
	var (
		mu    sync.Mutex
		ca    *pki.Authority
		cache = map[string]*tls.Certificate{}
	)
	loadCA := func() error {
		if ca != nil {
			return nil
		}
		cp, kp := filepath.Join(dir, LocalCAFile), filepath.Join(dir, localKey)
		cert, err1 := os.ReadFile(cp)
		key, err2 := os.ReadFile(kp)
		if err1 == nil && err2 == nil {
			var err error
			ca, err = pki.LoadAuthority(cert, key)
			return err
		}
		p.mu.Lock()
		domain := p.table.Domain
		p.mu.Unlock()
		a, err := pki.NewAuthority("tcloud development ("+domain+")", domain)
		if err != nil {
			return err
		}
		if key, err = a.KeyPEM(); err != nil {
			return err
		}
		if err := errors.Join(os.WriteFile(kp, key, 0o600), os.WriteFile(cp, a.CertPEM(), 0o644)); err != nil {
			return err
		}
		ca = a
		return nil
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"},
		GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if !p.Known(h.ServerName) { // also keeps the cache bounded
				return nil, fmt.Errorf("no app is deployed at %q", h.ServerName)
			}
			mu.Lock()
			defer mu.Unlock()
			if c := cache[h.ServerName]; c != nil && time.Until(c.Leaf.NotAfter) > 24*time.Hour {
				return c, nil
			}
			if err := loadCA(); err != nil {
				return nil, err
			}
			cert, key, err := ca.Issue(pki.Request{Name: h.ServerName, DNS: []string{h.ServerName}})
			if err != nil {
				return nil, err
			}
			c, err := tls.X509KeyPair(cert, key)
			if err != nil {
				return nil, err
			}
			cache[h.ServerName] = &c
			return &c, nil
		}}, nil
}
