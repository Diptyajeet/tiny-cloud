package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/atomicfile"
	"github.com/Diptyajeet/tiny-cloud/internal/image"
	"github.com/Diptyajeet/tiny-cloud/internal/pki"
	"github.com/Diptyajeet/tiny-cloud/internal/reconcile"
	"github.com/Diptyajeet/tiny-cloud/internal/store"
	"github.com/Diptyajeet/tiny-cloud/internal/wire"
)

const (
	maxUpload   = 2 << 30
	maxBuildLog = 32 << 20
)

func fail(w http.ResponseWriter, err error) {
	code := http.StatusBadRequest
	switch {
	case errors.Is(err, reconcile.ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, reconcile.ErrConflict):
		code = http.StatusConflict
	case errors.Is(err, errForbidden):
		code = http.StatusForbidden
	case errors.Is(err, errInternal):
		code = http.StatusInternalServerError
	}
	wire.WriteJSON(w, code, wire.Error{Error: err.Error()})
}

var (
	errForbidden = errors.New("not allowed")
	errInternal  = errors.New("internal error")
)

// agentHandler serves machines. Except for joining, a request needs the
// certificate of a machine that is still part of the cluster.
func (s *Server) agentHandler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("POST /v1/join", s.join)
	auth := func(h func(w http.ResponseWriter, r *http.Request, node string)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			c, err := pki.Peer(r.TLS, pki.RoleAgent)
			if err != nil {
				fail(w, fmt.Errorf("%w: %w", errForbidden, err))
				return
			}
			ok := false
			s.view(func(ctl *reconcile.Controller) {
				n := ctl.St.Nodes[c.Subject.CommonName]
				ok = n != nil && n.Key == pki.KeyID(c.PublicKey)
			})
			if !ok {
				fail(w, fmt.Errorf("%w: this machine was removed from the cluster", errForbidden))
				return
			}
			h(w, r, c.Subject.CommonName)
		}
	}
	m.HandleFunc("POST /v1/sync", auth(s.sync))
	m.HandleFunc("POST /v1/renew", auth(s.renew))
	m.HandleFunc("GET /v1/source/{id}", auth(s.source))
	m.HandleFunc("POST /v1/buildlog/{id}", auth(s.buildLog))
	m.HandleFunc("PUT /v1/artifact/{digest}", auth(s.putArtifact))
	m.HandleFunc("GET /v1/artifact/{digest}", auth(s.getArtifact))
	return m
}

func (s *Server) join(w http.ResponseWriter, r *http.Request) {
	var q wire.JoinRequest
	if err := wire.ReadJSON(w, r, &q); err != nil {
		fail(w, err)
		return
	}
	pub, err := pki.CheckCSR(q.CSR)
	if err != nil {
		fail(w, err)
		return
	}
	bad := fmt.Errorf("%w: the join token is wrong, expired or already used", errForbidden)
	parts := strings.Split(q.Token, ".")
	if len(parts) != 3 {
		fail(w, bad)
		return
	}
	b, err := s.db.Get(store.Tokens, "join/"+parts[0])
	var t joinToken
	if err != nil || b == nil || json.Unmarshal(b, &t) != nil ||
		subtle.ConstantTimeCompare([]byte(t.Hash), []byte(hash(parts[1]))) != 1 || time.Now().After(t.Expires) {
		fail(w, bad)
		return
	}
	// Deleting succeeds for exactly one request, which makes it single use.
	if ok, err := s.db.Delete(store.Tokens, "join/"+parts[0]); err != nil || !ok {
		fail(w, bad)
		return
	}
	if err := s.update(func(c *reconcile.Controller, now time.Time) error { return c.Join(q.Name, pki.KeyID(pub), now) }); err != nil {
		fail(w, err)
		return
	}
	s.Log.Info("machine joined", "node", q.Name)
	s.sign(w, pub, q.Name)
}

func (s *Server) sign(w http.ResponseWriter, pub any, node string) {
	cert, err := s.ca.Sign(pub, pki.Request{Name: node, Role: pki.RoleAgent, DNS: []string{pki.NodeName(node)}})
	if err != nil {
		fail(w, errors.Join(errInternal, err))
		return
	}
	wire.WriteJSON(w, http.StatusOK, wire.CertReply{Cert: string(cert)})
}

func (s *Server) renew(w http.ResponseWriter, r *http.Request, node string) {
	var q wire.JoinRequest
	if err := wire.ReadJSON(w, r, &q); err != nil {
		fail(w, err)
		return
	}
	pub, err := pki.CheckCSR(q.CSR)
	if err != nil || pki.KeyID(pub) != pki.KeyID(r.TLS.PeerCertificates[0].PublicKey) {
		fail(w, fmt.Errorf("%w: a renewal has to use the same key", errForbidden))
		return
	}
	s.sign(w, pub, node)
}

func (s *Server) sync(w http.ResponseWriter, r *http.Request, node string) {
	var rep reconcile.Report
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&rep); err != nil {
		fail(w, err)
		return
	}
	rep.Node = node // the certificate decides, not the message
	var out wire.SyncReply
	err := s.update(func(c *reconcile.Controller, now time.Time) error {
		reply, err := c.Sync(rep, now)
		if err != nil {
			return err
		}
		out.Version = reply.Version
		for _, id := range reply.Want {
			a, err := s.assignment(c, c.St.Instances[id])
			if err != nil {
				return err
			}
			out.Want = append(out.Want, a)
		}
		return nil
	})
	if err != nil {
		s.Log.Error("sync failed", "node", node, "error", err)
		fail(w, errors.Join(errInternal, err))
		return
	}
	wire.WriteJSON(w, http.StatusOK, out)
}

func (s *Server) assignment(c *reconcile.Controller, i *store.Instance) (wire.Assignment, error) {
	a := wire.Assignment{ID: i.ID, App: i.App, Memory: i.Memory, CPU: i.CPU}
	if i.IsBuild() {
		d := c.St.Deploys[i.Deploy]
		a.Build, a.Config, a.Plan = true, d.Config, d.Plan
		a.Timeout = int(s.Settings.BuildTimeout.Seconds() * 0.9)
		return a, nil
	}
	r := c.St.Releases[store.ReleaseKey(i.App, i.Release)]
	a.Release, a.Image, a.Artifact, a.Config, a.Plan = r.Number, r.Image, r.Artifact, r.Config, r.Plan
	var err error
	a.Secrets, err = s.secretEnv(i.App)
	return a, err
}

// owned returns the instance only if it is assigned to the calling machine.
func (s *Server) owned(id, node string) (inst store.Instance, d store.Deploy, err error) {
	s.view(func(c *reconcile.Controller) {
		i := c.St.Instances[id]
		if i == nil || i.Node != node || !i.IsBuild() || c.St.Deploys[i.Deploy] == nil {
			err = fmt.Errorf("%w: build %q is not assigned to this machine", errForbidden, id)
			return
		}
		inst, d = *i, *c.St.Deploys[i.Deploy]
	})
	return
}

func (s *Server) source(w http.ResponseWriter, r *http.Request, node string) {
	i, d, err := s.owned(r.PathValue("id"), node)
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/x-tar")
	cmd := s.git(r.Context(), i.App, "archive", "--format=tar", d.Commit)
	cmd.Stdout = w
	if err := cmd.Run(); err != nil {
		s.Log.Error("git archive", "app", i.App, "error", err)
		panic(http.ErrAbortHandler) // the agent must not take half a tree for all of it
	}
}

func (s *Server) buildLog(w http.ResponseWriter, r *http.Request, node string) {
	i, d, err := s.owned(r.PathValue("id"), node)
	if err != nil {
		fail(w, err)
		return
	}
	offset, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if err != nil || offset < 0 {
		fail(w, errors.New("invalid offset"))
		return
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	if err != nil {
		fail(w, err)
		return
	}
	s.logMu.Lock()
	defer s.logMu.Unlock()
	f, err := s.openBuildLog(d.ID, i.ID)
	if err != nil {
		fail(w, errors.Join(errInternal, err))
		return
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		fail(w, errors.Join(errInternal, err))
		return
	}
	// A repeated message starts before the end: skip what is already there.
	if skip := size - offset; skip < 0 {
		fail(w, errors.New("gap in build log"))
		return
	} else if skip < int64(len(b)) && size < maxBuildLog {
		if _, err := f.Write(b[skip:]); err != nil {
			fail(w, errors.Join(errInternal, err))
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// openBuildLog returns the log of one build attempt. The number in front keeps
// attempts in order.
func (s *Server) openBuildLog(deploy, instance string) (*os.File, error) {
	dir := filepath.Join(s.Dir, logDir, deploy)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	names, err := s.buildLogs(deploy)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(names, func(n string) bool { return strings.HasSuffix(n, "+"+instance) })
	name := fmt.Sprintf("%03d+%s", len(names), instance)
	if i >= 0 {
		name = names[i]
	}
	return os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
}

func (s *Server) buildLogs(deploy string) ([]string, error) {
	ents, err := os.ReadDir(filepath.Join(s.Dir, logDir, deploy)) // sorted
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out, nil
}

func (s *Server) artifactPath(d string) (string, error) {
	if err := image.Digest(d).Validate(); err != nil {
		return "", err
	}
	return filepath.Join(s.Dir, artifactDir, image.Digest(d).Hex()), nil
}

func (s *Server) putArtifact(w http.ResponseWriter, r *http.Request, node string) {
	d := r.PathValue("digest")
	p, err := s.artifactPath(d)
	if err != nil {
		fail(w, err)
		return
	}
	building := false
	s.view(func(c *reconcile.Controller) {
		for _, i := range c.St.Instances {
			building = building || i.Node == node && i.IsBuild() && i.Active()
		}
	})
	if !building {
		fail(w, fmt.Errorf("%w: no build is assigned to this machine", errForbidden))
		return
	}
	f, err := os.CreateTemp(filepath.Dir(p), "upload-")
	if err != nil {
		fail(w, errors.Join(errInternal, err))
		return
	}
	defer os.Remove(f.Name())
	_, err = io.Copy(f, image.NewVerifier(http.MaxBytesReader(w, r.Body, maxUpload), image.Digest(d), -1))
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		fail(w, err)
		return
	}
	if err := atomicfile.Rename(f.Name(), p); err != nil {
		fail(w, errors.Join(errInternal, err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) getArtifact(w http.ResponseWriter, r *http.Request, node string) {
	d := r.PathValue("digest")
	p, err := s.artifactPath(d)
	if err != nil {
		fail(w, err)
		return
	}
	needed := false
	s.view(func(c *reconcile.Controller) {
		for _, i := range c.St.Instances {
			if i.Node == node && !i.IsBuild() {
				rel := c.St.Releases[store.ReleaseKey(i.App, i.Release)]
				needed = needed || rel != nil && rel.Artifact == d
			}
		}
	})
	if !needed {
		fail(w, fmt.Errorf("%w: this machine does not run that release", errForbidden))
		return
	}
	f, err := os.Open(p)
	if err != nil {
		fail(w, fmt.Errorf("artifact: %w", reconcile.ErrNotFound))
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = io.Copy(w, f)
}
