package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/atomicfile"
	"github.com/Diptyajeet/tiny-cloud/internal/pki"
	"github.com/Diptyajeet/tiny-cloud/internal/runtime"
	"github.com/Diptyajeet/tiny-cloud/internal/wire"
)

// link is the agent's identity and its connection to the control plane.
type link struct {
	base string
	dir  string
	ca   *x509.Certificate
	cert atomic.Pointer[tls.Certificate]
	http *http.Client
}

func newClient(c *tls.Config) *http.Client {
	return &http.Client{Transport: &http.Transport{TLSClientConfig: c, ForceAttemptHTTP2: true, IdleConnTimeout: time.Minute,
		ResponseHeaderTimeout: time.Minute, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext}}
}

// connect loads the machine's certificate, or joins the cluster to get one.
func connect(ctx context.Context, o Options) (*link, error) {
	l := &link{base: "https://" + o.Server, dir: filepath.Join(o.Dir, "identity")}
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		return nil, err
	}
	if _, err := os.Stat(l.file("ca.crt")); errors.Is(err, os.ErrNotExist) {
		if o.Token == "" {
			return nil, errors.New("this machine has not joined yet: create a token with \"tcloud nodes token\" and pass it with --token-file")
		}
		if err := l.join(ctx, o); err != nil {
			return nil, fmt.Errorf("join: %w", err)
		}
	}
	b, err := os.ReadFile(l.file("ca.crt"))
	if err != nil {
		return nil, err
	}
	if l.ca, err = pki.ParseCert(b); err != nil {
		return nil, err
	}
	if err := l.load(); err != nil {
		return nil, err
	}
	l.http = newClient(pki.ClientConfig(l.ca, l.cert.Load, pki.ServerName))
	return l, nil
}

func (l *link) file(n string) string { return filepath.Join(l.dir, n) }

func (l *link) load() error {
	c, err := tls.LoadX509KeyPair(l.file("agent.crt"), l.file("agent.key"))
	if err != nil {
		return err
	}
	l.cert.Store(&c)
	return nil
}

// join trusts the server only if it presents the authority whose fingerprint
// is part of the token, so nobody in between can hand out another one.
func (l *link) join(ctx context.Context, o Options) error {
	i := strings.LastIndexByte(o.Token, '.')
	if i < 0 {
		return errors.New("malformed token")
	}
	want := o.Token[i+1:]
	var ca *x509.Certificate
	c := newClient(&tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, VerifyConnection: func(s tls.ConnectionState) error {
		last := s.PeerCertificates[len(s.PeerCertificates)-1]
		if pki.Fingerprint(last) != want {
			return errors.New("the server is not the one that created this token")
		}
		roots := x509.NewCertPool()
		roots.AddCert(last)
		if _, err := s.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: roots, DNSName: pki.ServerName}); err != nil {
			return err
		}
		ca = last
		return nil
	}})
	defer c.CloseIdleConnections()
	key, err := pki.NewKey()
	if err != nil {
		return err
	}
	csr, err := pki.NewCSR(key)
	if err != nil {
		return err
	}
	var r wire.CertReply
	if err := wire.Call(ctx, c, http.MethodPost, l.base+"/v1/join", wire.JoinRequest{Token: o.Token, Name: o.Name, CSR: csr}, &r); err != nil {
		return err
	}
	pem, err := pki.KeyPEM(key)
	if err != nil {
		return err
	}
	return errors.Join(atomicfile.Write(l.file("agent.key"), pem, 0o600), atomicfile.Write(l.file("agent.crt"), []byte(r.Cert), 0o644),
		atomicfile.Write(l.file("ca.crt"), pki.CertPEM(ca), 0o644)) // last: its presence means "joined"
}

// renew replaces the certificate when two thirds of its life have passed.
func (l *link) renew(ctx context.Context) error {
	leaf := l.cert.Load().Leaf
	if time.Until(leaf.NotAfter) > leaf.NotAfter.Sub(leaf.NotBefore)/3 {
		return nil
	}
	b, err := os.ReadFile(l.file("agent.key"))
	if err != nil {
		return err
	}
	key, err := pki.ParseKey(b)
	if err != nil {
		return err
	}
	csr, err := pki.NewCSR(key)
	if err != nil {
		return err
	}
	var r wire.CertReply
	if err := l.call(ctx, http.MethodPost, "/v1/renew", wire.JoinRequest{CSR: csr}, &r); err != nil {
		return err
	}
	if err := atomicfile.Write(l.file("agent.crt"), []byte(r.Cert), 0o644); err != nil {
		return err
	}
	return l.load()
}

func (l *link) call(ctx context.Context, method, path string, in, out any) error {
	return wire.Call(ctx, l.http, method, l.base+path, in, out)
}

func (l *link) open(ctx context.Context, path string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.base+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := l.http.Do(req)
	if err != nil {
		return nil, err
	}
	if err := wire.CheckResponse(resp); err != nil {
		return nil, err
	}
	return resp.Body, nil
}

func (l *link) send(ctx context.Context, method, path string, r io.Reader, size int64) error {
	req, err := http.NewRequestWithContext(ctx, method, l.base+path, io.NopCloser(r))
	if err != nil {
		return err
	}
	req.ContentLength = size
	resp, err := l.http.Do(req)
	if err != nil {
		return err
	}
	if err := wire.CheckResponse(resp); err != nil {
		return err
	}
	return resp.Body.Close()
}

func (l *link) upload(ctx context.Context, path string, f *os.File, size int64) (err error) {
	for i := range 3 {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if err = l.send(ctx, http.MethodPut, path, f, size); err == nil || ctx.Err() != nil {
			return err
		}
		time.Sleep(time.Second << i)
	}
	return err
}

// serve answers the proxy and the control plane over mutual TLS.
func (a *agent) serve(errs chan<- error) (stop func(), err error) {
	l, err := net.Listen("tcp", a.Listen)
	if err != nil {
		return nil, err
	}
	m := http.NewServeMux()
	allow := func(h func(http.ResponseWriter, *http.Request, *worker), roles ...string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if _, err := pki.Peer(r.TLS, roles...); err != nil {
				wire.WriteJSON(w, http.StatusForbidden, wire.Error{Error: err.Error()})
				return
			}
			a.mu.Lock()
			wk := a.workers[r.PathValue("id")]
			a.mu.Unlock()
			if wk == nil {
				wire.WriteJSON(w, http.StatusNotFound, wire.Error{Error: "no such container on this machine"})
				return
			}
			h(w, r, wk)
		}
	}
	m.HandleFunc("GET /v1/tunnel/{id}", allow(func(w http.ResponseWriter, r *http.Request, wk *worker) {
		a.mu.Lock()
		ip := wk.item.IP
		a.mu.Unlock()
		c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(r.Context(), "tcp", net.JoinHostPort(ip, strconv.Itoa(wk.Config.Port)))
		if err != nil || ip == "" {
			wire.WriteJSON(w, http.StatusBadGateway, wire.Error{Error: "the container does not accept connections"})
			return
		}
		wire.ServeTunnel(w, r, c)
	}, pki.RoleProxy))
	m.HandleFunc("GET /v1/logs/{id}", allow(func(w http.ResponseWriter, r *http.Request, wk *worker) {
		n, err := strconv.Atoi(r.URL.Query().Get("tail"))
		if err != nil {
			n = -1
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_ = runtime.TailLogs(r.Context(), a.rt.LogPath(wk.ID), n, r.URL.Query().Get("follow") == "1", func() bool {
			i, err := a.rt.Inspect(wk.ID)
			return err != nil || i.Status == runtime.Exited
		}, flushWriter{w, http.NewResponseController(w)})
	}, pki.RoleServer))
	// HTTP/1.1 only: tunnels need to take over their connection.
	cfg := pki.ServerConfig(a.link.ca, a.link.cert.Load)
	cfg.NextProtos = []string{"http/1.1"}
	s := &http.Server{Handler: m, ReadHeaderTimeout: 10 * time.Second, ErrorLog: slog.NewLogLogger(a.Log.Handler(), slog.LevelDebug)}
	go func() {
		if err := s.Serve(tls.NewListener(l, cfg)); !errors.Is(err, http.ErrServerClosed) {
			errs <- err
		}
	}()
	return func() { _ = s.Close() }, nil
}

type flushWriter struct {
	io.Writer
	c *http.ResponseController
}

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.Writer.Write(p)
	if err == nil {
		err = f.c.Flush()
	}
	return n, err
}
