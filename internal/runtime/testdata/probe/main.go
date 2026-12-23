//go:build linux

// Command probe is the application used by the runtime tests. It inspects its
// own surroundings, or misbehaves on purpose.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

func try(name string, err error) {
	if err == nil {
		fmt.Println(name, "ALLOWED")
	} else {
		fmt.Println(name, "denied:", err)
	}
}

func main() {
	switch os.Args[1] {
	case "inspect":
		h, _ := os.Hostname()
		wd, _ := os.Getwd()
		fmt.Println("hostname", h)
		fmt.Println("pid", os.Getpid())
		fmt.Println("uid", os.Getuid(), "gid", os.Getgid())
		fmt.Println("cwd", wd)
		ents, _ := os.ReadDir("/proc")
		n := 0
		for _, e := range ents {
			if e.Name()[0] >= '0' && e.Name()[0] <= '9' {
				n++
			}
		}
		fmt.Println("visible processes", n)
		root, _ := os.ReadDir("/")
		var names []string
		for _, e := range root {
			names = append(names, e.Name())
		}
		fmt.Println("root", strings.Join(names, ","))
		for _, f := range []string{"/proc/self/status", "/proc/self/cgroup", "/proc/self/uid_map", "/proc/self/mountinfo"} {
			b, err := os.ReadFile(f)
			fmt.Printf("== %s %v\n%s", f, err, b)
		}
	case "attack":
		try("mount", syscall.Mount("tmpfs", "/tmp", "tmpfs", 0, ""))
		try("unshare", syscall.Unshare(syscall.CLONE_NEWUSER))
		_, _, e := syscall.RawSyscall(syscall.SYS_PTRACE, 0, 0, 0)
		try("ptrace", errno(e))
		_, _, e = syscall.RawSyscall(syscall.SYS_CLONE, syscall.CLONE_NEWUSER|uintptr(syscall.SIGCHLD), 0, 0)
		if e == 0 {
			fmt.Println("clone-newuser ALLOWED")
			os.Exit(0)
		}
		try("clone-newuser", errno(e))
		var b byte
		_, _, e = syscall.Syscall(syscall.SYS_IOCTL, 0, 0x5412, uintptr(unsafe.Pointer(&b)))
		try("tiocsti", errno(e))
		if e != syscall.EPERM {
			fmt.Println("tiocsti ALLOWED past the filter:", e)
		}
		for name, family := range map[string]int{"alg": 38, "vsock": 40, "packet": 17} {
			_, err := syscall.Socket(family, syscall.SOCK_STREAM, 0)
			try("socket "+name, err)
		}
		if fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0); err != nil {
			fmt.Println("ordinary sockets must work, not be ALLOWED only sometimes:", err)
		} else {
			syscall.Close(fd)
		}
		try("sethostname", syscall.Sethostname([]byte("x")))
		try("mknod", syscall.Mknod("/sda", syscall.S_IFBLK|0o600, 8<<8))
		for _, f := range []string{"/proc/sysrq-trigger", "/proc/sys/kernel/core_pattern", "/proc/1/mem"} {
			w, err := os.OpenFile(f, os.O_WRONLY, 0)
			if err == nil {
				w.Close()
			}
			try("write "+f, err)
		}
		for _, f := range []string{"/proc/kcore", "/proc/keys", "/proc/timer_list"} {
			b, err := os.ReadFile(f)
			if err == nil && len(b) == 0 {
				err = fmt.Errorf("masked")
			}
			try("read "+f, err)
		}
		_, err := os.ReadFile("/proc/1/environ")
		try("read /proc/1/environ", err)
		// Listing descriptor numbers is harmless; following one is not. The
		// links would lead to the host's binary and to init's pipes.
		_, err = os.Readlink("/proc/1/exe")
		try("follow /proc/1/exe", err)
		fds, _ := os.ReadDir("/proc/1/fd")
		err = os.ErrNotExist
		for _, fd := range fds {
			if _, err = os.Readlink("/proc/1/fd/" + fd.Name()); err == nil {
				break
			}
		}
		try("follow /proc/1/fd", err)
	case "env":
		for _, e := range os.Environ() {
			fmt.Println(e)
		}
	case "write":
		if err := os.WriteFile(os.Args[2], []byte(os.Args[3]), 0o644); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
	case "read":
		b, err := os.ReadFile(os.Args[2])
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		fmt.Println(string(b))
	case "memhog":
		var keep [][]byte
		for {
			b := make([]byte, 1<<20)
			for i := range b {
				b[i] = 1
			}
			keep = append(keep, b)
			_ = keep
		}
	case "forkbomb":
		var failed int
		for failed < 50 {
			c := exec.Command("/probe", "forkbomb")
			c.Stdout, c.Stderr = os.Stdout, os.Stderr
			if err := c.Start(); err != nil {
				failed++
				time.Sleep(time.Millisecond)
			}
		}
		fmt.Println("fork refused")
		time.Sleep(time.Hour)
	case "spin":
		for {
		}
	case "exit":
		var n int
		fmt.Sscan(os.Args[2], &n)
		os.Exit(n)
	case "orphan":
		// The middle process exits at once; init has to adopt and reap its child.
		if err := exec.Command("/probe", "orphan-middle").Run(); err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			ents, _ := os.ReadDir("/proc")
			n := 0
			for _, e := range ents {
				if e.Name()[0] >= '0' && e.Name()[0] <= '9' {
					n++
				}
			}
			if n == 2 {
				fmt.Println("reaped")
				return
			}
		}
		fmt.Println("zombie left behind")
		os.Exit(1)
	case "orphan-middle":
		if err := exec.Command("/probe", "exit", "0").Start(); err != nil {
			os.Exit(1)
		}
	case "graceful":
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGTERM)
		fmt.Println("ready")
		<-c
		fmt.Println("bye")
		os.Exit(7)
	case "stubborn":
		signal.Ignore(syscall.SIGTERM)
		fmt.Println("ready")
		time.Sleep(time.Hour)
	}
}

func errno(e syscall.Errno) error {
	if e == 0 {
		return nil
	}
	return e
}
