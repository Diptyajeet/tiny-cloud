package api

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	randv2 "math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/atomicfile"
	"github.com/Diptyajeet/tiny-cloud/internal/pki"
	"github.com/Diptyajeet/tiny-cloud/internal/proxy"
	"github.com/Diptyajeet/tiny-cloud/internal/reconcile"
	"github.com/Diptyajeet/tiny-cloud/internal/secrets"
	"github.com/Diptyajeet/tiny-cloud/internal/store"
	"github.com/Diptyajeet/tiny-cloud/internal/wire"
)

// Names inside the data directory.
const (
	dbFile      = "state.db"
	tokenFile   = "admin.token"
	artifactDir = "artifacts"
	repoDir     = "repos"
	logDir      = "logs"
	hookSocket  = "hook.sock"

	stepEvery    = 200 * time.Millisecond
	keepReleases = 10
)

// Options configure the control plane.
type Options struct {
	Dir       string
	KeyFile   string // master key, kept apart from Dir
	API       string // listen address for users
	Agents    string // listen address for agents
	Hosts     []string
	ProxyDir  string // empty: no proxy
	Domain    string
	PublicURL string // how visitors reach the proxy, for example http://{app}.localhost:8080
	Self      string
	Settings  reconcile.Settings
	Log       *slog.Logger
}

// Server is the control plane.
type Server struct {
	Options
	db   *store.DB
	box  *secrets.Box
	ca   *pki.Authority
	kick chan struct{}
	fail chan error

	mu sync.Mutex // guards c and every use of its state
	c  *reconcile.Controller

	hookMu sync.Mutex
	hooks  map[string]string // one-time hook token -> app
	logMu  sync.Mutex
}

// Open loads the state, creating it on the first start.
func Open(o Options) (*Server, error) {
	for _, d := range []string{o.Dir, filepath.Join(o.Dir, artifactDir), filepath.Join(o.Dir, repoDir), filepath.Join(o.Dir, logDir)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	dbPath := filepath.Join(o.Dir, dbFile)
	_, statErr := os.Stat(dbPath)
	if !secrets.Exists(o.KeyFile) {
		if statErr == nil {
			// Creating a new key here would silently orphan every secret.
			return nil, fmt.Errorf("the master key %s is missing, but %s exists: restore the key", o.KeyFile, dbPath)
		}
		if err := secrets.Create(o.KeyFile); err != nil {
			return nil, err
		}
		o.Log.Info("created the master key; keep a copy in a safe place", "file", o.KeyFile)
	}
	box, err := secrets.Load(o.KeyFile)
	if err != nil {
		return nil, err
	}
	db, err := store.Open(dbPath)
	if err != nil {
		return nil, err
	}
	s := &Server{Options: o, db: db, box: box, kick: make(chan struct{}, 1), fail: make(chan error, 8), hooks: map[string]string{}}
	if err := s.init(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Server) init() error {
	st, err := s.db.Load()
	if err != nil {
		return err
	}
	s.c = reconcile.New(st, s.Settings, randv2.New(randv2.NewPCG(randv2.Uint64(), randv2.Uint64())), time.Now())
	if s.ca, err = s.authority(); err != nil {
		return err
	}
	// A crash while an app was being deleted can leave its secrets behind. A
	// new app of that name must not inherit them.
	all, err := s.db.List(store.Secrets, "")
	if err != nil {
		return err
	}
	for k := range all {
		if app, _, _ := strings.Cut(k, "/"); st.Apps[app] == nil || st.Apps[app].Deleting {
			if _, err := s.db.Delete(store.Secrets, k); err != nil {
				return err
			}
		}
	}
	tokens, err := s.db.List(store.Tokens, "api/")
	if err != nil {
		return err
	}
	if len(tokens) == 0 {
		t := "tc_" + randomHex(32)
		if err := os.WriteFile(filepath.Join(s.Dir, tokenFile), []byte(t+"\n"), 0o600); err != nil {
			return err
		}
		if err := s.db.Put(store.Tokens, "api/"+hash(t), []byte("admin")); err != nil {
			return err
		}
		s.Log.Info("created the admin token", "file", filepath.Join(s.Dir, tokenFile))
	}
	if s.ProxyDir != "" {
		return s.proxyIdentity()
	}
	return nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// hash is enough for tokens: they are random, not chosen by people.
func hash(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func (s *Server) authority() (*pki.Authority, error) {
	cert, err := s.db.Get(store.Keys, "ca.crt")
	if err != nil {
		return nil, err
	}
	if cert != nil {
		sealed, err := s.db.Get(store.Keys, "ca.key")
		if err != nil {
			return nil, err
		}
		key, err := s.box.Open("keys/ca.key", sealed)
		if err != nil {
			return nil, err
		}
		return pki.LoadAuthority(cert, key)
	}
	a, err := pki.NewAuthority("tcloud cluster")
	if err != nil {
		return nil, err
	}
	key, err := a.KeyPEM()
	if err != nil {
		return nil, err
	}
	// The certificate goes last: it marks the pair as complete.
	return a, errors.Join(s.db.Put(store.Keys, "ca.key", s.box.Seal("keys/ca.key", key)), s.db.Put(store.Keys, "ca.crt", a.CertPEM()))
}

func (s *Server) proxyIdentity() error {
	cert, key, err := s.ca.Issue(pki.Request{Name: "proxy", Role: pki.RoleProxy})
	if err != nil {
		return err
	}
	return errors.Join(os.MkdirAll(s.ProxyDir, 0o700),
		atomicfile.Write(filepath.Join(s.ProxyDir, proxy.CAFile), s.ca.CertPEM(), 0o600),
		// One file, because the proxy may be opening a connection right now
		// and must never combine an old key with a new certificate.
		atomicfile.Write(filepath.Join(s.ProxyDir, proxy.IdentityFile), append(cert, key...), 0o600))
}

func (s *Server) wake() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// update runs f on the state and persists the result before returning. An
// error from f must leave the state untouched.
func (s *Server) update(f func(c *reconcile.Controller, now time.Time) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := f(s.c, time.Now()); err != nil {
		return err
	}
	if !s.c.Changed() {
		return nil
	}
	s.wake()
	return s.save()
}

// save must be called with mu held. Memory and disk differ after a failure, so
// the process gives up; a restart continues from what is on disk.
func (s *Server) save() error {
	if err := s.db.Save(s.c.St); err != nil {
		err = fmt.Errorf("could not save state: %w", err)
		select {
		case s.fail <- err:
		default: // the process is already ending
		}
		return err
	}
	return nil
}

func (s *Server) view(f func(c *reconcile.Controller)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s.c)
}

// serverCert proves the control plane to agents. The authority's certificate
// is sent along, because a joining agent only knows its fingerprint.
func (s *Server) serverCert(r pki.Request) (*tls.Certificate, error) {
	cert, key, err := s.ca.Issue(r)
	if err != nil {
		return nil, err
	}
	c, err := tls.X509KeyPair(append(cert, s.ca.CertPEM()...), key)
	return &c, err
}

func isLoopback(addr string) bool {
	h, _, err := net.SplitHostPort(addr)
	ip := net.ParseIP(h)
	return err == nil && (h == "localhost" || ip != nil && ip.IsLoopback())
}

// Run serves until ctx ends.
func (s *Server) Run(ctx context.Context) error {
	defer s.db.Close()
	cert, err := s.serverCert(pki.Request{Name: "server", Role: pki.RoleServer, DNS: []string{pki.ServerName}})
	if err != nil {
		return err
	}
	agentL, err := net.Listen("tcp", s.Agents)
	if err != nil {
		return err
	}
	apiL, err := net.Listen("tcp", s.API)
	if err != nil {
		return err
	}
	scheme := "http"
	if !isLoopback(s.API) {
		// Tokens must not cross a network in clear text.
		req := pki.Request{Name: "api", DNS: []string{pki.ServerName}}
		for _, h := range s.Hosts {
			if ip := net.ParseIP(h); ip != nil {
				req.IPs = append(req.IPs, ip)
			} else {
				req.DNS = append(req.DNS, h)
			}
		}
		c, err := s.serverCert(req)
		if err != nil {
			return err
		}
		apiL = tls.NewListener(apiL, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{*c}})
		scheme = "https"
	}
	sock := filepath.Join(s.Dir, hookSocket)
	if err := os.Remove(sock); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	hookL, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	agentTLS := pki.ServerConfig(s.ca.Cert, func() *tls.Certificate { return cert })
	agentTLS.NextProtos = []string{"h2", "http/1.1"}
	mk := func(h http.Handler) *http.Server {
		return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
			BaseContext: func(net.Listener) context.Context { return ctx },
			ErrorLog:    slog.NewLogLogger(s.Log.Handler(), slog.LevelDebug)}
	}
	agents := mk(s.agentHandler())
	agents.TLSConfig = agentTLS
	servers := map[net.Listener]*http.Server{tls.NewListener(agentL, agentTLS): agents, apiL: mk(s.userHandler()), hookL: mk(s.hookHandler())}
	errs := make(chan error, len(servers))
	for l, h := range servers {
		go func() { errs <- h.Serve(l) }()
	}
	s.Log.Info("control plane running", "api", scheme+"://"+apiL.Addr().String(), "agents", agentL.Addr().String())
	var loops sync.WaitGroup
	lctx, cancel := context.WithCancel(ctx)
	loops.Go(func() { s.reconcileLoop(lctx) })
	if s.ProxyDir != "" {
		loops.Go(func() { s.proxyLoop(lctx) })
	}
	select {
	case err = <-errs:
	case err = <-s.fail:
	case <-ctx.Done():
		err = nil
	}
	cancel()
	loops.Wait()
	for _, h := range servers {
		sctx, done := context.WithTimeout(context.Background(), 2*time.Second)
		_ = h.Shutdown(sctx)
		_ = h.Close()
		done()
	}
	return err
}

func (s *Server) reconcileLoop(ctx context.Context) {
	step, clean := time.NewTicker(stepEvery), time.NewTicker(time.Hour)
	defer step.Stop()
	defer clean.Stop()
	logged := map[string]string{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-step.C:
		case <-s.kick:
		case <-clean.C:
			if err := s.collect(); err != nil {
				s.Log.Error("garbage collection", "error", err)
			}
		}
		s.mu.Lock()
		if s.c.Step(time.Now()) {
			_ = s.save() // a failure ends the process through s.fail
			logged = s.logChanges(logged)
		}
		s.mu.Unlock()
	}
}

// logChanges writes one line for everything that differs from the last call,
// which makes the log a history of the cluster.
func (s *Server) logChanges(old map[string]string) map[string]string {
	now := map[string]string{}
	for id, i := range s.c.St.Instances {
		st := string(i.Phase)
		if i.Phase == store.Ready && !i.Healthy {
			st = "unhealthy"
		}
		now["instance "+id+" on "+i.Node] = st
	}
	for id, d := range s.c.St.Deploys {
		now["deploy "+id+" of "+d.App] = strings.TrimSpace(string(d.Phase) + " " + cmp.Or(d.Error, d.Waiting))
	}
	for name, n := range s.c.St.Nodes {
		now["node "+name] = map[bool]string{true: "offline", false: "online"}[n.Dead]
	}
	for _, k := range slices.Sorted(maps.Keys(now)) {
		if old[k] != now[k] {
			s.Log.Info(k, "state", now[k])
		}
	}
	for _, k := range slices.Sorted(maps.Keys(old)) {
		if _, ok := now[k]; !ok && strings.HasPrefix(k, "instance") {
			s.Log.Info(k, "state", "gone")
		}
	}
	return now
}

// proxyLoop hands the routes to the proxy and collects its load. Sending the
// whole table every time makes lost messages and proxy restarts harmless.
func (s *Server) proxyLoop(ctx context.Context) {
	sock := filepath.Join(s.ProxyDir, proxy.AdminSocket)
	c := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	t := time.NewTicker(stepEvery)
	defer t.Stop()
	up := true
	for {
		var st reconcile.ProxyStatus
		err := wire.Call(ctx, c, http.MethodPut, "http://proxy/routes", s.routeTable(), &st)
		if err == nil {
			_ = s.update(func(c *reconcile.Controller, _ time.Time) error { c.ProxyAck(st); return nil })
		}
		if (err == nil) != up && ctx.Err() == nil {
			up = err == nil
			s.Log.Warn("connection to the proxy changed", "online", up, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) routeTable() wire.RouteTable {
	t := wire.RouteTable{Domain: s.Domain, Apps: map[string][]wire.Route{}}
	s.view(func(c *reconcile.Controller) {
		t.Gen = c.St.Meta.RouteGen
		for app, list := range c.St.Meta.Routes {
			t.Apps[app] = []wire.Route{}
			for _, b := range list {
				r := wire.Route{ID: b.ID, Addr: net.JoinHostPort(b.IP, fmt.Sprint(b.Port)), Node: b.Node}
				if n := c.St.Nodes[b.Node]; n != nil && !n.Direct {
					r.Tunnel = n.Addr
				}
				t.Apps[app] = append(t.Apps[app], r)
			}
		}
	})
	return t
}

// collect removes what no release needs any more.
func (s *Server) collect() error {
	var artifacts map[string]bool
	deploys := map[string]bool{}
	apps := map[string]bool{}
	err := s.update(func(c *reconcile.Controller, _ time.Time) error {
		artifacts = c.PruneReleases(keepReleases)
		for id, d := range c.St.Deploys {
			deploys[id] = true
			if !d.Done() {
				artifacts = nil // a build may be uploading right now
			}
		}
		for n := range c.St.Apps {
			apps[n+".git"] = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	prune := func(dir string, keep map[string]bool) error {
		ents, err := os.ReadDir(filepath.Join(s.Dir, dir))
		if err != nil {
			return err
		}
		for _, e := range ents {
			info, err := e.Info()
			if keep[e.Name()] || err != nil || time.Since(info.ModTime()) < time.Hour {
				continue
			}
			if err := os.RemoveAll(filepath.Join(s.Dir, dir, e.Name())); err != nil {
				return err
			}
		}
		return nil
	}
	if artifacts != nil {
		if err := prune(artifactDir, artifacts); err != nil {
			return err
		}
	}
	return errors.Join(prune(logDir, deploys), prune(repoDir, apps))
}

// secretEnv decrypts the secrets of an app.
func (s *Server) secretEnv(app string) ([]string, error) {
	m, err := s.db.List(store.Secrets, app+"/")
	if err != nil {
		return nil, err
	}
	var out []string
	for k, v := range m {
		p, err := s.box.Open(k, v)
		if err != nil {
			return nil, err
		}
		out = append(out, k[len(app)+1:]+"="+string(p))
	}
	return out, nil
}

// joinToken is stored as a hash; the machine that joins needs the original.
type joinToken struct {
	Hash    string    `json:"hash"`
	Expires time.Time `json:"expires"`
}

func (s *Server) newJoinToken(ttl time.Duration) (JoinToken, error) {
	id, secret := randomHex(6), randomHex(24)
	t := joinToken{Hash: hash(secret), Expires: time.Now().Add(ttl)}
	b, err := json.Marshal(t)
	if err != nil {
		return JoinToken{}, err
	}
	return JoinToken{Token: id + "." + secret + "." + pki.Fingerprint(s.ca.Cert), Expires: t.Expires, Server: s.Agents},
		s.db.Put(store.Tokens, "join/"+id, b)
}
