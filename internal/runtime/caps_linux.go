package runtime

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// keptCaps is what package managers and web servers need to run as container
// root. Every capability only applies inside the container's user namespace.
var keptCaps = capMask(unix.CAP_CHOWN, unix.CAP_DAC_OVERRIDE, unix.CAP_FOWNER, unix.CAP_FSETID,
	unix.CAP_KILL, unix.CAP_SETGID, unix.CAP_SETUID, unix.CAP_SETPCAP, unix.CAP_NET_BIND_SERVICE)

func capMask(caps ...uint) (m uint64) {
	for _, c := range caps {
		m |= 1 << c
	}
	return m
}

type capHeader struct {
	version uint32
	pid     int32
}
type capData [2]struct{ effective, permitted, inheritable uint32 }

func capArgs(mask uint64) (*capHeader, *capData) {
	h := &capHeader{version: unix.LINUX_CAPABILITY_VERSION_3}
	var d capData
	for i := range d {
		w := uint32(mask >> (32 * i))
		d[i].effective, d[i].permitted = w, w
	}
	return h, &d
}

// dropBounding removes capabilities that execve could otherwise hand back.
func dropBounding(keep uint64) error {
	for c := uintptr(0); c < 64; c++ {
		if keep&(1<<c) != 0 {
			continue
		}
		if err := unix.Prctl(unix.PR_CAPBSET_DROP, c, 0, 0, 0); err != nil {
			if err == unix.EINVAL { // past the kernel's last capability
				return nil
			}
			return fmt.Errorf("drop capability %d: %w", c, err)
		}
	}
	return nil
}

// setThreadCaps changes only the calling OS thread.
func setThreadCaps(mask uint64) error {
	h, d := capArgs(mask)
	if _, _, e := unix.RawSyscall(unix.SYS_CAPSET, uintptr(unsafe.Pointer(h)), uintptr(unsafe.Pointer(d)), 0); e != 0 {
		return fmt.Errorf("capset: %w", e)
	}
	return nil
}

// setProcessCaps changes every thread. The Go runtime refuses this in cgo
// binaries, which is one reason releases are built with CGO_ENABLED=0.
func setProcessCaps(mask uint64) error {
	h, d := capArgs(mask)
	if _, _, e := syscall.AllThreadsSyscall(unix.SYS_CAPSET, uintptr(unsafe.Pointer(h)), uintptr(unsafe.Pointer(d)), 0); e != 0 {
		return fmt.Errorf("capset on all threads: %w", e)
	}
	return nil
}
