package api

import (
	"archive/tar"
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/build"
	"github.com/Diptyajeet/tiny-cloud/internal/pki"
	"github.com/Diptyajeet/tiny-cloud/internal/reconcile"
	"github.com/Diptyajeet/tiny-cloud/internal/secrets"
	"github.com/Diptyajeet/tiny-cloud/internal/store"
	"github.com/Diptyajeet/tiny-cloud/internal/wire"
)

func unixClient(sock string) *http.Client {
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
}

// userHandler serves the CLI and git. Every request needs a token.
func (s *Server) userHandler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /v1/apps", s.listApps)
	m.HandleFunc("GET /v1/apps/{app}", s.getApp)
	m.HandleFunc("DELETE /v1/apps/{app}", s.deleteApp)
	m.HandleFunc("GET /v1/apps/{app}/releases", s.listReleases)
	m.HandleFunc("GET /v1/apps/{app}/logs", s.appLogs)
	m.HandleFunc("POST /v1/apps/{app}/scale", s.scale)
	m.HandleFunc("POST /v1/apps/{app}/rollback", s.rollback)
	m.HandleFunc("GET /v1/apps/{app}/secrets", s.listSecrets)
	m.HandleFunc("PUT /v1/apps/{app}/secrets", s.setSecrets)
	m.HandleFunc("DELETE /v1/apps/{app}/secrets/{name}", s.deleteSecret)
	m.HandleFunc("GET /v1/deploys/{id}", s.getDeploy)
	m.HandleFunc("GET /v1/deploys/{id}/logs", s.deployLogs)
	m.HandleFunc("GET /v1/nodes", s.listNodes)
	m.HandleFunc("POST /v1/nodes/token", s.createToken)
	m.HandleFunc("DELETE /v1/nodes/{node}", s.removeNode)
	m.HandleFunc("GET /v1/backup", s.backup)
	m.Handle("GET /metrics", s.metrics())
	m.HandleFunc("GET /git/{repo}/info/refs", s.receive)
	m.HandleFunc("POST /git/{repo}/git-receive-pack", s.receive)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.authorized(r) {
			w.Header().Set("WWW-Authenticate", `Basic realm="tcloud"`) // git asks its credential helper
			wire.WriteJSON(w, http.StatusUnauthorized, wire.Error{Error: "a valid token is required: run \"tcloud login\""})
			return
		}
		m.ServeHTTP(w, r)
	})
}

func (s *Server) authorized(r *http.Request) bool {
	t, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		_, t, _ = r.BasicAuth()
	}
	if t == "" {
		return false
	}
	// Looking up the hash leaks nothing useful through timing.
	v, err := s.db.Get(store.Tokens, "api/"+hash(t))
	return err == nil && v != nil
}

func (s *Server) url(app string) string { return strings.ReplaceAll(s.PublicURL, "{app}", app) }

func deployView(d *store.Deploy) *Deploy {
	return &Deploy{ID: d.ID, App: d.App, Phase: d.Phase, Reason: d.Reason, Release: d.Release, Error: d.Error, Waiting: d.Waiting, CreatedAt: d.CreatedAt, DoneAt: d.DoneAt}
}

func (s *Server) appView(c *reconcile.Controller, a *store.App) App {
	v := App{Name: a.Name, URL: s.url(a.Name), Release: a.Stable, Rolling: a.Target, Replicas: a.Replicas, Node: a.Node, Problem: a.Problem,
		LastCrash: a.LastCrash, Rate: c.Rate(a.Name), Instances: []Instance{}}
	if r := c.St.Releases[store.ReleaseKey(a.Name, a.Stable)]; r != nil {
		cfg := r.Config
		v.Config = &cfg
	}
	for _, i := range c.St.Instances {
		if i.App != a.Name || i.IsBuild() {
			continue
		}
		o, _ := c.Observed(i.ID)
		v.Instances = append(v.Instances, Instance{ID: i.ID, Release: i.Release, Node: i.Node, Phase: string(i.Phase), Healthy: i.Healthy,
			CPU: o.CPU, Memory: o.Memory, CreatedAt: i.CreatedAt})
		if i.Healthy && i.Phase == store.Ready {
			v.Healthy++
		}
	}
	slices.SortFunc(v.Instances, func(a, b Instance) int { return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID)) })
	var last *store.Deploy
	for _, d := range c.St.Deploys {
		if d.App == a.Name && (last == nil || d.Seq > last.Seq) {
			last = d
		}
	}
	if last != nil {
		v.Deploy = deployView(last)
	}
	return v
}

func (s *Server) listApps(w http.ResponseWriter, _ *http.Request) {
	out := []App{}
	s.view(func(c *reconcile.Controller) {
		for _, n := range slices.Sorted(maps.Keys(c.St.Apps)) {
			if a := c.St.Apps[n]; !a.Deleting {
				out = append(out, s.appView(c, a))
			}
		}
	})
	wire.WriteJSON(w, http.StatusOK, out)
}

func (s *Server) getApp(w http.ResponseWriter, r *http.Request) {
	var v App
	var err error
	s.view(func(c *reconcile.Controller) {
		var a *store.App
		if a, err = c.App(r.PathValue("app")); err == nil {
			v = s.appView(c, a)
		}
	})
	if err != nil {
		fail(w, err)
		return
	}
	wire.WriteJSON(w, http.StatusOK, v)
}

func (s *Server) deleteApp(w http.ResponseWriter, r *http.Request) {
	app := r.PathValue("app")
	if err := s.update(func(c *reconcile.Controller, _ time.Time) error { return c.DeleteApp(app) }); err != nil {
		fail(w, err)
		return
	}
	names, err := s.db.List(store.Secrets, app+"/")
	for k := range names {
		_, e := s.db.Delete(store.Secrets, k)
		err = errors.Join(err, e)
	}
	if err = errors.Join(err, os.RemoveAll(s.repo(app))); err != nil {
		fail(w, errors.Join(errInternal, err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listReleases(w http.ResponseWriter, r *http.Request) {
	out := []Release{}
	var err error
	s.view(func(c *reconcile.Controller) {
		var a *store.App
		if a, err = c.App(r.PathValue("app")); err != nil {
			return
		}
		for _, x := range c.St.Releases {
			if x.App == a.Name {
				out = append(out, Release{x.Number, x.Commit, x.Reason, x.CreatedAt, x.Number == a.Stable})
			}
		}
	})
	if err != nil {
		fail(w, err)
		return
	}
	slices.SortFunc(out, func(a, b Release) int { return cmp.Compare(b.Number, a.Number) })
	wire.WriteJSON(w, http.StatusOK, out)
}

func (s *Server) scale(w http.ResponseWriter, r *http.Request) {
	var q ScaleRequest
	err := wire.ReadJSON(w, r, &q)
	if err == nil {
		err = s.update(func(c *reconcile.Controller, _ time.Time) error { return c.Scale(r.PathValue("app"), q.Replicas) })
	}
	if err != nil {
		fail(w, err)
		return
	}
	s.getApp(w, r)
}

func (s *Server) deployReply(w http.ResponseWriter, f func(c *reconcile.Controller, now time.Time) (*store.Deploy, error)) {
	var v *Deploy
	err := s.update(func(c *reconcile.Controller, now time.Time) error {
		d, err := f(c, now)
		if d != nil {
			v = deployView(d)
		}
		return err
	})
	if err != nil {
		fail(w, err)
		return
	}
	wire.WriteJSON(w, http.StatusOK, v) // null when nothing had to be deployed
}

func (s *Server) rollback(w http.ResponseWriter, r *http.Request) {
	var q RollbackRequest
	if err := wire.ReadJSON(w, r, &q); err != nil {
		fail(w, err)
		return
	}
	s.deployReply(w, func(c *reconcile.Controller, now time.Time) (*store.Deploy, error) {
		return c.Rollback(r.PathValue("app"), q.Release, now)
	})
}

func (s *Server) appExists(app string) (err error) {
	s.view(func(c *reconcile.Controller) { _, err = c.App(app) })
	return err
}

// listSecrets returns names only. No request ever returns a value.
func (s *Server) listSecrets(w http.ResponseWriter, r *http.Request) {
	app := r.PathValue("app")
	err := s.appExists(app)
	var m map[string][]byte
	if err == nil {
		m, err = s.db.List(store.Secrets, app+"/")
	}
	if err != nil {
		fail(w, err)
		return
	}
	names := []string{}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		names = append(names, strings.TrimPrefix(k, app+"/"))
	}
	wire.WriteJSON(w, http.StatusOK, names)
}

func (s *Server) setSecrets(w http.ResponseWriter, r *http.Request) {
	app := r.PathValue("app")
	var q map[string]string
	if err := wire.ReadJSON(w, r, &q); err != nil {
		// The decoder's message could quote the input.
		fail(w, errors.New("expected an object of names and values"))
		return
	}
	if !build.ValidName(app) {
		fail(w, errors.New("invalid app name"))
		return
	}
	for k, v := range q {
		if !secrets.ValidName(k) || k == "PORT" || strings.ContainsRune(v, 0) {
			fail(w, fmt.Errorf("invalid secret name %.60q or value", k))
			return
		}
	}
	// Secrets may be set before the first push.
	err := s.update(func(c *reconcile.Controller, now time.Time) error {
		if _, err := c.App(app); errors.Is(err, reconcile.ErrNotFound) {
			_, err := c.CreateApp(app, now)
			return err
		}
		return nil
	})
	for k, v := range q {
		if err == nil {
			err = s.db.Put(store.Secrets, app+"/"+k, s.box.Seal(app+"/"+k, []byte(v)))
		}
	}
	if err != nil {
		fail(w, err)
		return
	}
	s.deployReply(w, func(c *reconcile.Controller, now time.Time) (*store.Deploy, error) {
		return c.Redeploy(app, "secrets changed", now)
	})
}

func (s *Server) deleteSecret(w http.ResponseWriter, r *http.Request) {
	app, name := r.PathValue("app"), r.PathValue("name")
	if err := s.appExists(app); err != nil {
		fail(w, err)
		return
	}
	ok, err := s.db.Delete(store.Secrets, app+"/"+name)
	if err == nil && !ok {
		err = fmt.Errorf("secret %.60q: %w", name, reconcile.ErrNotFound)
	}
	if err != nil {
		fail(w, err)
		return
	}
	s.deployReply(w, func(c *reconcile.Controller, now time.Time) (*store.Deploy, error) {
		return c.Redeploy(app, "secrets changed", now)
	})
}

func (s *Server) getDeploy(w http.ResponseWriter, r *http.Request) {
	var v *Deploy
	s.view(func(c *reconcile.Controller) {
		if d := c.St.Deploys[r.PathValue("id")]; d != nil {
			v = deployView(d)
		}
	})
	if v == nil {
		fail(w, fmt.Errorf("deploy: %w", reconcile.ErrNotFound))
		return
	}
	wire.WriteJSON(w, http.StatusOK, v)
}

func (s *Server) deployLogs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	s.followDeploy(r.Context(), w, r.PathValue("id"), r.URL.Query().Get("follow") == "1")
}

func (s *Server) listNodes(w http.ResponseWriter, _ *http.Request) {
	out := []Node{}
	s.view(func(c *reconcile.Controller) {
		for _, name := range slices.Sorted(maps.Keys(c.St.Nodes)) {
			n := c.St.Nodes[name]
			v := Node{Name: name, Online: !n.Dead, Memory: n.Memory, CPU: n.CPU, LastSeen: c.LastSeen(name)}
			for _, i := range c.St.Instances {
				if i.Node == name {
					v.MemoryUsed += i.Memory
					v.CPUUsed += i.CPU
					v.Containers++
				}
			}
			out = append(out, v)
		}
	})
	wire.WriteJSON(w, http.StatusOK, out)
}

func (s *Server) createToken(w http.ResponseWriter, _ *http.Request) {
	t, err := s.newJoinToken(time.Hour)
	if err != nil {
		fail(w, errors.Join(errInternal, err))
		return
	}
	wire.WriteJSON(w, http.StatusOK, t)
}

func (s *Server) removeNode(w http.ResponseWriter, r *http.Request) {
	if err := s.update(func(c *reconcile.Controller, _ time.Time) error { return c.RemoveNode(r.PathValue("node")) }); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// appLogs merges the logs of all replicas, each line marked with its origin.
func (s *Server) appLogs(w http.ResponseWriter, r *http.Request) {
	app := r.PathValue("app")
	if err := s.appExists(app); err != nil {
		fail(w, err)
		return
	}
	tail, err := strconv.Atoi(cmp.Or(r.URL.Query().Get("tail"), "100"))
	if err != nil {
		fail(w, errors.New("invalid tail"))
		return
	}
	follow := r.URL.Query().Get("follow") == "1"
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	ctl := http.NewResponseController(w)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	seen := map[string]bool{}
	for {
		type src struct{ id, node, addr string }
		var list []src
		s.view(func(c *reconcile.Controller) {
			for id, i := range c.St.Instances {
				if n := c.St.Nodes[i.Node]; i.App == app && !i.IsBuild() && i.Wanted() && n != nil && !n.Dead && !seen[id] {
					list = append(list, src{id, i.Node, n.Addr})
				}
			}
		})
		slices.SortFunc(list, func(a, b src) int { return cmp.Compare(a.id, b.id) })
		for _, x := range list {
			if o, ok := s.observed(x.id); !ok || o.State == reconcile.Pending {
				continue // no log yet
			}
			seen[x.id] = true
			wg.Go(func() {
				err := s.nodeLogs(ctx, x.node, x.addr, x.id, tail, follow, func(line string) error {
					mu.Lock()
					defer mu.Unlock()
					if _, err := fmt.Fprintf(w, "%s %s\n", x.id, line); err != nil {
						return err
					}
					if follow {
						return ctl.Flush()
					}
					return nil
				})
				if err != nil && ctx.Err() == nil {
					s.Log.Debug("logs", "instance", x.id, "error", err)
				}
			})
		}
		if !follow {
			wg.Wait()
			return
		}
		mu.Lock()
		_ = ctl.Flush()
		mu.Unlock()
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case <-time.After(time.Second):
		}
		tail = -1 // replicas that appear later are shown from their start
	}
}

func (s *Server) observed(id string) (it reconcile.Item, ok bool) {
	s.view(func(c *reconcile.Controller) { it, ok = c.Observed(id) })
	return
}

func (s *Server) nodeLogs(ctx context.Context, node, addr, id string, tail int, follow bool, emit func(string) error) error {
	cert, err := s.serverCert(pki.Request{Name: "server", Role: pki.RoleServer})
	if err != nil {
		return err
	}
	c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true,
		TLSClientConfig: pki.ClientConfig(s.ca.Cert, func() *tls.Certificate { return cert }, pki.NodeName(node))}}
	u := fmt.Sprintf("https://%s/v1/logs/%s?tail=%d", addr, id, tail)
	if follow {
		u += "&follow=1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	if err := wire.CheckResponse(resp); err != nil {
		return err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		if err := emit(sc.Text()); err != nil {
			return err
		}
	}
	return sc.Err()
}

// backup streams the database, repositories and artifacts. The master key is
// left out on purpose: whoever finds a backup must not be able to read it.
func (s *Server) backup(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/x-tar")
	if err := s.writeBackup(w); err != nil {
		s.Log.Error("backup", "error", err)
		panic(http.ErrAbortHandler)
	}
}

func (s *Server) writeBackup(w io.Writer) error {
	tw := tar.NewWriter(w)
	// The database first: files it mentions already exist and never change.
	if err := s.db.Snapshot(func(n int64) error {
		return tw.WriteHeader(&tar.Header{Name: dbFile, Size: n, Mode: 0o600, Typeflag: tar.TypeReg})
	}, tw); err != nil {
		return err
	}
	for _, d := range []string{artifactDir, repoDir} {
		err := filepath.WalkDir(filepath.Join(s.Dir, d), func(p string, e fs.DirEntry, err error) error {
			if err != nil || !e.Type().IsRegular() || strings.HasPrefix(e.Name(), "upload-") {
				if errors.Is(err, os.ErrNotExist) {
					return nil // removed meanwhile
				}
				return err
			}
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			st, err := f.Stat()
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(s.Dir, p)
			if err != nil {
				return err
			}
			if err := tw.WriteHeader(&tar.Header{Name: filepath.ToSlash(rel), Size: st.Size(), Mode: int64(st.Mode().Perm()), Typeflag: tar.TypeReg}); err != nil {
				return err
			}
			_, err = io.CopyN(tw, f, st.Size())
			return err
		})
		if err != nil {
			return err
		}
	}
	return tw.Close()
}
