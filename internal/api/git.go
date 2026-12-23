package api

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/build"
	"github.com/Diptyajeet/tiny-cloud/internal/reconcile"
	"github.com/Diptyajeet/tiny-cloud/internal/store"
	"github.com/Diptyajeet/tiny-cloud/internal/wire"
)

const (
	maxPush = 512 << 20
	// HookCommand is what git runs after a push.
	HookCommand = "__hook"

	envHookSocket = "TCLOUD_HOOK_SOCKET"
	envHookToken  = "TCLOUD_HOOK_TOKEN"
	envSelf       = "TCLOUD_SELF"
)

var commitRE = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

func (s *Server) repo(app string) string { return filepath.Join(s.Dir, repoDir, app+".git") }

// git prepares a git command. Its arguments are separate strings that no shell
// ever sees; app has been validated and the rest is fixed or a commit hash.
func (s *Server) git(ctx context.Context, app string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = s.repo(app)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + s.Dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_DIR=" + s.repo(app)}
	return cmd
}

// createRepo makes the bare repository of an app. The hook is a fixed script;
// everything variable reaches it through the environment.
func (s *Server) createRepo(app string) error {
	p := s.repo(app)
	if _, err := os.Stat(filepath.Join(p, "hooks", "post-receive")); err == nil {
		return nil
	}
	if err := os.MkdirAll(p, 0o700); err != nil {
		return err
	}
	if out, err := s.git(context.Background(), app, "init", "--quiet", "--bare", "--initial-branch=main", p).CombinedOutput(); err != nil {
		return fmt.Errorf("git init: %w: %s", err, out)
	}
	for k, v := range map[string]string{"receive.fsckObjects": "true", "receive.autogc": "false", "http.receivepack": "true",
		"receive.maxInputSize": fmt.Sprint(maxPush)} {
		if out, err := s.git(context.Background(), app, "config", k, v).CombinedOutput(); err != nil {
			return fmt.Errorf("git config: %w: %s", err, out)
		}
	}
	hook := "#!/bin/sh\nexec \"$" + envSelf + "\" " + HookCommand + "\n"
	return errors.Join(os.MkdirAll(filepath.Join(p, "hooks"), 0o700),
		os.WriteFile(filepath.Join(p, "hooks", "post-receive"), []byte(hook), 0o700))
}

// receive implements the push half of git's smart HTTP protocol.
func (s *Server) receive(w http.ResponseWriter, r *http.Request) {
	app, ok := strings.CutSuffix(r.PathValue("repo"), ".git")
	if !ok || !build.ValidName(app) {
		http.Error(w, "invalid repository name", http.StatusNotFound)
		return
	}
	advertise := r.Method == http.MethodGet
	if advertise && r.URL.Query().Get("service") != "git-receive-pack" {
		http.Error(w, "this repository only accepts pushes", http.StatusForbidden)
		return
	}
	err := s.update(func(c *reconcile.Controller, now time.Time) error {
		if _, err := c.App(app); errors.Is(err, reconcile.ErrNotFound) {
			_, err := c.CreateApp(app, now) // the first push creates the app
			return err
		}
		return nil
	})
	if err == nil {
		err = s.createRepo(app)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	args := []string{"receive-pack", "--stateless-rpc"}
	if advertise {
		w.Header().Set("Content-Type", "application/x-git-receive-pack-advertisement")
		io.WriteString(w, "001f# service=git-receive-pack\n0000")
		args = append(args, "--http-backend-info-refs")
	} else {
		w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	}
	// The push is stored even if the client disconnects while it is watching
	// the build, so the process must not die with the request.
	cmd := s.git(context.WithoutCancel(r.Context()), app, append(args, s.repo(app))...)
	if !advertise {
		token := randomHex(24)
		s.hookMu.Lock()
		s.hooks[token] = app
		s.hookMu.Unlock()
		defer func() { s.hookMu.Lock(); delete(s.hooks, token); s.hookMu.Unlock() }()
		cmd.Env = append(cmd.Env, envHookSocket+"="+filepath.Join(s.Dir, hookSocket), envHookToken+"="+token, envSelf+"="+s.Self)
		var in io.Reader = http.MaxBytesReader(w, r.Body, maxPush)
		if r.Header.Get("Content-Encoding") == "gzip" {
			z, err := gzip.NewReader(in)
			if err != nil {
				http.Error(w, "invalid gzip body", http.StatusBadRequest)
				return
			}
			in = io.LimitReader(z, maxPush)
		}
		cmd.Stdin = in
		_ = http.NewResponseController(w).EnableFullDuplex()
	}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &tolerantWriter{w: w, c: http.NewResponseController(w)}, &stderr
	if err := cmd.Run(); err != nil {
		s.Log.Warn("git push", "app", app, "error", err, "output", stderr.String())
	}
}

// tolerantWriter flushes every write, for live progress, and swallows errors
// so that a client that leaves early does not break the push.
type tolerantWriter struct {
	w io.Writer
	c *http.ResponseController
}

func (t *tolerantWriter) Write(p []byte) (int, error) {
	if _, err := t.w.Write(p); err == nil {
		_ = t.c.Flush()
	}
	return len(p), nil
}

// HookMain runs inside git after the commits have been stored. Everything it
// prints appears as "remote: ..." on the pusher's terminal.
func HookMain() int {
	var commit string
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 3 {
			continue
		}
		if f[2] != "refs/heads/main" && f[2] != "refs/heads/master" {
			fmt.Printf("%s was stored but not deployed; push to main to deploy.\n", strings.TrimPrefix(f[2], "refs/heads/"))
		} else if strings.Trim(f[1], "0") != "" {
			commit = f[1]
		}
	}
	if commit == "" {
		return 0
	}
	c := unixClient(os.Getenv(envHookSocket))
	req, err := http.NewRequest(http.MethodPost, "http://hook/", strings.NewReader(`{"commit":"`+commit+`"}`))
	if err != nil {
		fmt.Println(err)
		return 1
	}
	req.Header.Set("Authorization", "Bearer "+os.Getenv(envHookToken))
	resp, err := c.Do(req)
	if err != nil {
		fmt.Println("The control plane did not answer:", err)
		return 1
	}
	defer resp.Body.Close()
	if err := wire.CheckResponse(resp); err != nil {
		fmt.Println("Not deployed:", err)
		return 1
	}
	_, _ = io.Copy(os.Stdout, resp.Body)
	return 0
}

func (s *Server) hookHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hookMu.Lock()
		app := s.hooks[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		s.hookMu.Unlock()
		var q HookRequest
		if err := wire.ReadJSON(w, r, &q); err != nil || app == "" || !commitRE.MatchString(q.Commit) {
			fail(w, errForbidden)
			return
		}
		cfg, plan, err := build.Detect(&gitSource{s, r.Context(), app, q.Commit}, app)
		if err != nil {
			fail(w, err)
			return
		}
		if cfg.Name != app {
			fail(w, fmt.Errorf("%s names the app %q, but the push went to %q", build.ConfigFile, cfg.Name, app))
			return
		}
		var id string
		err = s.update(func(c *reconcile.Controller, now time.Time) error {
			d, err := c.Push(app, q.Commit, cfg, plan, now)
			if err == nil {
				id = d.ID
			}
			return err
		})
		if err != nil {
			fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		for _, l := range build.Describe(cfg, plan) {
			fmt.Fprintln(w, l)
		}
		fmt.Fprintf(w, "Deploy %s accepted. It continues even if you disconnect.\n", id)
		s.followDeploy(r.Context(), w, id, true)
	})
}

// gitSource reads an app's files straight from the pushed commit.
type gitSource struct {
	s      *Server
	ctx    context.Context
	app    string
	commit string
}

func (g *gitSource) Files() ([]string, error) {
	out, err := g.s.git(g.ctx, g.app, "ls-tree", "--name-only", "-z", g.commit).Output()
	if err != nil {
		return nil, fmt.Errorf("read commit: %w", err)
	}
	return strings.Split(strings.TrimRight(string(out), "\x00"), "\x00"), nil
}

func (g *gitSource) Read(name string) ([]byte, error) {
	cmd := g.s.git(g.ctx, g.app, "cat-file", "blob", g.commit+":"+name)
	p, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	const limit = 1 << 20
	b, err := io.ReadAll(io.LimitReader(p, limit+1))
	if len(b) > limit {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, fmt.Errorf("%s is too large", name)
	}
	return b, errors.Join(err, cmd.Wait())
}

// followDeploy streams build output and progress until the deploy is done.
func (s *Server) followDeploy(ctx context.Context, w io.Writer, id string, follow bool) {
	flush := func() {}
	if rw, ok := w.(http.ResponseWriter); ok {
		c := http.NewResponseController(rw)
		flush = func() { _ = c.Flush() }
	}
	sent := map[string]int64{}
	var last store.DeployPhase
	lastNote := ""
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for {
		var d *store.Deploy
		note, url := "", ""
		s.view(func(c *reconcile.Controller) {
			if x := c.St.Deploys[id]; x != nil {
				y := *x
				if x.Phase == store.Succeeded && follow && !c.Switched(x.App) && time.Since(x.DoneAt) < 10*time.Second {
					y.Phase = store.Rolling // "live" is only said once no request reaches the old release
				}
				d = &y
				if a := c.St.Apps[x.App]; a != nil {
					note, url = cmp.Or(x.Waiting, a.Problem), s.url(x.App)
				}
			}
		})
		if d == nil {
			fmt.Fprintln(w, "The app was deleted.")
			return
		}
		// The phase was read first, so all output that belongs to it is there.
		names, _ := s.buildLogs(id)
		for _, n := range names {
			f, err := os.Open(filepath.Join(s.Dir, logDir, id, n))
			if err != nil {
				continue
			}
			if _, err := f.Seek(sent[n], io.SeekStart); err == nil {
				c, _ := io.Copy(w, f)
				sent[n] += c
			}
			f.Close()
		}
		if d.Phase != last {
			switch d.Phase {
			case store.Queued:
				if last == "" && d.Release == 0 {
					fmt.Fprintln(w, "Waiting for a machine to build on...")
				} else if last == store.Building {
					fmt.Fprintln(w, "The machine disappeared, the build starts again...")
				}
			case store.Rolling:
				fmt.Fprintf(w, "Rolling out release %d...\n", d.Release)
			case store.Succeeded:
				fmt.Fprintf(w, "Release %d is live: %s\n", d.Release, url)
			case store.Failed:
				fmt.Fprintf(w, "DEPLOY FAILED: %s\nThe previous release, if there was one, keeps running.\n", d.Error)
			}
			last = d.Phase
		}
		if note != lastNote && note != "" && (d.Phase == store.Rolling || d.Waiting != "") {
			fmt.Fprintln(w, "Waiting: "+note)
		}
		lastNote = note
		flush()
		if d.Done() || !follow {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
