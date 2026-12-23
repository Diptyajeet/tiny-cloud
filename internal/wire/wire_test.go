package wire

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// An app that never notices a half-closed connection must not keep it alive.
func TestTunnelClosesBackendWhenCallerLeaves(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	apps := make(chan net.Conn, 1)
	go func() {
		if c, err := l.Accept(); err == nil {
			apps <- c
		}
	}()
	ended := make(chan struct{})
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(ended)
		b, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Error(err)
			return
		}
		ServeTunnel(w, r, b)
	}))
	defer s.Close()
	c, err := DialTunnel(t.Context(), s.Listener.Addr().String(), "x", s.Client().Transport.(*http.Transport).TLSClientConfig)
	if err != nil {
		t.Fatal(err)
	}
	app := <-apps
	defer app.Close()
	if _, err := io.WriteString(c, "hi"); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 2)
	if _, err := io.ReadFull(app, b); err != nil || string(b) != "hi" {
		t.Fatalf("%q %v", b, err)
	}
	if _, err := io.WriteString(app, "ho"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(c, b); err != nil || string(b) != "ho" {
		t.Fatalf("%q %v", b, err)
	}
	c.Close()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("the tunnel is still open")
	}
}
