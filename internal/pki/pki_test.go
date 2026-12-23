package pki

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"testing"
)

func pair(t *testing.T, a *Authority, r Request) *tls.Certificate {
	t.Helper()
	c, k, err := a.Issue(r)
	if err != nil {
		t.Fatal(err)
	}
	p, err := tls.X509KeyPair(c, k)
	if err != nil {
		t.Fatal(err)
	}
	return &p
}

func handshake(server, client *tls.Config, roles ...string) (string, error) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	s := tls.Server(a, server)
	errs := make(chan error, 1)
	go func() {
		c := tls.Client(b, client)
		err := c.Handshake()
		if err == nil {
			_, _ = c.Read(make([]byte, 1))
		} else {
			b.Close()
		}
		errs <- err
	}()
	if err := s.Handshake(); err != nil {
		return "", err
	}
	st := s.ConnectionState()
	c, err := Peer(&st, roles...)
	if err != nil {
		return "", err
	}
	return c.Subject.CommonName, nil
}

func TestMutualTLS(t *testing.T) {
	a, _ := NewAuthority("a")
	evil, _ := NewAuthority("a")
	srv := pair(t, a, Request{Name: "s", Role: RoleServer, DNS: []string{ServerName}})
	agent := pair(t, a, Request{Name: "node1", Role: RoleAgent, DNS: []string{NodeName("node1")}})
	forged := pair(t, evil, Request{Name: "node1", Role: RoleAgent})
	get := func(c *tls.Certificate) func() *tls.Certificate { return func() *tls.Certificate { return c } }
	sc := ServerConfig(a.Cert, get(srv))
	if n, err := handshake(sc, ClientConfig(a.Cert, get(agent), ServerName), RoleAgent); err != nil || n != "node1" {
		t.Errorf("%q %v", n, err)
	}
	if _, err := handshake(sc, ClientConfig(a.Cert, get(agent), ServerName), RoleProxy); err == nil {
		t.Error("wrong role accepted")
	}
	if _, err := handshake(sc, ClientConfig(a.Cert, get(&tls.Certificate{}), ServerName), RoleAgent); err == nil {
		t.Error("missing certificate accepted")
	}
	if _, err := handshake(sc, ClientConfig(a.Cert, get(forged), ServerName), RoleAgent); err == nil {
		t.Error("certificate of another authority accepted")
	}
	if _, err := handshake(ServerConfig(a.Cert, get(agent)), ClientConfig(a.Cert, get(srv), ServerName), RoleServer); err == nil {
		t.Error("an agent could pose as the server")
	}
}

func TestNameConstraint(t *testing.T) {
	a, err := NewAuthority("dev", "localhost")
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(a.Cert)
	for host, ok := range map[string]bool{"app.localhost": true, "bank.example": false} {
		c := pair(t, a, Request{Name: host, DNS: []string{host}})
		if _, err := c.Leaf.Verify(x509.VerifyOptions{DNSName: host, Roots: roots}); (err == nil) != ok {
			t.Errorf("%s: %v", host, err)
		}
	}
}

func TestCSR(t *testing.T) {
	k, _ := NewKey()
	csr, _ := NewCSR(k)
	pub, err := CheckCSR(csr)
	if err != nil || KeyID(pub) != KeyID(&k.PublicKey) {
		t.Error(err)
	}
	csr[len(csr)-1] ^= 1
	if _, err := CheckCSR(csr); err == nil {
		t.Error("tampered request accepted")
	}
}
