package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Diptyajeet/tiny-cloud/internal/network"
)

// Runtime manages the containers below one directory. It keeps no state in
// memory: everything is read back from disk and the kernel, so a restarted
// agent sees exactly what the previous one did.
type Runtime struct {
	dir    string
	self   string
	parent cgroup
}

// New prepares a runtime. cgroupName is the parent cgroup of its containers and
// self is the tcloud binary to re-execute.
func New(dir, cgroupName, self string) (*Runtime, error) {
	if !ValidID(cgroupName) {
		return nil, fmt.Errorf("invalid cgroup name %q", cgroupName)
	}
	// Container root must be able to walk to its root filesystem.
	if err := os.MkdirAll(dir, 0o711); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o711); err != nil {
		return nil, err
	}
	parent, err := setupCgroupParent(cgroupName)
	if err != nil {
		return nil, err
	}
	return &Runtime{dir: dir, self: self, parent: parent}, nil
}

// Close removes the parent cgroup. It fails while containers exist.
func (r *Runtime) Close() error {
	err := os.Remove(string(r.parent))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (r *Runtime) path(id string, name ...string) string {
	return filepath.Join(append([]string{r.dir, id}, name...)...)
}

// LogPath is the container's current log file.
func (r *Runtime) LogPath(id string) string { return r.path(id, fileLog) }

// Create prepares the directories of a container without starting anything.
func (r *Runtime) Create(s Spec) (err error) {
	if err := s.Validate(); err != nil {
		return err
	}
	if err := os.Mkdir(r.path(s.ID), 0o711); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(r.path(s.ID))
		}
	}()
	for _, d := range []string{"upper", "work", "merged"} {
		if err := os.Mkdir(r.path(s.ID, d), 0o755); err != nil {
			return err
		}
	}
	if err := os.Chown(r.path(s.ID, "upper"), IDBase, IDBase); err != nil {
		return err
	}
	s.SecretEnv = nil
	return writeJSON(r.path(s.ID, fileSpec), &s)
}

// Start launches a created container and returns once its process is running.
func (r *Runtime) Start(ctx context.Context, id string, secretEnv []string) error {
	info, err := r.Inspect(id)
	if err != nil {
		return err
	}
	if info.Status != Created {
		return fmt.Errorf("container %s is already %s", id, info.Status)
	}
	s := info.Spec
	s.SecretEnv = secretEnv
	if err := s.Validate(); err != nil {
		return err
	}
	in, err := json.Marshal(shimInput{Spec: s, Cgroup: string(r.parent.child(id))})
	if err != nil {
		return err
	}
	shimLog, err := os.OpenFile(r.path(id, "shim.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer shimLog.Close()
	inR, inW, err := os.Pipe()
	if err != nil {
		return err
	}
	stR, stW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return err
	}
	defer stR.Close()
	cmd := exec.Command(r.self, ShimCommand, r.path(id))
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, shimLog, shimLog
	cmd.ExtraFiles = []*os.File{stW}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Cloneflags: unix.CLONE_NEWNS}
	err = cmd.Start()
	inR.Close()
	stW.Close()
	if err != nil {
		inW.Close()
		return fmt.Errorf("start shim: %w", err)
	}
	go func() { _ = cmd.Wait() }()
	_, err = inW.Write(in)
	inW.Close()
	if err != nil {
		return fmt.Errorf("configure shim: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })
	defer stop()
	msg, err := io.ReadAll(stR)
	if err != nil {
		return err
	}
	if len(msg) > 0 {
		return errors.New(string(msg))
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if _, err := os.Stat(r.path(id, fileState)); err != nil {
		return errors.New("shim ended before the container started")
	}
	return nil
}

// Inspect reads the current state of a container.
func (r *Runtime) Inspect(id string) (Info, error) {
	if !ValidID(id) {
		return Info{}, ErrNotFound
	}
	info := Info{ID: id, Status: Created}
	if err := readJSON(r.path(id, fileSpec), &info.Spec); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Info{}, ErrNotFound
		}
		return Info{}, err
	}
	var st stateFile
	if err := readJSON(r.path(id, fileState), &st); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return info, nil
		}
		return Info{}, err
	}
	info.StartedAt = st.StartedAt
	// Look at the shim before the exit file: the shim writes that file last,
	// so "shim gone, no exit file" really means it was killed.
	started, err := startTime(st.ShimPid)
	alive := err == nil && started == st.ShimStart
	var ex exitFile
	if err := readJSON(r.path(id, fileExit), &ex); err == nil {
		info.Status, info.ExitCode, info.OOMKilled, info.FinishedAt = Exited, ex.Code, ex.OOMKilled, ex.FinishedAt
		return info, nil
	}
	if alive {
		info.Status, info.Pid = Running, st.InitPid
		return info, nil
	}
	info.Status, info.ExitCode = Exited, 137
	return info, nil
}

// List returns every container, whatever its state.
func (r *Runtime) List() ([]Info, error) {
	ents, err := os.ReadDir(r.dir)
	if err != nil {
		return nil, err
	}
	var out []Info
	for _, e := range ents {
		info, err := r.Inspect(e.Name())
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, info)
	}
	return out, nil
}

// Signal delivers a signal to the application's process group through init.
func (r *Runtime) Signal(id string, sig unix.Signal) error {
	var st stateFile
	if err := readJSON(r.path(id, fileState), &st); err != nil {
		return ErrNotRunning
	}
	// Open first, then compare start times: after that the descriptor cannot
	// silently come to mean another process.
	fd, err := unix.PidfdOpen(st.InitPid, 0)
	if err != nil {
		return ErrNotRunning
	}
	defer unix.Close(fd)
	if t, err := startTime(st.InitPid); err != nil || t != st.InitStart {
		return ErrNotRunning
	}
	if err := unix.PidfdSendSignal(fd, sig, nil, 0); err != nil {
		return ErrNotRunning
	}
	return nil
}

// Stop asks politely with SIGTERM and kills the container after timeout.
func (r *Runtime) Stop(ctx context.Context, id string, timeout time.Duration) error {
	info, err := r.Inspect(id)
	if err != nil {
		return err
	}
	if info.Status != Running {
		return nil
	}
	if err := r.Signal(id, unix.SIGTERM); err == nil {
		wctx, cancel := context.WithTimeout(ctx, timeout)
		_, err := r.Wait(wctx, id)
		cancel()
		if err == nil {
			return nil
		}
	}
	return r.Kill(ctx, id)
}

// Kill ends every process of the container at once through its cgroup, so not
// even a fork bomb can outrun it.
func (r *Runtime) Kill(ctx context.Context, id string) error {
	if !ValidID(id) {
		return ErrNotFound
	}
	if err := r.parent.child(id).kill(); err != nil {
		return err
	}
	_, err := r.Wait(ctx, id)
	return err
}

// Wait blocks until the container has exited and been cleaned up.
func (r *Runtime) Wait(ctx context.Context, id string) (Info, error) {
	for {
		info, err := r.Inspect(id)
		if err != nil || info.Status == Exited {
			return info, err
		}
		select {
		case <-ctx.Done():
			return info, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// Delete kills the container if necessary and removes every trace of it. It is
// safe to repeat, and also repairs what a killed shim left behind.
func (r *Runtime) Delete(ctx context.Context, id string) error {
	info, err := r.Inspect(id)
	if errors.Is(err, ErrNotFound) {
		if ValidID(id) {
			return os.RemoveAll(r.path(id)) // a Create that crashed half way
		}
		return nil
	}
	if err != nil {
		return err
	}
	if info.Status == Running {
		if err := r.Kill(ctx, id); err != nil {
			return err
		}
	}
	if err := r.parent.child(id).remove(ctx); err != nil {
		return err
	}
	if info.Spec.Endpoint != nil {
		if err := network.Detach(*info.Spec.Endpoint); err != nil {
			return err
		}
	}
	// Remove the spec last, so an interrupted delete is retried.
	for _, d := range []string{"merged", "work", "upper"} {
		if err := os.RemoveAll(r.path(id, d)); err != nil {
			return err
		}
	}
	return os.RemoveAll(r.path(id))
}

// Stats reads the container's cgroup counters.
func (r *Runtime) Stats(id string) Stats {
	if !ValidID(id) {
		return Stats{}
	}
	return r.parent.child(id).stats()
}

func readJSON(name string, v any) error {
	b, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}
