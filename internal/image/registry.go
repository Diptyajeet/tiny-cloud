package image

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Client reads from OCI distribution registries.
type Client struct {
	HTTP   *http.Client
	Mirror string // optional host asked before Docker Hub

	mu     sync.Mutex
	tokens map[string]string // host/repo -> bearer token
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func isLoopback(host string) bool {
	h, _, err := net.SplitHostPort(host)
	if err != nil {
		h = host
	}
	ip := net.ParseIP(h)
	return h == "localhost" || ip != nil && ip.IsLoopback()
}

// scheme allows plain HTTP only for a registry on this machine.
func scheme(host string) string {
	if isLoopback(host) {
		return "http"
	}
	return "https"
}

type statusError struct {
	code int
	msg  string
}

func (e *statusError) Error() string { return e.msg }

func retryable(err error) bool {
	var se *statusError
	if errors.As(err, &se) {
		return se.code == http.StatusTooManyRequests || se.code >= 500
	}
	// Everything else that can pass by itself comes from the network. A bad
	// digest, a hostile archive or a missing architecture stays that way.
	var ne net.Error
	return !errors.Is(err, context.Canceled) &&
		(errors.As(err, &ne) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET))
}

// retry repeats an operation that failed for reasons likely to pass.
func retry(ctx context.Context, op func() error) error {
	var err error
	for i := range 4 {
		if err = op(); err == nil || !retryable(err) || ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Second << i):
		}
	}
	return err
}

func (c *Client) get(ctx context.Context, r Ref, kind, id string) (*http.Response, error) {
	u := fmt.Sprintf("%s://%s/v2/%s/%s/%s", scheme(r.Host), r.Host, r.Repo, kind, id)
	key := r.Host + "/" + r.Repo
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		if kind == "manifests" {
			req.Header.Set("Accept", strings.Join([]string{mtOCIIndex, mtDockerIndex, mtOCIManifest, mtDockerManifest}, ", "))
		}
		c.mu.Lock()
		if t := c.tokens[key]; t != "" {
			req.Header.Set("Authorization", "Bearer "+t)
		}
		c.mu.Unlock()
		resp, err := c.http().Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusOK {
			return resp, nil
		}
		challenge := resp.Header.Get("WWW-Authenticate")
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			if err := c.authenticate(ctx, r, key, challenge); err != nil {
				return nil, err
			}
			continue
		}
		return nil, &statusError{resp.StatusCode, fmt.Sprintf("registry answered %s for %s", resp.Status, r)}
	}
}

// authenticate follows the token flow: the 401 names a token server.
func (c *Client) authenticate(ctx context.Context, r Ref, key, challenge string) error {
	kind, params, _ := strings.Cut(challenge, " ")
	if !strings.EqualFold(kind, "bearer") {
		return fmt.Errorf("registry %s wants %q authentication; only public images are supported", r.Host, kind)
	}
	p := parseChallenge(params)
	u, err := url.Parse(p["realm"])
	if err != nil || u.Host == "" || u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Host)) {
		return fmt.Errorf("registry %s sent an unusable token server", r.Host)
	}
	q := u.Query()
	if p["service"] != "" {
		q.Set("service", p["service"])
	}
	q.Set("scope", "repository:"+r.Repo+":pull")
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &statusError{resp.StatusCode, fmt.Sprintf("token server answered %s for %s", resp.Status, r)}
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t); err != nil {
		return fmt.Errorf("token server: %w", err)
	}
	if t.Token == "" {
		t.Token = t.AccessToken
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tokens == nil {
		c.tokens = map[string]string{}
	}
	c.tokens[key] = t.Token
	return nil
}

// parseChallenge splits `a="x",b="y,z"`.
func parseChallenge(s string) map[string]string {
	out := map[string]string{}
	for s != "" {
		k, rest, ok := strings.Cut(strings.TrimLeft(s, ", "), "=")
		if !ok {
			break
		}
		var v string
		if strings.HasPrefix(rest, `"`) {
			v, s, _ = strings.Cut(rest[1:], `"`)
		} else {
			v, s, _ = strings.Cut(rest, ",")
		}
		out[strings.ToLower(k)] = v
	}
	return out
}

// manifest fetches a manifest and verifies it against its digest.
func (c *Client) manifest(ctx context.Context, r Ref) (*Manifest, Digest, error) {
	resp, err := c.get(ctx, r, "manifests", r.version())
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxManifest+1))
	if err != nil {
		return nil, "", err
	}
	d := DigestOf(b)
	want := r.Digest
	if want == "" {
		want = Digest(resp.Header.Get("Docker-Content-Digest"))
	}
	if want != "" && want != d {
		return nil, "", fmt.Errorf("%w: manifest of %s is %s, expected %s", errDigest, r, d, want)
	}
	m, err := ParseManifest(b)
	return m, d, err
}

// Resolve finds the image for one architecture. The returned digest is that of
// the top-level manifest, so pinning it stays valid on every architecture.
func (c *Client) Resolve(ctx context.Context, r Ref, arch string) (src Ref, d Digest, m *Manifest, cfg *Config, err error) {
	hosts := []string{r.Host}
	if c.Mirror != "" && r.Host == dockerHub {
		hosts = []string{c.Mirror, r.Host}
	}
	for _, h := range hosts {
		src = r
		src.Host = h
		err = retry(ctx, func() error {
			d, m, cfg, err = c.resolve(ctx, src, arch)
			return err
		})
		if err == nil {
			return
		}
	}
	return
}

func (c *Client) resolve(ctx context.Context, r Ref, arch string) (Digest, *Manifest, *Config, error) {
	m, top, err := c.manifest(ctx, r)
	if err != nil {
		return "", nil, nil, err
	}
	if m.IsIndex() {
		child, err := m.Select(arch)
		if err != nil {
			return "", nil, nil, fmt.Errorf("%s: %w", r, err)
		}
		if m, _, err = c.manifest(ctx, r.Pin(child.Digest)); err != nil {
			return "", nil, nil, err
		}
		if m.IsIndex() {
			return "", nil, nil, errors.New("nested image indexes are not supported")
		}
	}
	rc, err := c.Blob(ctx, r, m.Config)
	if err != nil {
		return "", nil, nil, err
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		return "", nil, nil, err
	}
	cfg, err := ParseConfig(b, len(m.Layers))
	if err != nil {
		return "", nil, nil, err
	}
	if cfg.OS != "linux" || cfg.Architecture != arch {
		return "", nil, nil, fmt.Errorf("%s is for %s/%s, this machine is linux/%s", r, cfg.OS, cfg.Architecture, arch)
	}
	return top, m, cfg, nil
}

// Blob streams a blob. Reading to EOF succeeds only if size and digest match.
func (c *Client) Blob(ctx context.Context, r Ref, d Descriptor) (io.ReadCloser, error) {
	resp, err := c.get(ctx, r, "blobs", string(d.Digest))
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{NewVerifier(resp.Body, d.Digest, d.Size), resp.Body}, nil
}

var errDigest = errors.New("digest mismatch")

type verifier struct {
	r    io.Reader
	h    hash.Hash
	want Digest
	left int64 // -1 when the size is unknown
	err  error
}

// NewVerifier wraps r so that EOF turns into an error when the content is not
// what want describes. size may be -1.
func NewVerifier(r io.Reader, want Digest, size int64) io.Reader {
	return &verifier{r: r, h: sha256.New(), want: want, left: size}
}

func (v *verifier) Read(p []byte) (int, error) {
	if v.err != nil {
		return 0, v.err
	}
	n, err := v.r.Read(p)
	v.h.Write(p[:n])
	if v.left >= 0 {
		if v.left -= int64(n); v.left < 0 {
			v.err = fmt.Errorf("%w: more data than announced", errDigest)
			return 0, v.err
		}
	}
	if err == io.EOF {
		if got := Digest("sha256:" + hex.EncodeToString(v.h.Sum(nil))); got != v.want {
			err = fmt.Errorf("%w: got %s, expected %s", errDigest, got, v.want)
		}
	}
	v.err = err
	return n, err
}

var gzipMagic = []byte{0x1f, 0x8b}

func isGzip(b []byte) bool { return bytes.HasPrefix(b, gzipMagic) }
