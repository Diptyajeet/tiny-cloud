// Package pki is the platform's private certificate authority. It gives every
// component an identity for mutual TLS.
package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"slices"
	"time"
)

// Roles are stored in the certificate's organizational unit.
const (
	RoleServer = "server"
	RoleAgent  = "agent"
	RoleProxy  = "proxy"
)

// ServerName is the name the control plane proves, whatever its address is.
const ServerName = "server.tcloud.internal"

// NodeName is the name an agent proves.
func NodeName(node string) string { return node + ".node.tcloud.internal" }

const leafLife = 365 * 24 * time.Hour

// Authority signs certificates.
type Authority struct {
	Cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	return n
}

// NewKey creates a private key.
func NewKey() (*ecdsa.PrivateKey, error) { return ecdsa.GenerateKey(elliptic.P256(), rand.Reader) }

// NewAuthority creates a self-signed authority. With domains it can only vouch
// for names below them, which limits the damage if a user trusts it in a
// browser and its key is stolen.
func NewAuthority(name string, domains ...string) (*Authority, error) {
	key, err := NewKey()
	if err != nil {
		return nil, err
	}
	t := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0),
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, BasicConstraintsValid: true, IsCA: true, MaxPathLenZero: true,
		PermittedDNSDomainsCritical: len(domains) > 0, PermittedDNSDomains: domains}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	c, err := x509.ParseCertificate(der)
	return &Authority{c, key}, err
}

// LoadAuthority restores an authority from PEM data.
func LoadAuthority(certPEM, keyPEM []byte) (*Authority, error) {
	c, err := ParseCert(certPEM)
	if err != nil {
		return nil, err
	}
	k, err := ParseKey(keyPEM)
	return &Authority{c, k}, err
}

// CertPEM returns the public certificate.
func (a *Authority) CertPEM() []byte { return certPEM(a.Cert.Raw) }

// KeyPEM returns the private key.
func (a *Authority) KeyPEM() ([]byte, error) { return KeyPEM(a.key) }

// CertPEM encodes a certificate.
func CertPEM(c *x509.Certificate) []byte { return certPEM(c.Raw) }

func certPEM(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// KeyPEM encodes a private key.
func KeyPEM(k *ecdsa.PrivateKey) ([]byte, error) {
	b, err := x509.MarshalPKCS8PrivateKey(k)
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b}), err
}

// ParseKey decodes a private key.
func ParseKey(b []byte) (*ecdsa.PrivateKey, error) {
	p, _ := pem.Decode(b)
	if p == nil {
		return nil, errors.New("no PEM private key")
	}
	k, err := x509.ParsePKCS8PrivateKey(p.Bytes)
	if err != nil {
		return nil, err
	}
	if e, ok := k.(*ecdsa.PrivateKey); ok {
		return e, nil
	}
	return nil, errors.New("unexpected key type")
}

// ParseCert decodes one certificate.
func ParseCert(b []byte) (*x509.Certificate, error) {
	p, _ := pem.Decode(b)
	if p == nil {
		return nil, errors.New("no PEM certificate")
	}
	return x509.ParseCertificate(p.Bytes)
}

// Request is what a certificate should say. It is always decided by the
// signer; nothing but the public key is taken from a signing request.
type Request struct {
	Name string
	Role string
	DNS  []string
	IPs  []net.IP
}

// Sign issues a certificate for a public key.
func (a *Authority) Sign(pub any, r Request) ([]byte, error) {
	t := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: r.Name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(leafLife), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}, DNSNames: r.DNS, IPAddresses: r.IPs}
	if r.Role != "" {
		t.Subject.OrganizationalUnit = []string{r.Role}
	}
	der, err := x509.CreateCertificate(rand.Reader, t, a.Cert, pub, a.key)
	return certPEM(der), err
}

// Issue creates a key and its certificate.
func (a *Authority) Issue(r Request) (cert, key []byte, err error) {
	k, err := NewKey()
	if err != nil {
		return nil, nil, err
	}
	if cert, err = a.Sign(&k.PublicKey, r); err != nil {
		return nil, nil, err
	}
	key, err = KeyPEM(k)
	return cert, key, err
}

// NewCSR asks for a signature on a key.
func NewCSR(k *ecdsa.PrivateKey) ([]byte, error) {
	return x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, k)
}

// CheckCSR verifies that the requester holds the private key.
func CheckCSR(der []byte) (pub any, err error) {
	r, err := x509.ParseCertificateRequest(der)
	if err != nil {
		return nil, err
	}
	if err := r.CheckSignature(); err != nil {
		return nil, err
	}
	if _, ok := r.PublicKey.(*ecdsa.PublicKey); !ok {
		return nil, errors.New("unexpected key type")
	}
	return r.PublicKey, nil
}

// Fingerprint identifies a certificate.
func Fingerprint(c *x509.Certificate) string {
	h := sha256.Sum256(c.Raw)
	return hex.EncodeToString(h[:])
}

// KeyID identifies a public key.
func KeyID(pub any) string {
	b, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return ""
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func base(ca *x509.Certificate) *tls.Config {
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool, ClientCAs: pool}
}

// ClientConfig connects to the component that can prove serverName.
func ClientConfig(ca *x509.Certificate, cert func() *tls.Certificate, serverName string) *tls.Config {
	c := base(ca)
	c.ServerName = serverName
	c.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return cert(), nil }
	return c
}

// ServerConfig asks clients for a certificate. Callers check it with Peer.
func ServerConfig(ca *x509.Certificate, cert func() *tls.Certificate) *tls.Config {
	c := base(ca)
	c.ClientAuth = tls.VerifyClientCertIfGiven
	c.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return cert(), nil }
	return c
}

// Peer returns the verified name and certificate of a client with one of the
// given roles.
func Peer(s *tls.ConnectionState, roles ...string) (*x509.Certificate, error) {
	if s == nil || len(s.VerifiedChains) == 0 {
		return nil, errors.New("a client certificate is required")
	}
	c := s.VerifiedChains[0][0]
	if len(c.Subject.OrganizationalUnit) != 1 || !slices.Contains(roles, c.Subject.OrganizationalUnit[0]) {
		return nil, fmt.Errorf("certificate of %q has the wrong role", c.Subject.CommonName)
	}
	return c, nil
}
