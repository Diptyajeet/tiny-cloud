package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/pki"
	"github.com/Diptyajeet/tiny-cloud/internal/testutil"
	"github.com/Diptyajeet/tiny-cloud/internal/wire"
)

// TestACME gets a real certificate from Pebble, Let's Encrypt's test server,
// on this machine. scripts/acme-test.sh installs Pebble and runs this.
func TestACME(t *testing.T) {
	bin := os.Getenv("TCLOUD_PEBBLE")
	if bin == "" {
		t.Skip("run scripts/acme-test.sh")
	}
	free := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().String()
	}
	port := func(a string) int { _, p, _ := net.SplitHostPort(a); n := 0; fmt.Sscan(p, &n); return n }
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		must(os.WriteFile(p, b, 0o600))
		return p
	}
	httpAddr, httpsAddr, acmeAddr, mgmt, dns := free(), free(), free(), free(), free()

	// Pebble's own HTTPS certificate comes from an authority made here.
	ca, err := pki.NewAuthority("acme test")
	must(err)
	cert, key, err := ca.Issue(pki.Request{Name: "pebble", IPs: []net.IP{net.IPv4(127, 0, 0, 1)}})
	must(err)
	conf, err := json.Marshal(map[string]any{"pebble": map[string]any{
		"listenAddress": acmeAddr, "managementListenAddress": mgmt, "httpPort": port(httpAddr), "tlsPort": port(httpsAddr),
		"certificate": write("pebble.crt", cert), "privateKey": write("pebble.key", key)}})
	must(err)
	run := func(name string, args ...string) {
		cmd := exec.Command(filepath.Join(bin, name), args...)
		cmd.Env = append(os.Environ(), "PEBBLE_VA_NOSLEEP=1")
		var out strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &out
		must(cmd.Start())
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			if t.Failed() {
				t.Logf("%s:\n%s", name, out.String())
			}
		})
	}
	// This DNS server answers every name with 127.0.0.1.
	run("pebble-challtestsrv", "-defaultIPv4", "127.0.0.1", "-defaultIPv6", "", "-dnsserver", dns,
		"-http01", "", "-https01", "", "-tlsalpn01", "", "-doh", "", "-management", free())
	run("pebble", "-config", write("pebble.json", conf), "-dnsserver", dns)
	insecure := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}, Timeout: 5 * time.Second}
	fetch := func(url string) []byte {
		resp, err := insecure.Get(url)
		if err != nil {
			return nil
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return b
	}
	testutil.Eventually(t, 10*time.Second, "pebble", func() bool { return len(fetch("https://"+mgmt+"/roots/0")) > 0 })
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(fetch("https://" + mgmt + "/roots/0")) {
		t.Fatal("no root certificate from pebble")
	}

	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "hello") }))
	defer app.Close()
	pdir := filepath.Join(dir, "proxy")
	table, err := json.Marshal(wire.RouteTable{Gen: 1, Domain: "apps.example.test",
		Apps: map[string][]wire.Route{"web": {{ID: "web-1", Addr: app.Listener.Addr().String()}}}})
	must(err)
	must(os.MkdirAll(pdir, 0o700))
	must(os.WriteFile(filepath.Join(pdir, routeFile), table, 0o600))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{Dir: pdir, HTTP: httpAddr, HTTPS: httpsAddr, ACMEURL: "https://" + acmeAddr + "/dir",
			ACMERoot: write("root.crt", ca.CertPEM()), Redirect: true, Log: slog.New(slog.NewTextHandler(t.Output(), nil))})
	}()
	defer func() { cancel(); must(<-done) }()

	visitor := func(host string) (*http.Response, error) {
		c := &http.Client{Timeout: 40 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots},
				DialContext: func(ctx context.Context, _, a string) (net.Conn, error) {
					to := httpsAddr
					if strings.HasSuffix(a, ":80") {
						to = httpAddr
					}
					return (&net.Dialer{}).DialContext(ctx, "tcp", to)
				}}}
		return c.Get(host)
	}
	var resp *http.Response
	testutil.Eventually(t, 10*time.Second, "redirect to https", func() bool {
		r, err := visitor("http://web.apps.example.test/x")
		if err == nil {
			r.Body.Close()
			resp = r
		}
		return err == nil
	})
	if l := resp.Header.Get("Location"); resp.StatusCode != 308 || !strings.HasPrefix(l, "https://web.apps.example.test") {
		t.Errorf("redirect: %d %q", resp.StatusCode, l)
	}
	// The certificate is verified against Pebble's root here.
	// Pebble rejects some requests on purpose and the client pauses before it
	// tries again, so an unlucky first visit times out and has to be repeated.
	testutil.Eventually(t, time.Minute, "a certificate", func() bool {
		resp, err = visitor("https://web.apps.example.test/")
		return err == nil
	})
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	leaf := resp.TLS.PeerCertificates[0]
	if string(b) != "hello" || leaf.VerifyHostname("web.apps.example.test") != nil {
		t.Errorf("answer %q, certificate for %v", b, leaf.DNSNames)
	}
	t.Logf("certificate for %v issued by %q", leaf.DNSNames, leaf.Issuer.CommonName)
	if _, err := visitor("https://unknown.apps.example.test/"); err == nil {
		t.Error("a certificate was issued for a name without an app")
	}
}
