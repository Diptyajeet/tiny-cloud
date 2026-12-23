package runtime

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// initConfig travels from shim to init, and on to exec, through pipes.
type initConfig struct {
	Root     string   `json:"root"`
	Hostname string   `json:"hostname"`
	Args     []string `json:"args"`
	Env      []string `json:"env"`
	Cwd      string   `json:"cwd"`
	User     string   `json:"user"`
	Mounts   []Mount  `json:"mounts"`
}

const (
	fdConfig = 3
	fdStatus = 4
)

// InitMain is PID 1 of the container. It never returns.
func InitMain() {
	runtime.LockOSThread()
	status := os.NewFile(fdStatus, "status")
	syscall.CloseOnExec(fdStatus)
	code, err := runInit(status)
	if err != nil {
		_, _ = status.WriteString(err.Error())
		os.Exit(125)
	}
	os.Exit(code)
}

func runInit(status *os.File) (int, error) {
	var cfg initConfig
	pipe := os.NewFile(fdConfig, "config")
	// The shim sends the configuration only after the network is ready.
	if err := json.NewDecoder(pipe).Decode(&cfg); err != nil {
		return 0, fmt.Errorf("read config: %w", err)
	}
	pipe.Close()

	// Entered here rather than at clone time, because a cgroup namespace is
	// rooted at the creator's cgroup and the creator was the shim.
	if err := unix.Unshare(unix.CLONE_NEWCGROUP); err != nil {
		return 0, fmt.Errorf("cgroup namespace: %w", err)
	}
	if err := unix.Sethostname([]byte(cfg.Hostname)); err != nil {
		return 0, fmt.Errorf("hostname: %w", err)
	}
	if err := setupRoot(&cfg); err != nil {
		return 0, err
	}

	sigs := make(chan os.Signal, 32)
	signal.Notify(sigs, unix.SIGTERM, unix.SIGINT, unix.SIGHUP, unix.SIGQUIT, unix.SIGUSR1, unix.SIGUSR2, unix.SIGWINCH)

	r, w, err := os.Pipe()
	if err != nil {
		return 0, err
	}
	cmd := exec.Command("/proc/self/exe", ExecCommand)
	cmd.Env = []string{}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{r, status}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start exec stage: %w", err)
	}
	r.Close()
	app := cmd.Process.Pid

	// PID 1 only has to signal and reap from now on. Being undumpable keeps
	// the application out of /proc/1/mem even though both are container root.
	// The exec stage is still waiting for its configuration, so all of this is
	// in force before any application code runs.
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return 0, err
	}
	if err := setProcessCaps(capMask(unix.CAP_KILL)); err != nil {
		return 0, err
	}
	if err := applySeccomp(); err != nil {
		return 0, err
	}
	if err := json.NewEncoder(w).Encode(&cfg); err != nil {
		return 0, err
	}
	w.Close()
	status.Close()

	go func() {
		for s := range sigs {
			_ = unix.Kill(-app, s.(syscall.Signal))
		}
	}()
	for {
		var ws unix.WaitStatus
		pid, err := unix.Wait4(-1, &ws, 0, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("wait: %w", err)
		}
		if pid != app {
			continue // an orphan was adopted and is now reaped
		}
		if ws.Signaled() {
			return 128 + int(ws.Signal()), nil
		}
		return ws.ExitStatus(), nil
	}
}

func setupRoot(cfg *initConfig) error {
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("private propagation: %w", err)
	}
	if err := unix.Mount(cfg.Root, cfg.Root, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
		return fmt.Errorf("bind root: %w", err)
	}
	root, err := unix.Open(cfg.Root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open root: %w", err)
	}
	const safe = unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC
	type mnt struct {
		src, dst, fs string
		flags        uintptr
		data         string
	}
	for _, m := range []mnt{
		{"proc", "/proc", "proc", safe, ""},
		{"tmpfs", "/dev", "tmpfs", unix.MS_NOSUID | unix.MS_NOEXEC, "mode=755,size=64k"},
		{"devpts", "/dev/pts", "devpts", unix.MS_NOSUID | unix.MS_NOEXEC, "newinstance,ptmxmode=0666,mode=0620"},
		{"tmpfs", "/dev/shm", "tmpfs", safe, "mode=1777,size=64m"},
	} {
		if err := mountIn(root, m.dst, true, func(target string) error {
			return unix.Mount(m.src, target, m.fs, m.flags, m.data)
		}); err != nil {
			return fmt.Errorf("mount %s: %w", m.dst, err)
		}
	}
	for _, d := range []string{"null", "zero", "full", "random", "urandom", "tty"} {
		if err := mountIn(root, "/dev/"+d, false, func(target string) error {
			return unix.Mount("/dev/"+d, target, "", unix.MS_BIND, "")
		}); err != nil {
			return fmt.Errorf("device %s: %w", d, err)
		}
	}
	for link, to := range map[string]string{"fd": "/proc/self/fd", "stdin": "/proc/self/fd/0",
		"stdout": "/proc/self/fd/1", "stderr": "/proc/self/fd/2", "ptmx": "pts/ptmx"} {
		dev, err := openIn(root, "/dev", unix.O_PATH|unix.O_DIRECTORY)
		if err != nil {
			return err
		}
		err = unix.Symlinkat(to, dev, link)
		unix.Close(dev)
		if err != nil {
			return fmt.Errorf("symlink /dev/%s: %w", link, err)
		}
	}
	for _, m := range cfg.Mounts {
		st, err := os.Stat(m.Source)
		if err != nil {
			return fmt.Errorf("mount source: %w", err)
		}
		if err := mountIn(root, m.Target, st.IsDir(), func(target string) error {
			return unix.Mount(m.Source, target, "", unix.MS_BIND, "")
		}); err != nil {
			return fmt.Errorf("mount %s: %w", m.Target, err)
		}
		flags := uintptr(unix.MS_NOSUID | unix.MS_NODEV)
		if m.ReadOnly {
			flags |= unix.MS_RDONLY
		}
		if err := remount(root, m.Target, flags); err != nil {
			return fmt.Errorf("remount %s: %w", m.Target, err)
		}
	}
	if err := maskProc(root, safe); err != nil {
		return err
	}

	// pivot_root(".", ".") stacks the old root on top of the new one, and the
	// detach then removes the host's filesystem from this namespace.
	old, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	if err := unix.Fchdir(root); err != nil {
		return err
	}
	if err := unix.PivotRoot(".", "."); err != nil {
		return fmt.Errorf("pivot_root: %w", err)
	}
	if err := unix.Fchdir(old); err != nil {
		return err
	}
	if err := unix.Mount("", ".", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return err
	}
	if err := unix.Unmount(".", unix.MNT_DETACH); err != nil {
		return fmt.Errorf("detach old root: %w", err)
	}
	unix.Close(old)
	unix.Close(root)
	return os.Chdir("/")
}

// maskProc hides kernel interfaces that are not namespaced.
func maskProc(root int, safe uintptr) error {
	for _, p := range []string{"/proc/bus", "/proc/fs", "/proc/irq", "/proc/sys", "/proc/sysrq-trigger"} {
		if !existsIn(root, p) {
			continue
		}
		if err := mountIn(root, p, !strings.HasSuffix(p, "trigger"), func(target string) error {
			return unix.Mount(target, target, "", unix.MS_BIND|unix.MS_REC, "")
		}); err != nil {
			return fmt.Errorf("protect %s: %w", p, err)
		}
		if err := remount(root, p, safe|unix.MS_RDONLY); err != nil {
			return fmt.Errorf("protect %s: %w", p, err)
		}
	}
	for _, p := range []string{"/proc/kcore", "/proc/keys", "/proc/key-users", "/proc/latency_stats",
		"/proc/timer_list", "/proc/timer_stats", "/proc/sched_debug", "/proc/kallsyms", "/proc/kmsg",
		"/proc/acpi", "/proc/scsi", "/proc/asound", "/proc/interrupts", "/proc/sysvipc/none"} {
		if !existsIn(root, p) {
			continue
		}
		fd, err := openIn(root, p, unix.O_PATH)
		if err != nil {
			return err
		}
		var st unix.Stat_t
		err = unix.Fstat(fd, &st)
		target := fdPath(fd)
		if err == nil {
			if st.Mode&unix.S_IFMT == unix.S_IFDIR {
				err = unix.Mount("tmpfs", target, "tmpfs", safe|unix.MS_RDONLY, "size=0k")
			} else {
				err = unix.Mount("/dev/null", target, "", unix.MS_BIND, "")
			}
		}
		unix.Close(fd)
		if err != nil {
			return fmt.Errorf("mask %s: %w", p, err)
		}
	}
	return nil
}

func fdPath(fd int) string { return "/proc/self/fd/" + strconv.Itoa(fd) }

// openIn resolves p as if root were "/", so a symlink planted in an image can
// never lead a mount or a file creation out to the host.
func openIn(root int, p string, flags uint64) (int, error) {
	how := unix.OpenHow{Flags: flags | unix.O_CLOEXEC, Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS}
	for {
		fd, err := unix.Openat2(root, p, &how)
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return -1, &os.PathError{Op: "openat2", Path: p, Err: err}
		}
		return fd, nil
	}
}

func existsIn(root int, p string) bool {
	fd, err := openIn(root, p, unix.O_PATH)
	if err != nil {
		return false
	}
	unix.Close(fd)
	return true
}

// ensureIn creates the missing parts of a mount point and returns it opened.
func ensureIn(root int, p string, dir bool) (int, error) {
	fd, err := openIn(root, p, unix.O_PATH)
	if err == nil {
		return fd, nil
	}
	if !errors.Is(err, unix.ENOENT) {
		return -1, err
	}
	parent, err := ensureIn(root, path.Dir(p), true)
	if err != nil {
		return -1, err
	}
	defer unix.Close(parent)
	if dir {
		err = unix.Mkdirat(parent, path.Base(p), 0o755)
	} else {
		var f int
		f, err = unix.Openat(parent, path.Base(p), unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_WRONLY, 0o644)
		if err == nil {
			unix.Close(f)
		}
	}
	if err != nil && !errors.Is(err, unix.EEXIST) {
		return -1, &os.PathError{Op: "create", Path: p, Err: err}
	}
	return openIn(root, p, unix.O_PATH)
}

func mountIn(root int, p string, dir bool, mount func(target string) error) error {
	fd, err := ensureIn(root, p, dir)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return mount(fdPath(fd))
}

// remount reopens p, so that it addresses the mount now on top.
func remount(root int, p string, flags uintptr) error {
	fd, err := openIn(root, p, unix.O_PATH)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	// Flags inherited from the host's mount are locked and must be repeated.
	var st unix.Statfs_t
	if err := unix.Fstatfs(fd, &st); err != nil {
		return err
	}
	for from, to := range map[int64]uintptr{unix.ST_NOSUID: unix.MS_NOSUID, unix.ST_NODEV: unix.MS_NODEV,
		unix.ST_NOEXEC: unix.MS_NOEXEC, unix.ST_RDONLY: unix.MS_RDONLY, unix.ST_NOATIME: unix.MS_NOATIME,
		unix.ST_NODIRATIME: unix.MS_NODIRATIME, unix.ST_RELATIME: unix.MS_RELATIME} {
		if int64(st.Flags)&from != 0 {
			flags |= to
		}
	}
	return unix.Mount("", fdPath(fd), "", unix.MS_BIND|unix.MS_REMOUNT|flags, "")
}

// ExecMain drops privileges on one locked thread and then calls execve from
// it, so the application starts with exactly that thread's credentials.
func ExecMain() {
	runtime.LockOSThread()
	status := os.NewFile(fdStatus, "status")
	syscall.CloseOnExec(fdStatus)
	err := runExec()
	_, _ = io.WriteString(status, err.Error())
	os.Exit(126)
}

func runExec() error {
	var cfg initConfig
	pipe := os.NewFile(fdConfig, "config")
	if err := json.NewDecoder(pipe).Decode(&cfg); err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	pipe.Close()

	uid, gid, home, err := lookupUser(cfg.User)
	if err != nil {
		return err
	}
	env := cfg.Env
	if envValue(env, "HOME") == "" {
		env = append(env, "HOME="+home)
	}
	bin, err := lookPath(cfg.Args[0], envValue(env, "PATH"))
	if err != nil {
		return err
	}
	if cfg.Cwd == "" {
		cfg.Cwd = "/"
	}
	if err := os.MkdirAll(cfg.Cwd, 0o755); err != nil {
		return fmt.Errorf("working directory: %w", err)
	}
	if err := os.Chdir(cfg.Cwd); err != nil {
		return fmt.Errorf("working directory: %w", err)
	}
	if err := unix.Setrlimit(unix.RLIMIT_CORE, &unix.Rlimit{}); err != nil {
		return err
	}
	unix.Umask(0o022)
	if err := dropBounding(keptCaps); err != nil {
		return err
	}
	// Raw calls affect this thread only; the Go wrappers would try to change
	// every thread, which is unnecessary just before execve.
	if _, _, e := unix.RawSyscall(unix.SYS_SETGROUPS, 0, 0, 0); e != 0 {
		return fmt.Errorf("setgroups: %w", e)
	}
	if _, _, e := unix.RawSyscall(unix.SYS_SETRESGID, uintptr(gid), uintptr(gid), uintptr(gid)); e != 0 {
		return fmt.Errorf("setgid: %w", e)
	}
	if _, _, e := unix.RawSyscall(unix.SYS_SETRESUID, uintptr(uid), uintptr(uid), uintptr(uid)); e != 0 {
		return fmt.Errorf("setuid: %w", e)
	}
	keep := keptCaps
	if uid != 0 {
		keep = 0
	}
	if err := setThreadCaps(keep); err != nil {
		return err
	}
	if err := applySeccomp(); err != nil {
		return err
	}
	return fmt.Errorf("exec %s: %w", cfg.Args[0], syscall.Exec(bin, cfg.Args, env))
}

func envValue(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, _ := strings.Cut(env[i], "="); k == key {
			return v
		}
	}
	return ""
}

func lookPath(name, pathEnv string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	if pathEnv == "" {
		pathEnv = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	for _, d := range strings.Split(pathEnv, ":") {
		p := path.Join("/", d, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("command %q was not found in the container", name)
}

// lookupUser understands "", "uid", "name", and either with ":group". It runs
// after pivot_root, so it reads the container's own files.
func lookupUser(spec string) (uid, gid int, home string, err error) {
	home = "/root"
	user, group, hasGroup := strings.Cut(spec, ":")
	if user != "" && user != "0" && user != "root" {
		home = "/"
		n, convErr := strconv.Atoi(user)
		f := findEntry("/etc/passwd", func(f []string) bool { return f[0] == user || convErr == nil && f[2] == user })
		switch {
		case len(f) >= 6:
			uid, _ = strconv.Atoi(f[2])
			gid, _ = strconv.Atoi(f[3])
			home = f[5]
		case convErr == nil:
			uid = n
		default:
			return 0, 0, "", fmt.Errorf("user %q does not exist in the image", user)
		}
	}
	if hasGroup && group != "" {
		n, convErr := strconv.Atoi(group)
		if convErr != nil {
			f := findEntry("/etc/group", func(f []string) bool { return f[0] == group })
			if f == nil {
				return 0, 0, "", fmt.Errorf("group %q does not exist in the image", group)
			}
			n, _ = strconv.Atoi(f[2])
		}
		gid = n
	}
	if uid < 0 || uid >= IDCount || gid < 0 || gid >= IDCount {
		return 0, 0, "", fmt.Errorf("user %q is outside the container's id range", spec)
	}
	return uid, gid, home, nil
}

func findEntry(file string, match func([]string) bool) []string {
	f, err := os.Open(file)
	if err != nil {
		return nil
	}
	defer f.Close()
	for sc := bufio.NewScanner(f); sc.Scan(); {
		if e := strings.Split(sc.Text(), ":"); len(e) >= 3 && match(e) {
			return e
		}
	}
	return nil
}
