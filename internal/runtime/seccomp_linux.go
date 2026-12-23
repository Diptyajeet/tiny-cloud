package runtime

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Offsets into struct seccomp_data. Both supported architectures are little
// endian, so the low half of an argument comes first.
const (
	offNr   = 0
	offArch = 4
	offArg0 = 16
	offArg1 = 24
)

// Local, IPv4, IPv6 and netlink (which libc uses to list interfaces). Others,
// such as AF_ALG and AF_VSOCK, only add kernel code that can be attacked.
var socketFamilies = []uint32{unix.AF_UNIX, unix.AF_INET, unix.AF_INET6, unix.AF_NETLINK}

const nsFlags = unix.CLONE_NEWUSER | unix.CLONE_NEWNS | unix.CLONE_NEWPID | unix.CLONE_NEWNET |
	unix.CLONE_NEWUTS | unix.CLONE_NEWIPC | unix.CLONE_NEWCGROUP

// denied lists system calls no web application needs and which reach kernel
// code with a history of privilege-escalation bugs. They fail with EPERM.
var denied = append([]uint32{
	unix.SYS_ACCT, unix.SYS_ADD_KEY, unix.SYS_ADJTIMEX, unix.SYS_BPF, unix.SYS_CLOCK_ADJTIME,
	unix.SYS_CLOCK_SETTIME, unix.SYS_DELETE_MODULE, unix.SYS_FANOTIFY_INIT, unix.SYS_FINIT_MODULE,
	unix.SYS_FSCONFIG, unix.SYS_FSMOUNT, unix.SYS_FSOPEN, unix.SYS_FSPICK, unix.SYS_INIT_MODULE,
	unix.SYS_IO_URING_ENTER, unix.SYS_IO_URING_REGISTER, unix.SYS_IO_URING_SETUP, unix.SYS_KCMP,
	unix.SYS_KEXEC_LOAD, unix.SYS_KEYCTL, unix.SYS_LOOKUP_DCOOKIE, unix.SYS_MOUNT,
	unix.SYS_MOUNT_SETATTR, unix.SYS_MOVE_MOUNT, unix.SYS_MOVE_PAGES, unix.SYS_NAME_TO_HANDLE_AT,
	unix.SYS_NFSSERVCTL, unix.SYS_OPEN_BY_HANDLE_AT, unix.SYS_OPEN_TREE, unix.SYS_PERF_EVENT_OPEN,
	unix.SYS_PERSONALITY, unix.SYS_PIDFD_GETFD, unix.SYS_PIVOT_ROOT, unix.SYS_PROCESS_VM_READV,
	unix.SYS_PROCESS_VM_WRITEV, unix.SYS_PTRACE, unix.SYS_QUOTACTL, unix.SYS_REBOOT,
	unix.SYS_REQUEST_KEY, unix.SYS_SETDOMAINNAME, unix.SYS_SETHOSTNAME, unix.SYS_SETNS,
	unix.SYS_SETTIMEOFDAY, unix.SYS_SWAPOFF, unix.SYS_SWAPON, unix.SYS_SYSLOG, unix.SYS_UMOUNT2,
	unix.SYS_UNSHARE, unix.SYS_USERFAULTFD, unix.SYS_VHANGUP,
}, deniedArch...)

func stmt(code uint16, k uint32) unix.SockFilter { return unix.SockFilter{Code: code, K: k} }
func jump(code uint16, k uint32, t, f uint8) unix.SockFilter {
	return unix.SockFilter{Code: code, K: k, Jt: t, Jf: f}
}

// seccompProgram builds the BPF filter. It is a deny list; docs/SECURITY.md
// explains why an allow list would be stronger.
func seccompProgram() []unix.SockFilter {
	const (
		load = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		jeq  = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		jge  = unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K
		jset = unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K
		ret  = unix.BPF_RET | unix.BPF_K
	)
	eperm := stmt(ret, unix.SECCOMP_RET_ERRNO|uint32(unix.EPERM))
	enosys := stmt(ret, unix.SECCOMP_RET_ERRNO|uint32(unix.ENOSYS))
	p := []unix.SockFilter{
		// A foreign architecture has different syscall numbers: kill it.
		stmt(load, offArch),
		jump(jeq, auditArch, 1, 0),
		stmt(ret, unix.SECCOMP_RET_KILL_PROCESS),
		stmt(load, offNr),
		// The x32 ABI aliases x86-64 calls with bit 30 set.
		jump(jge, 0x40000000, 0, 1),
		stmt(ret, unix.SECCOMP_RET_KILL_PROCESS),
		// clone3 hides its flags behind a pointer BPF cannot follow. ENOSYS
		// makes libc fall back to clone, which can be checked.
		jump(jeq, unix.SYS_CLONE3, 0, 1),
		enosys,
		jump(jeq, unix.SYS_CLONE, 0, 4),
		stmt(load, offArg0),
		jump(jset, nsFlags, 0, 1),
		eperm,
		stmt(ret, unix.SECCOMP_RET_ALLOW),
		// TIOCSTI types into the controlling terminal; TIOCLINUX is similar.
		jump(jeq, unix.SYS_IOCTL, 0, 5),
		stmt(load, offArg1),
		jump(jeq, unix.TIOCSTI, 1, 0),
		jump(jeq, 0x541c, 0, 1),
		eperm,
		stmt(ret, unix.SECCOMP_RET_ALLOW),
	}
	n := uint8(len(socketFamilies))
	p = append(p, jump(jeq, unix.SYS_SOCKET, 0, n+3), stmt(load, offArg0))
	for i, f := range socketFamilies {
		p = append(p, jump(jeq, f, n-uint8(i), 0)) // to the last instruction below
	}
	p = append(p, stmt(ret, unix.SECCOMP_RET_ERRNO|uint32(unix.EAFNOSUPPORT)), stmt(ret, unix.SECCOMP_RET_ALLOW))
	for _, nr := range denied {
		p = append(p, jump(jeq, nr, 0, 1), eperm)
	}
	return append(p, stmt(ret, unix.SECCOMP_RET_ALLOW))
}

// applySeccomp sets no_new_privs and installs the filter on every thread.
func applySeccomp() error {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("no_new_privs: %w", err)
	}
	f := seccompProgram()
	prog := unix.SockFprog{Len: uint16(len(f)), Filter: &f[0]}
	r, _, e := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER,
		unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&prog)))
	if e != 0 {
		return fmt.Errorf("seccomp: %w", e)
	}
	if r != 0 {
		return fmt.Errorf("seccomp: thread %d could not be synchronised", r)
	}
	return nil
}
