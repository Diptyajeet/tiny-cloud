// Package wire defines the messages exchanged between the components.
package wire

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/build"
)

// JoinRequest exchanges a single-use token for a certificate.
type JoinRequest struct {
	Token string `json:"token"`
	Name  string `json:"name"`
	CSR   []byte `json:"csr"`
}

// CertReply carries a signed certificate in PEM form.
type CertReply struct {
	Cert string `json:"cert"`
}

// SyncReply tells an agent everything its machine should run.
type SyncReply struct {
	Version uint64       `json:"version"`
	Want    []Assignment `json:"want"`
}

// Assignment describes one container completely. Secrets travel only here, on
// a mutual-TLS connection, and only for the machine that runs the app.
type Assignment struct {
	ID       string       `json:"id"`
	App      string       `json:"app"`
	Release  int          `json:"release,omitempty"`
	Build    bool         `json:"build,omitempty"`
	Image    string       `json:"image,omitempty"`
	Artifact string       `json:"artifact,omitempty"`
	Config   build.Config `json:"config"`
	Plan     build.Plan   `json:"plan"`
	Secrets  []string     `json:"secrets,omitempty"`
	Memory   int64        `json:"memory"`
	CPU      float64      `json:"cpu"`
	Timeout  int          `json:"timeout,omitempty"` // seconds, for builds
}

// RouteTable is what the proxy needs to serve traffic on its own.
type RouteTable struct {
	Gen    uint64             `json:"gen"`
	Domain string             `json:"domain"`
	Apps   map[string][]Route `json:"apps"`
}

// Route is one container. Without Tunnel the proxy connects to Addr itself;
// otherwise it goes through the agent at Tunnel, which proves to be Node.
type Route struct {
	ID     string `json:"id"`
	Addr   string `json:"addr"`
	Node   string `json:"node"`
	Tunnel string `json:"tunnel,omitempty"`
}

// Error is the body of every failed API call.
type Error struct {
	Error string `json:"error"`
}

// WriteJSON sends a value.
func WriteJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// ReadJSON decodes a request body of at most 1 MB.
func ReadJSON(w http.ResponseWriter, r *http.Request, v any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

// CheckResponse turns an error response into an error and closes its body.
func CheckResponse(r *http.Response) error {
	if r.StatusCode < 300 { // nothing here ever redirects
		return nil
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	var e Error
	if json.Unmarshal(b, &e) == nil && e.Error != "" {
		return &StatusError{r.StatusCode, e.Error}
	}
	return &StatusError{r.StatusCode, fmt.Sprintf("server answered %s: %.200s", r.Status, strings.TrimSpace(string(b)))}
}

// StatusError is an error reported by the other side.
type StatusError struct {
	Code int
	Msg  string
}

func (e *StatusError) Error() string { return e.Msg }

// Call sends in as JSON and decodes the answer into out. Both may be nil.
func Call(ctx context.Context, c *http.Client, method, url string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	if err := CheckResponse(resp); err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (c bufConn) Read(p []byte) (int, error) { return c.r.Read(p) }

const tunnelProtocol = "tcloud-tunnel"

// DialTunnel opens a byte stream to a container through its machine's agent.
func DialTunnel(ctx context.Context, addr, instance string, cfg *tls.Config) (net.Conn, error) {
	d := tls.Dialer{Config: cfg, NetDialer: &net.Dialer{Timeout: 5 * time.Second}}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	req, err := http.NewRequest(http.MethodGet, "https://agent/v1/tunnel/"+instance, nil)
	if err != nil {
		c.Close()
		return nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", tunnelProtocol)
	if err := req.Write(c); err != nil {
		c.Close()
		return nil, err
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		c.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		defer c.Close()
		return nil, errors.Join(errors.New("tunnel refused"), CheckResponse(resp))
	}
	_ = c.SetDeadline(time.Time{})
	return bufConn{c, br}, nil
}

// ServeTunnel connects the caller to backend until either side closes.
func ServeTunnel(w http.ResponseWriter, r *http.Request, backend net.Conn) {
	defer backend.Close()
	if r.Header.Get("Upgrade") != tunnelProtocol {
		WriteJSON(w, http.StatusBadRequest, Error{"upgrade required"})
		return
	}
	w.Header().Set("Connection", "Upgrade")
	w.Header().Set("Upgrade", tunnelProtocol)
	w.WriteHeader(http.StatusSwitchingProtocols)
	c, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer c.Close()
	_ = c.SetDeadline(time.Time{})
	done := make(chan struct{}, 2)
	// The proxy never closes only one direction, so its EOF means that the
	// visitor is gone, and the app's side has to go as well.
	go func() { _, _ = io.Copy(backend, buf); backend.Close(); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, backend); halfClose(c); done <- struct{}{} }()
	<-done
	<-done
}

func halfClose(c net.Conn) {
	if h, ok := c.(interface{ CloseWrite() error }); ok {
		_ = h.CloseWrite()
		return
	}
	_ = c.Close()
}
