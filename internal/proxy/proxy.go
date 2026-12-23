// Package proxy sends HTTP requests to app containers. It runs as its own
// process and remembers its routes on disk, so apps stay reachable while the
// control plane restarts.
package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/reconcile"
	"github.com/Diptyajeet/tiny-cloud/internal/wire"
)

const (
	maxBody   = 100 << 20
	routeFile = "routes.json"
	window    = 10 // seconds over which request rates are averaged
)

// Dialer opens a connection to a container.
type Dialer func(ctx context.Context, r wire.Route) (net.Conn, error)

type backend struct {
	wire.Route
	inflight int
	removed  bool
}

type appRoutes struct {
	backends []*backend
	next     int // round robin among equally busy backends
	hits     [window]int
	hitAt    [window]int64
	total    uint64
	failed   uint64
}

// Proxy routes by host name.
type Proxy struct {
	dir string
	log *slog.Logger
	rp  *httputil.ReverseProxy
	now func() time.Time

	mu       sync.Mutex
	table    wire.RouteTable
	apps     map[string]*appRoutes
	backends map[string]*backend // by instance, including draining ones
}

// New creates a proxy and loads the last routes it was given.
func New(dir string, dial Dialer, log *slog.Logger) (*Proxy, error) {
	p := &Proxy{dir: dir, log: log, now: time.Now, apps: map[string]*appRoutes{}, backends: map[string]*backend{}}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			id, _, _ := net.SplitHostPort(addr)
			p.mu.Lock()
			b := p.backends[id]
			var route wire.Route
			if b != nil {
				route = b.Route
			}
			p.mu.Unlock()
			if b == nil {
				return nil, &dialError{errors.New("backend is gone")}
			}
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			c, err := dial(ctx, route)
			if err != nil {
				return nil, &dialError{err}
			}
			return c, nil
		},
		MaxIdleConnsPerHost: 64,
		// Shorter than the 5 seconds after which Node.js closes idle
		// connections; otherwise a request could meet a closing connection.
		IdleConnTimeout:       4 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		DisableCompression:    true,
	}
	p.rp = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetXForwarded() // replaces whatever the client claimed
			r.Out.URL.Scheme = "http"
			r.Out.Host = r.In.Host
		},
		Transport:     &balancer{p, tr},
		FlushInterval: -1,
		ErrorLog:      slog.NewLogLogger(log.Handler(), slog.LevelDebug),
		ErrorHandler:  p.failed,
	}
	b, err := os.ReadFile(filepath.Join(dir, routeFile))
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	var t wire.RouteTable
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, err
	}
	p.install(t)
	return p, nil
}

type dialError struct{ error }

func (e *dialError) Unwrap() error { return e.error }

// Apply installs a newer route table and reports the state after it. Once it
// returns, no new request reaches a backend that is not in the table.
func (p *Proxy) Apply(t wire.RouteTable) (reconcile.ProxyStatus, error) {
	p.mu.Lock()
	fresh := t.Gen > p.table.Gen || t.Gen == p.table.Gen && !sameTable(t, p.table)
	p.mu.Unlock()
	if fresh {
		// Disk first: after a crash the proxy must not fall back to routes
		// whose containers have been stopped because of this answer.
		b, err := json.Marshal(t)
		if err != nil {
			return reconcile.ProxyStatus{}, err
		}
		name := filepath.Join(p.dir, routeFile)
		if err := errors.Join(os.WriteFile(name+".tmp", b, 0o600), os.Rename(name+".tmp", name)); err != nil {
			return reconcile.ProxyStatus{}, err
		}
		p.install(t)
	}
	return p.Status(), nil
}

func sameTable(a, b wire.RouteTable) bool {
	return a.Domain == b.Domain && maps.EqualFunc(a.Apps, b.Apps, slices.Equal)
}

func (p *Proxy) install(t wire.RouteTable) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.table = t
	current := map[string]bool{}
	for name, routes := range t.Apps {
		a := p.apps[name]
		if a == nil {
			a = &appRoutes{}
			p.apps[name] = a
		}
		a.backends = nil
		for _, r := range routes {
			b := p.backends[r.ID]
			if b == nil {
				b = &backend{}
				p.backends[r.ID] = b
			}
			b.Route, b.removed = r, false
			current[r.ID] = true
			a.backends = append(a.backends, b)
		}
	}
	for name := range p.apps {
		if _, ok := t.Apps[name]; !ok {
			delete(p.apps, name)
		}
	}
	for id, b := range p.backends {
		if !current[id] {
			b.removed = true
			if b.inflight == 0 {
				delete(p.backends, id)
			}
		}
	}
}

// Status describes routes and load at one instant.
func (p *Proxy) Status() reconcile.ProxyStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := reconcile.ProxyStatus{Gen: p.table.Gen, InFlight: map[string]int{}, Rate: map[string]float64{}}
	for id, b := range p.backends {
		if b.inflight > 0 {
			s.InFlight[id] = b.inflight
		}
	}
	now := p.now().Unix()
	for name, a := range p.apps {
		n := 0
		for i := range window {
			if now-a.hitAt[i] < window {
				n += a.hits[i]
			}
		}
		s.Rate[name] = float64(n) / window
	}
	return s
}

// Known reports whether host belongs to an app; certificates are only issued
// for such hosts.
func (p *Proxy) Known(host string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.apps[appName(host, p.table.Domain)] != nil
}

func appName(host, domain string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	name, ok := strings.CutSuffix(strings.ToLower(strings.TrimSuffix(host, ".")), "."+domain)
	if !ok || strings.Contains(name, ".") {
		return ""
	}
	return name
}

type requestKey struct{}

// request follows one request through retries.
type request struct {
	app   string
	tried []string
	cur   *backend
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	name := appName(r.Host, p.table.Domain)
	a := p.apps[name]
	if a != nil {
		now := p.now().Unix()
		if i := now % window; a.hitAt[i] != now {
			a.hitAt[i], a.hits[i] = now, 1
		} else {
			a.hits[i]++
		}
		a.total++
	}
	p.mu.Unlock()
	if a == nil {
		http.Error(w, "No app is deployed at this address.", http.StatusNotFound)
		return
	}
	if r.ContentLength > maxBody {
		http.Error(w, "The request body is larger than 100 MB.", http.StatusRequestEntityTooLarge)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	q := &request{app: name}
	defer p.release(q)
	p.rp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestKey{}, q)))
}

// pick chooses the least busy backend that this request has not tried yet and
// returns its id. Backends themselves may only be read with mu held.
func (p *Proxy) pick(q *request) (id string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.apps[q.app]
	if a == nil {
		return "", false
	}
	var best *backend
	for i := range a.backends {
		b := a.backends[(a.next+i)%len(a.backends)]
		if !slices.Contains(q.tried, b.ID) && (best == nil || b.inflight < best.inflight) {
			best = b
		}
	}
	if best == nil {
		return "", false
	}
	a.next++
	best.inflight++
	q.cur = best
	q.tried = append(q.tried, best.ID)
	return best.ID, true
}

func (p *Proxy) release(q *request) {
	if q.cur == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	q.cur.inflight--
	if q.cur.removed && q.cur.inflight == 0 {
		delete(p.backends, q.cur.ID)
	}
	q.cur = nil
}

var errNoBackend = errors.New("no healthy backend")

type balancer struct {
	p  *Proxy
	tr *http.Transport
}

type keepOpen struct{ io.Reader }

func (keepOpen) Close() error { return nil }

// RoundTrip tries other backends when a connection cannot be opened. At that
// point nothing has been sent, so repeating is safe for every method. Errors
// after that are not retried: the app may already have acted on the request.
func (b *balancer) RoundTrip(r *http.Request) (*http.Response, error) {
	q := r.Context().Value(requestKey{}).(*request)
	last := errNoBackend
	for {
		id, ok := b.p.pick(q)
		if !ok {
			return nil, last
		}
		out := r.Clone(r.Context())
		out.URL.Host = id // the transport pools connections per container
		if r.Body != nil && r.Body != http.NoBody {
			out.Body = keepOpen{r.Body} // a failed dial must not close it
		}
		resp, err := b.tr.RoundTrip(out)
		if err == nil {
			return resp, nil
		}
		if !errors.As(err, new(*dialError)) || r.Context().Err() != nil {
			return nil, err
		}
		b.p.log.Debug("backend unreachable, trying another", "app", q.app, "instance", id, "error", err)
		b.p.release(q)
		last = err
	}
}

func (p *Proxy) failed(w http.ResponseWriter, r *http.Request, err error) {
	q := r.Context().Value(requestKey{}).(*request)
	if errors.As(err, new(*http.MaxBytesError)) {
		http.Error(w, "The request body is larger than 100 MB.", http.StatusRequestEntityTooLarge)
		return
	}
	if errors.Is(err, context.Canceled) {
		return // the client went away
	}
	p.mu.Lock()
	if a := p.apps[q.app]; a != nil {
		a.failed++
	}
	p.mu.Unlock()
	p.log.Warn("request failed", "app", q.app, "error", err)
	var ne net.Error
	switch {
	case errors.Is(err, errNoBackend), errors.As(err, new(*dialError)):
		w.Header().Set("Retry-After", "2")
		http.Error(w, "This app is not running at the moment.", http.StatusServiceUnavailable)
	case errors.As(err, &ne) && ne.Timeout():
		http.Error(w, "The app took too long to answer.", http.StatusGatewayTimeout)
	default:
		http.Error(w, "The app closed the connection unexpectedly.", http.StatusBadGateway)
	}
}

// Counts returns total and failed requests by app, for metrics.
func (p *Proxy) Counts() (total, failed map[string]uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	total, failed = map[string]uint64{}, map[string]uint64{}
	for n, a := range p.apps {
		total[n], failed[n] = a.total, a.failed
	}
	return
}
