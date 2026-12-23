package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Diptyajeet/tiny-cloud/internal/network"
)

// On-disk names inside a container's directory.
const (
	fileSpec  = "spec.json"  // without secrets
	fileState = "state.json" // written once the application has started
	fileExit  = "exit.json"  // written after everything has been cleaned up
	fileLog   = "log"
)

type stateFile struct {
	ShimPid   int       `json:"shim_pid"`
	ShimStart uint64    `json:"shim_start"`
	InitPid   int       `json:"init_pid"`
	InitStart uint64    `json:"init_start"`
	StartedAt time.Time `json:"started_at"`
}

type exitFile struct {
	Code       int       `json:"code"`
	OOMKilled  bool      `json:"oom_killed"`
	FinishedAt time.Time `json:"finished_at"`
}

type shimInput struct {
	Spec   Spec   `json:"spec"`
	Cgroup string `json:"cgroup"`
}

// ShimMain supervises one container. args is the container directory.
func ShimMain(args []string) int {
	runtime.LockOSThread() // Pdeathsig follows the thread that forks init
	status := os.NewFile(3, "status")
	syscall.CloseOnExec(3)
	if len(args) != 1 {
		return 2
	}
	// The agent's signals are for the agent; a shim ends with its container.
	signal.Ignore(unix.SIGHUP, unix.SIGINT, unix.SIGTERM, unix.SIGPIPE)
	if err := runShim(args[0], status); err != nil {
		fmt.Fprintln(os.Stderr, "shim:", err)
		_, _ = status.WriteString(err.Error())
		return 1
	}
	return 0
}

func runShim(dir string, status *os.File) (err error) {
	var in shimInput
	if err := json.NewDecoder(os.Stdin).Decode(&in); err != nil {
		return fmt.Errorf("read spec: %w", err)
	}
	os.Stdin.Close()
	s, cg := &in.Spec, cgroup(in.Cgroup)

	logs, err := newLogWriter(filepath.Join(dir, fileLog), s.LogSize, s.SecretEnv)
	if err != nil {
		return err
	}
	defer logs.Close()

	// The shim already lives in its own mount namespace, so this mount is
	// invisible to the host and vanishes with the last process using it.
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_SLAVE, ""); err != nil {
		return fmt.Errorf("mount propagation: %w", err)
	}
	merged := filepath.Join(dir, "merged")
	if err := mountOverlay(s.Layers, dir, merged); err != nil {
		return err
	}
	defer func() { _ = unix.Unmount(merged, unix.MNT_DETACH) }()

	cleanup := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := cg.remove(ctx)
		if s.Endpoint != nil {
			err = errors.Join(err, network.Detach(*s.Endpoint))
		}
		return err
	}
	if err := cg.create(s); err != nil {
		return errors.Join(err, cleanup())
	}
	c, err := startInit(dir, merged, s, cg, logs)
	if err != nil {
		return errors.Join(err, cleanup())
	}

	st := stateFile{ShimPid: os.Getpid(), InitPid: c.cmd.Process.Pid, StartedAt: time.Now().UTC()}
	st.ShimStart, _ = startTime(st.ShimPid)
	st.InitStart, _ = startTime(st.InitPid)
	if err := writeJSON(filepath.Join(dir, fileState), &st); err != nil {
		_ = cg.kill()
		_ = c.cmd.Wait()
		return errors.Join(err, cleanup())
	}
	status.Close() // tells the agent the container is running

	c.output.Wait()
	waitErr := c.cmd.Wait()
	exit := exitFile{Code: exitCode(waitErr), OOMKilled: cg.oomKilled(), FinishedAt: time.Now().UTC()}
	if err := cleanup(); err != nil {
		fmt.Fprintln(os.Stderr, "shim: cleanup:", err)
	}
	_ = unix.Unmount(merged, unix.MNT_DETACH)
	return writeJSON(filepath.Join(dir, fileExit), &exit)
}

type child struct {
	cmd    *exec.Cmd
	output sync.WaitGroup
}

func startInit(dir, merged string, s *Spec, cg cgroup, logs *logWriter) (*child, error) {
	cgDir, err := os.Open(string(cg))
	if err != nil {
		return nil, err
	}
	defer cgDir.Close()
	confR, confW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer confW.Close()
	statR, statW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer statR.Close()
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		return nil, err
	}

	cmd := exec.Command("/proc/self/exe", InitCommand)
	cmd.Env = []string{}
	cmd.Stdout, cmd.Stderr = outW, errW
	cmd.ExtraFiles = []*os.File{confR, statW}
	ids := []syscall.SysProcIDMap{{ContainerID: 0, HostID: IDBase, Size: IDCount}}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: unix.CLONE_NEWUSER | unix.CLONE_NEWNS | unix.CLONE_NEWPID | unix.CLONE_NEWNET |
			unix.CLONE_NEWUTS | unix.CLONE_NEWIPC,
		UidMappings: ids, GidMappings: ids, GidMappingsEnableSetgroups: true,
		Credential: &syscall.Credential{Uid: 0, Gid: 0},
		Setsid:     true,
		Pdeathsig:  unix.SIGKILL,
		// clone3 places the child in its cgroup atomically: there is no
		// moment at which it runs without limits.
		UseCgroupFD: true, CgroupFD: int(cgDir.Fd()),
	}
	err = cmd.Start()
	for _, f := range []*os.File{confR, statW, outW, errW} {
		f.Close()
	}
	if err != nil {
		outR.Close()
		errR.Close()
		return nil, fmt.Errorf("clone container: %w", err)
	}
	c := &child{cmd: cmd}
	c.output.Go(func() { defer outR.Close(); logs.copy("out", outR) })
	c.output.Go(func() { defer errR.Close(); logs.copy("err", errR) })
	fail := func(err error) (*child, error) {
		_ = cg.kill()
		c.output.Wait()
		_ = cmd.Wait()
		return nil, err
	}

	mounts := append([]Mount{}, s.Mounts...)
	etc, err := writeEtc(dir, s)
	if err != nil {
		return fail(err)
	}
	mounts = append(mounts, etc...)
	if s.Endpoint != nil {
		if err := network.Attach(cmd.Process.Pid, *s.Endpoint); err != nil {
			return fail(fmt.Errorf("network: %w", err))
		}
	}
	cfg := initConfig{Root: merged, Hostname: s.Hostname, Args: s.Args, Cwd: s.Cwd, User: s.User,
		Env: append(append([]string{}, s.Env...), s.SecretEnv...), Mounts: mounts}
	if err := json.NewEncoder(confW).Encode(&cfg); err != nil {
		return fail(fmt.Errorf("configure init: %w", err))
	}
	// EOF without text means execve succeeded and closed the pipe.
	msg, err := io.ReadAll(statR)
	if err != nil {
		return fail(err)
	}
	if len(msg) > 0 {
		return fail(errors.New(string(msg)))
	}
	return c, nil
}

func writeEtc(dir string, s *Spec) ([]Mount, error) {
	hosts := "127.0.0.1 localhost\n"
	if s.Endpoint != nil {
		hosts += fmt.Sprintf("%s %s\n", s.Endpoint.IP, s.Hostname)
	}
	var resolv strings.Builder
	for _, d := range s.DNS {
		fmt.Fprintf(&resolv, "nameserver %s\n", d)
	}
	var out []Mount
	for name, data := range map[string]string{"hosts": hosts, "hostname": s.Hostname + "\n", "resolv.conf": resolv.String()} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			return nil, err
		}
		out = append(out, Mount{Source: p, Target: "/etc/" + name, ReadOnly: true})
	}
	return out, nil
}

func mountOverlay(layers []string, dir, merged string) error {
	// Mount options must fit in one page. Naming layers relative to their
	// shared parent keeps images with many layers under that limit.
	parent := filepath.Dir(layers[0])
	names := make([]string, len(layers))
	for i, l := range layers {
		if filepath.Dir(l) == parent {
			names[i] = filepath.Base(l)
		} else {
			parent, names = "/", append([]string{}, layers...)
			break
		}
	}
	if err := os.Chdir(parent); err != nil {
		return err
	}
	defer func() { _ = os.Chdir("/") }()
	// Without "volatile", unmounting flushes the host's whole file system, so
	// one container's end would wait for everybody's writes. The writable
	// layer is never mounted again, so nothing in it has to survive a crash.
	opts := fmt.Sprintf("volatile,lowerdir=%s,upperdir=%s,workdir=%s", strings.Join(names, ":"),
		filepath.Join(dir, "upper"), filepath.Join(dir, "work"))
	if len(opts) >= os.Getpagesize() {
		return fmt.Errorf("image has too many layers (%d)", len(layers))
	}
	if err := unix.Mount("overlay", merged, "overlay", unix.MS_NODEV, opts); err != nil {
		return fmt.Errorf("mount overlay: %w", err)
	}
	return nil
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		ws := ee.Sys().(syscall.WaitStatus)
		if ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ws.ExitStatus()
	}
	return 125
}

// startTime returns field 22 of /proc/<pid>/stat. Together with the pid it
// identifies a process even after the pid has been reused.
func startTime(pid int) (uint64, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	s := string(b)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
	if len(f) < 20 {
		return 0, errors.New("malformed stat")
	}
	if f[0] == "Z" || f[0] == "X" {
		return 0, os.ErrProcessDone
	}
	var n uint64
	_, err = fmt.Sscan(f[19], &n)
	return n, err
}

// writeJSON replaces a file atomically and durably.
func writeJSON(name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := name + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	err = errors.Join(err, f.Sync(), f.Close())
	if err != nil {
		return err
	}
	return os.Rename(tmp, name)
}
