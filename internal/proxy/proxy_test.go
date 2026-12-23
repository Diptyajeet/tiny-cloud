package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/testutil"
	"github.com/Diptyajeet/tiny-cloud/internal/wire"
)

func plainDial(ctx context.Context, r wire.Route) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "tcp", r.Addr)
}

func newProxy(t *testing.T) (*Proxy, *httptest.Server) {
	p, err := New(t.TempDir(), plainDial, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(p)
	t.Cleanup(s.Close)
	return p, s
}

func app(t *testing.T, h http.HandlerFunc) string {
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.Listener.Addr().String()
}

func say(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, s) }
}

func table(gen uint64, routes ...string) wire.RouteTable {
	t := wire.RouteTable{Gen: gen, Domain: "localhost", Apps: map[string][]wire.Route{"web": {}}}
	for i := 0; i < len(routes); i += 2 {
		t.Apps["web"] = append(t.Apps["web"], wire.Route{ID: routes[i], Addr: routes[i+1]})
	}
	return t
}

func do(t *testing.T, s *httptest.Server, host, method string, body io.Reader) (int, string, http.Header) {
	t.Helper()
	r, _ := http.NewRequest(method, s.URL+"/x", body)
	r.Host = host
	r.Header.Set("X-Forwarded-For", "6.6.6.6")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func TestRoutingAndBalancing(t *testing.T) {
	p, s := newProxy(t)
	if c, _, _ := do(t, s, "web.localhost", "GET", nil); c != 404 {
		t.Errorf("unknown app: %d", c)
	}
	p.Apply(table(1, "a", app(t, say("a")), "b", app(t, say("b"))))
	got := map[string]int{}
	for range 20 {
		_, b, _ := do(t, s, "WEB.localhost:8080", "GET", nil)
		got[b]++
	}
	if got["a"] != 10 || got["b"] != 10 {
		t.Errorf("not balanced: %v", got)
	}
	for _, h := range []string{"localhost", "x.web.localhost", "web.evil.com", "evilweb.localhost", ""} {
		if c, _, _ := do(t, s, h, "GET", nil); c != 404 && h != "" {
			t.Errorf("%q: %d", h, c)
		}
	}
	p.Apply(table(2))
	if c, _, h := do(t, s, "web.localhost", "GET", nil); c != 503 || h.Get("Retry-After") == "" {
		t.Errorf("no backends: %d", c)
	}
}

func TestDeadBackendIsSkippedForEveryMethod(t *testing.T) {
	p, s := newProxy(t)
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := l.Addr().String()
	l.Close()
	alive := app(t, func(w http.ResponseWriter, r *http.Request) { io.Copy(w, r.Body) })
	p.Apply(table(1, "dead", dead, "ok", alive))
	for range 6 {
		if c, b, _ := do(t, s, "web.localhost", "POST", strings.NewReader("payload")); c != 200 || b != "payload" {
			t.Fatalf("%d %q", c, b)
		}
	}
}

func TestForwardedHeadersCannotBeForged(t *testing.T) {
	p, s := newProxy(t)
	p.Apply(table(1, "a", app(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.Header.Get("X-Forwarded-For"), " ", r.Host)
	})))
	if _, b, _ := do(t, s, "web.localhost", "GET", nil); b != "127.0.0.1 web.localhost" {
		t.Errorf("%q", b)
	}
}

func TestBodyLimit(t *testing.T) {
	p, s := newProxy(t)
	p.Apply(table(1, "a", app(t, func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body) })))
	r, _ := http.NewRequest("POST", s.URL, io.LimitReader(zeros{}, maxBody+1))
	r.Host = "web.localhost"
	r.ContentLength = maxBody + 1
	resp, err := http.DefaultClient.Do(r)
	if err == nil && resp.StatusCode != 413 {
		t.Errorf("status %d", resp.StatusCode)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestDraining(t *testing.T) {
	p, s := newProxy(t)
	entered, finish := make(chan bool), make(chan bool)
	slow := app(t, func(w http.ResponseWriter, _ *http.Request) { entered <- true; <-finish; io.WriteString(w, "slow") })
	p.Apply(table(1, "old", slow))
	res := make(chan string)
	go func() { _, b, _ := do(t, s, "web.localhost", "GET", nil); res <- b }()
	<-entered
	st, _ := p.Apply(table(2, "new", app(t, say("new"))))
	if st.Gen != 2 || st.InFlight["old"] != 1 {
		t.Errorf("draining backend not reported: %+v", st)
	}
	if _, b, _ := do(t, s, "web.localhost", "GET", nil); b != "new" {
		t.Errorf("new request went to %q", b)
	}
	if st, _ := p.Apply(table(1, "old", slow)); st.Gen != 2 {
		t.Error("an older table replaced a newer one")
	}
	finish <- true
	if b := <-res; b != "slow" {
		t.Errorf("request in flight was cut: %q", b)
	}
	// The client may have its answer a moment before the proxy is done with
	// the request; counting too long is the safe direction.
	testutil.Eventually(t, 5*time.Second, "all requests to be done", func() bool { return len(p.Status().InFlight) == 0 })
}

func TestWebSocketStyleUpgrade(t *testing.T) {
	p, s := newProxy(t)
	p.Apply(table(1, "a", app(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Upgrade", r.Header.Get("Upgrade"))
		w.WriteHeader(101)
		c, rw, _ := http.NewResponseController(w).Hijack()
		defer c.Close()
		line, _ := rw.ReadString('\n')
		io.WriteString(c, "echo "+line)
	})))
	c, err := net.Dial("tcp", s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "GET / HTTP/1.1\r\nHost: web.localhost\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != 101 {
		t.Fatal(resp, err)
	}
	if p.Status().InFlight["a"] != 1 {
		t.Error("an open connection must count as in flight")
	}
	io.WriteString(c, "hi\n")
	if l, _ := br.ReadString('\n'); l != "echo hi\n" {
		t.Errorf("%q", l)
	}
}

func TestRoutesSurviveRestart(t *testing.T) {
	d := t.TempDir()
	p, _ := New(d, plainDial, slog.New(slog.DiscardHandler))
	p.Apply(table(7, "a", app(t, say("still here"))))
	q, err := New(d, plainDial, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(q)
	defer s.Close()
	if _, b, _ := do(t, s, "web.localhost", "GET", nil); b != "still here" {
		t.Errorf("%q", b)
	}
}

// Backends come and go in the order the reconciler uses while clients hammer
// the proxy. Not one request may fail.
func TestRollingChangeDropsNothing(t *testing.T) {
	p, s := newProxy(t)
	mk := func(n int) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			fmt.Fprint(w, n)
		}))
	}
	live := []*httptest.Server{mk(0), mk(1)}
	ids := []string{"i0", "i1"}
	push := func(gen int) {
		var a []string
		for i, l := range live {
			a = append(a, ids[i], l.Listener.Addr().String())
		}
		p.Apply(table(uint64(gen), a...))
	}
	push(1)
	stop := make(chan bool)
	var ok, bad atomic.Int64
	var wg sync.WaitGroup
	cl := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 16}}
	for range 8 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				r, _ := http.NewRequest("POST", s.URL, strings.NewReader("x"))
				r.Host = "web.localhost"
				resp, err := cl.Do(r)
				if err != nil || resp.StatusCode != 200 {
					bad.Add(1)
				} else {
					ok.Add(1)
				}
				if err == nil {
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
			}
		})
	}
	for n := 2; n < 40; n++ {
		old, oldID := live[0], ids[0]
		live, ids = append(live, mk(n)), append(ids, fmt.Sprint("i", n))
		push(2 * n)
		live, ids = live[1:], ids[1:]
		push(2*n + 1)
		for end := time.Now().Add(5 * time.Second); p.Status().InFlight[oldID] > 0; {
			if time.Now().After(end) {
				t.Fatal("never drained")
			}
			time.Sleep(time.Millisecond)
		}
		old.CloseClientConnections()
		old.Close()
	}
	close(stop)
	wg.Wait()
	if bad.Load() != 0 || ok.Load() < 100 {
		t.Errorf("%d requests failed, %d succeeded", bad.Load(), ok.Load())
	}
	t.Logf("%d requests, 0 failed", ok.Load())
	for _, l := range live {
		l.Close()
	}
}

func TestLocalHTTPS(t *testing.T) {
	p, _ := newProxy(t)
	p.Apply(table(1, "a", app(t, say("secure"))))
	cfg, err := localCerts(p, p.dir)
	if err != nil {
		t.Fatal(err)
	}
	l, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: p, ErrorLog: slog.NewLogLogger(slog.DiscardHandler, 0)}
	go func() {
		if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	}()
	defer srv.Close()
	roots := x509.NewCertPool()
	get := func() (string, error) {
		c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots},
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("tcp", l.Addr().String())
			}}}
		resp, err := c.Get("https://web.localhost/")
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b), nil
	}
	if _, err := get(); err == nil {
		t.Error("trusted without the authority")
	}
	ca, err := os.ReadFile(filepath.Join(p.dir, LocalCAFile))
	if err != nil {
		t.Fatal(err)
	}
	roots.AppendCertsFromPEM(ca)
	if b, err := get(); err != nil || b != "secure" {
		t.Errorf("%q %v", b, err)
	}
	if _, err := tls.Dial("tcp", l.Addr().String(), &tls.Config{ServerName: "other.localhost", InsecureSkipVerify: true}); err == nil {
		t.Error("certificate issued for an unknown host")
	}
}
