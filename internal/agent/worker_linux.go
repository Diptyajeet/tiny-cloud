package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/build"
	"github.com/Diptyajeet/tiny-cloud/internal/image"
	"github.com/Diptyajeet/tiny-cloud/internal/reconcile"
	"github.com/Diptyajeet/tiny-cloud/internal/runtime"
	"github.com/Diptyajeet/tiny-cloud/internal/wire"
)

const (
	unhealthyAfter = 3  // failed checks in a row before leaving the routes
	stuckAfter     = 10 // before being replaced
	pidsLimit      = 512
)

// worker looks after one assignment.
type worker struct {
	wire.Assignment // Secrets are removed once the container has started
	ctx             context.Context
	cancel          context.CancelFunc
	done            chan struct{} // closed when its goroutine has ended

	// Guarded by agent.mu.
	item     reconcile.Item
	stopping bool
	stats    runtime.Stats
	statsAt  time.Time
}

func (a *agent) newWorker(as wire.Assignment) *worker {
	ctx, cancel := context.WithCancel(context.Background())
	w := &worker{Assignment: as, ctx: ctx, cancel: cancel, done: make(chan struct{}),
		item: reconcile.Item{ID: as.ID, State: reconcile.Pending}}
	a.workers[as.ID] = w
	return w
}

func (a *agent) launch(as wire.Assignment) {
	w := a.newWorker(as)
	go func() {
		defer close(w.done)
		var err error
		if as.Build {
			err = a.build(w)
		} else if err = a.startReplica(w); err == nil {
			a.watch(w)
		}
		if err != nil && w.ctx.Err() == nil {
			a.Log.Warn("assignment failed", "id", w.ID, "error", err)
			a.update(w, func(i *reconcile.Item) { i.State, i.Healthy, i.Error = reconcile.Exited, false, err.Error() })
		}
	}()
}

// update changes a worker's report and sends it soon.
func (a *agent) update(w *worker, f func(*reconcile.Item)) {
	a.mu.Lock()
	before := w.item
	f(&w.item)
	changed := before != w.item
	a.mu.Unlock()
	if changed {
		a.wake()
	}
}

// stop removes a container completely. Only then does it disappear from the
// reports, which is the control plane's proof that its memory is free.
func (a *agent) stop(w *worker) {
	w.cancel()
	<-w.done
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		err := a.rt.Stop(ctx, w.ID, stopGrace)
		if errors.Is(err, runtime.ErrNotFound) {
			err = nil
		}
		if err == nil {
			err = a.rt.Delete(ctx, w.ID)
		}
		cancel()
		if err == nil {
			break
		}
		a.Log.Error("could not remove container, trying again", "id", w.ID, "error", err)
		time.Sleep(time.Second)
	}
	a.mu.Lock()
	delete(a.workers, w.ID)
	a.mu.Unlock()
	a.wake()
}

func (a *agent) pull(ctx context.Context, name string, progress func(string)) (*image.Image, error) {
	img, err := a.store.Pull(ctx, name, progress)
	if err == nil {
		a.mu.Lock()
		a.used[img.Ref] = time.Now()
		a.mu.Unlock()
	}
	return img, err
}

// appEnv merges environments; later values win.
func appEnv(lists ...[]string) []string {
	seen := map[string]int{}
	var out []string
	for _, l := range lists {
		for _, e := range l {
			k, _, _ := strings.Cut(e, "=")
			if i, ok := seen[k]; ok {
				out[i] = e
				continue
			}
			seen[k] = len(out)
			out = append(out, e)
		}
	}
	return out
}

func (a *agent) startReplica(w *worker) error {
	defer a.store.Hold()()
	img, err := a.pull(w.ctx, w.Image, func(string) {})
	if err != nil {
		return err
	}
	layer, err := a.store.AddApp(w.ctx, image.Digest(w.Artifact), strings.TrimPrefix(build.AppDir, "/"), func() (io.ReadCloser, error) {
		return a.link.open(w.ctx, "/v1/artifact/"+w.Artifact)
	})
	if err != nil {
		return fmt.Errorf("fetch release: %w", err)
	}
	s := runtime.Spec{ID: w.ID, Hostname: w.ID, Layers: a.store.LayerPaths(img, layer), Args: w.Plan.Run, Cwd: build.AppDir,
		User: img.Config.Config.User, Memory: w.Memory, CPU: w.CPU, Pids: pidsLimit,
		Env: appEnv(img.Config.Config.Env, w.Plan.RunEnv, []string{"PORT=" + strconv.Itoa(w.Config.Port),
			"TCLOUD_APP=" + w.App, "TCLOUD_RELEASE=" + strconv.Itoa(w.Release)})}
	for _, v := range w.Config.Volumes {
		dir := filepath.Join(a.Dir, "volumes", w.App, v.Name)
		if err := ownedDir(dir); err != nil {
			return err
		}
		s.Mounts = append(s.Mounts, runtime.Mount{Source: dir, Target: v.Path})
	}
	secrets := w.Secrets
	w.Secrets = nil
	label, err := json.Marshal(w.Assignment)
	if err != nil {
		return err
	}
	s.Labels = map[string]string{"assignment": string(label)}
	if s, err = a.create(s); err != nil {
		return err
	}
	if err := a.rt.Start(w.ctx, w.ID, secrets); err != nil {
		return err
	}
	a.update(w, func(i *reconcile.Item) { i.State, i.IP = reconcile.Running, s.Endpoint.IP.String() })
	return nil
}

// ownedDir creates a directory that belongs to container root.
func ownedDir(dir string) error {
	if st, err := os.Stat(dir); err == nil && st.Sys().(*syscall.Stat_t).Uid != 0 {
		return nil
	}
	// Still owned by host root: new, or a crash came before the chown.
	if err := os.MkdirAll(filepath.Dir(dir), 0o711); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return os.Chown(dir, runtime.IDBase, runtime.IDBase)
}

// watch checks health until the container exits or the worker is stopped.
func (a *agent) watch(w *worker) {
	fails, was := 0, w.item.Healthy
	var next time.Time // next health check; exits are noticed sooner
	for {
		info, err := a.rt.Inspect(w.ID)
		if err != nil || info.Status == runtime.Exited {
			why := a.exitReason(info, err)
			a.Log.Warn("container exited", "id", w.ID, "reason", why)
			a.update(w, func(i *reconcile.Item) { i.State, i.Healthy, i.Error = reconcile.Exited, false, why })
			return
		}
		if wait := time.Until(next); wait > 0 {
			select {
			case <-w.ctx.Done():
				return
			case <-time.After(min(wait, 200*time.Millisecond)):
			}
			continue
		}
		if err := checkHealth(w.ctx, w.item.IP, w.Config); err == nil {
			fails, was = 0, true
			a.update(w, func(i *reconcile.Item) { i.Healthy, i.Stuck = true, false })
		} else if fails++; was && fails >= unhealthyAfter {
			a.update(w, func(i *reconcile.Item) { i.Healthy, i.Stuck = false, fails >= stuckAfter })
		}
		pause := 2 * time.Second
		if !was || fails > 0 {
			pause = 250 * time.Millisecond
		}
		if was && fails >= unhealthyAfter {
			pause = time.Second
		}
		next = time.Now().Add(pause)
	}
}

func (a *agent) exitReason(i runtime.Info, err error) string {
	if err != nil {
		return err.Error()
	}
	why := fmt.Sprintf("the app exited with code %d", i.ExitCode)
	if i.OOMKilled {
		why = fmt.Sprintf("the app used more than its %d MB of memory", i.Spec.Memory>>20)
	}
	var b bytes.Buffer
	if runtime.TailLogs(context.Background(), a.rt.LogPath(i.ID), 3, false, nil, &b) == nil {
		var last []string
		for _, l := range strings.Split(strings.TrimSpace(b.String()), "\n") {
			if f := strings.SplitN(l, " ", 3); len(f) == 3 {
				last = append(last, fmt.Sprintf("%.200s", f[2]))
			}
		}
		if len(last) > 0 {
			why += "; last output: " + strings.Join(last, " | ")
		}
	}
	return why
}

var healthClient = &http.Client{
	Timeout:       2 * time.Second,
	Transport:     &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func checkHealth(ctx context.Context, ip string, c build.Config) error {
	addr := net.JoinHostPort(ip, strconv.Itoa(c.Port))
	if c.Health == "" {
		conn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", addr)
		if err != nil {
			return err
		}
		return conn.Close()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+c.Health, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "tcloud-health")
	resp, err := healthClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("health check answered %s", resp.Status)
	}
	return nil
}
