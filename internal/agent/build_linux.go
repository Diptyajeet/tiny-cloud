package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/build"
	"github.com/Diptyajeet/tiny-cloud/internal/image"
	"github.com/Diptyajeet/tiny-cloud/internal/reconcile"
	"github.com/Diptyajeet/tiny-cloud/internal/runtime"
)

const maxArtifact = 1 << 30

// build turns source code into an artifact. The app's build command runs in a
// container with the same isolation as the app itself, and without its
// secrets, so they cannot end up in the output.
func (a *agent) build(w *worker) (err error) {
	ctx, cancel := context.WithTimeout(w.ctx, time.Duration(w.Timeout)*time.Second)
	defer cancel()
	out := newLogSender(a.link, w.ID)
	defer func() {
		if err != nil && w.ctx.Err() == nil {
			if ctx.Err() != nil {
				err = fmt.Errorf("the build took longer than %v", time.Duration(w.Timeout)*time.Second)
			}
			out.line("Build failed: " + err.Error())
		}
		out.close()
	}()
	dir := filepath.Join(a.Dir, "builds", w.ID)
	src := filepath.Join(dir, "src")
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	if err := ownedDir(src); err != nil {
		return err
	}
	rc, err := a.link.open(ctx, "/v1/source/"+w.ID)
	if err != nil {
		return fmt.Errorf("fetch source: %w", err)
	}
	err = image.Unpack(rc, src, image.UnpackOptions{Shift: runtime.IDBase, Limits: image.Limits{Bytes: maxArtifact, Files: 200000}})
	rc.Close()
	if err != nil {
		return fmt.Errorf("unpack source: %w", err)
	}
	if w.Plan.Build != "" {
		if err := a.runBuild(ctx, w, src, out); err != nil {
			return err
		}
	}
	run, err := a.pull(ctx, w.Plan.RunImage, out.line)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "artifact-")
	if err != nil {
		return err
	}
	defer f.Close()
	digest, err := image.Pack(f, src, runtime.IDBase, maxArtifact)
	if err != nil {
		return fmt.Errorf("pack release: %w", err)
	}
	size, _ := f.Seek(0, io.SeekCurrent)
	out.line(fmt.Sprintf("Release packed: %.1f MB", float64(size)/(1<<20)))
	if err := a.link.upload(ctx, "/v1/artifact/"+string(digest), f, size); err != nil {
		return fmt.Errorf("upload release: %w", err)
	}
	out.close() // everything has to arrive before the result does
	a.update(w, func(i *reconcile.Item) {
		i.State, i.Artifact, i.Image = reconcile.Built, string(digest), run.Ref
	})
	return nil
}

func (a *agent) runBuild(ctx context.Context, w *worker, src string, out *logSender) error {
	release := a.store.Hold()
	img, err := a.pull(ctx, w.Plan.BuildImage, out.line)
	if err != nil {
		release()
		return err
	}
	cache := filepath.Join(a.Dir, "cache", w.App) // per app: apps must not poison each other
	if err := ownedDir(cache); err != nil {
		release()
		return err
	}
	as := w.Assignment
	label, _ := json.Marshal(as)
	s, err := a.create(runtime.Spec{ID: w.ID, Hostname: "build", Layers: a.store.LayerPaths(img),
		Args: []string{"/bin/sh", "-c", w.Plan.Build}, Cwd: build.AppDir, Memory: w.Memory, CPU: w.CPU, Pids: 1024,
		Env:    appEnv(img.Config.Config.Env, []string{"CI=true", "HOME=/root"}, w.Plan.BuildEnv),
		Mounts: []runtime.Mount{{Source: src, Target: build.AppDir}, {Source: cache, Target: "/cache"}},
		Labels: map[string]string{"assignment": string(label)}})
	release()
	if err != nil {
		return err
	}
	out.line("Running: " + w.Plan.Build)
	begin := time.Now()
	if err := a.rt.Start(ctx, s.ID, nil); err != nil {
		return err
	}
	a.update(w, func(i *reconcile.Item) { i.State = reconcile.Running })
	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(runtime.TailLogs(ctx, a.rt.LogPath(s.ID), -1, true, func() bool {
			i, err := a.rt.Inspect(s.ID)
			return err != nil || i.Status == runtime.Exited
		}, pw))
	}()
	out.copy(pr)
	info, err := a.rt.Wait(ctx, s.ID)
	if err != nil {
		// Whatever the build left running must not touch src any more.
		return errors.Join(err, a.rt.Kill(context.WithoutCancel(ctx), s.ID))
	}
	if info.OOMKilled {
		return fmt.Errorf("the build used more than its %d MB of memory", w.Memory>>20)
	}
	if info.ExitCode != 0 {
		return fmt.Errorf("the build command exited with code %d", info.ExitCode)
	}
	out.line(fmt.Sprintf("Build finished in %.1fs", time.Since(begin).Seconds()))
	return nil
}

// logSender forwards build output to the control plane in order.
type logSender struct {
	link *link
	id   string
	mu   sync.Mutex
	buf  bytes.Buffer
	sent int64
	stop chan struct{}
	done chan struct{}
	once sync.Once
}

func newLogSender(l *link, id string) *logSender {
	s := &logSender{link: l, id: id, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				s.flush()
			case <-s.stop:
				for i := 0; i < 5 && !s.flush(); i++ {
					time.Sleep(200 * time.Millisecond)
				}
				return
			}
		}
	}()
	return s
}

func (s *logSender) line(l string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.buf.Len() < 4<<20 { // the control plane is away and the build is noisy
		s.buf.WriteString(l + "\n")
	}
}

// copy strips the time and stream name from each log line.
func (s *logSender) copy(r io.Reader) {
	var rest []byte
	b := make([]byte, 32<<10)
	for {
		n, err := r.Read(b)
		rest = append(rest, b[:n]...)
		for {
			i := bytes.IndexByte(rest, '\n')
			if i < 0 {
				break
			}
			if f := strings.SplitN(string(rest[:i]), " ", 3); len(f) == 3 {
				s.line(f[2])
			}
			rest = rest[i+1:]
		}
		if err != nil {
			return
		}
	}
}

func (s *logSender) flush() bool {
	s.mu.Lock()
	b := bytes.Clone(s.buf.Bytes())
	s.mu.Unlock()
	if len(b) == 0 {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// The offset makes repeats harmless when an answer gets lost.
	if err := s.link.send(ctx, http.MethodPost, fmt.Sprintf("/v1/buildlog/%s?offset=%d", s.id, s.sent), bytes.NewReader(b), int64(len(b))); err != nil {
		return false
	}
	s.mu.Lock()
	s.buf.Next(len(b))
	s.mu.Unlock()
	s.sent += int64(len(b))
	return true
}

func (s *logSender) close() {
	s.once.Do(func() { close(s.stop) })
	<-s.done
}
