package image

import (
	"os"
	"path"

	"golang.org/x/sys/unix"
)

// inDir runs f with a descriptor of a directory that os.Root has resolved.
func inDir(root *os.Root, dir string, f func(fd int) error) error {
	d, err := root.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return f(int(d.Fd()))
}

// overlayfs represents a deleted file as a 0:0 character device.
func makeWhiteout(root *os.Root, dir, name string) error {
	return inDir(root, dir, func(fd int) error { return unix.Mknodat(fd, name, unix.S_IFCHR, 0) })
}

func setOpaque(root *os.Root, dir string) error {
	return inDir(root, dir, func(fd int) error {
		return unix.Fsetxattr(fd, "trusted.overlay.opaque", []byte("y"), 0)
	})
}

func mkfifo(root *os.Root, name string) error {
	return inDir(root, path.Dir(name), func(fd int) error {
		return unix.Mknodat(fd, path.Base(name), unix.S_IFIFO|0o600, 0)
	})
}

// syncDir flushes the filesystem that holds dir.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return unix.Syncfs(int(f.Fd()))
}
