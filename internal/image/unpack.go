package image

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Limits protect against archives that expand without end.
type Limits struct {
	Bytes int64
	Files int
}

// UnpackOptions controls how an archive becomes a directory.
type UnpackOptions struct {
	Prefix    string // directory inside dst that receives the entries
	Shift     int    // added to every uid and gid; -1 leaves ownership alone
	Whiteouts bool   // translate OCI whiteout files for overlayfs
	Limits    Limits
}

var errUnsafe = errors.New("unsafe archive")

const idCount = 65536

// Unpack extracts a tar stream below dst. Every filesystem operation goes
// through os.Root, which refuses to leave dst even when a component is a
// symlink; the explicit checks give clear errors and reject hostile archives
// instead of silently repairing them.
func Unpack(r io.Reader, dst string, o UnpackOptions) error {
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer root.Close()
	u := &unpacker{root: root, o: o}
	if o.Prefix != "" {
		if err := u.parents(path.Join(o.Prefix, "x")); err != nil {
			return err
		}
	}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			// Read what follows the end marker so digests cover everything.
			_, err := io.Copy(io.Discard, r)
			return err
		}
		if err != nil {
			return fmt.Errorf("read archive: %w", err)
		}
		if u.files++; o.Limits.Files > 0 && u.files > o.Limits.Files {
			return fmt.Errorf("%w: more than %d files", errUnsafe, o.Limits.Files)
		}
		if err := u.entry(h, tr); err != nil {
			return fmt.Errorf("unpack %.200q: %w", h.Name, err)
		}
	}
}

type unpacker struct {
	root  *os.Root
	o     UnpackOptions
	files int
	bytes int64
}

// cleanName accepts only relative names without "..".
func cleanName(name string) (string, error) {
	if name == "" || strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\x00") {
		return "", fmt.Errorf("%w: absolute or empty path", errUnsafe)
	}
	for _, p := range strings.Split(name, "/") {
		if p == ".." {
			return "", fmt.Errorf("%w: path traversal", errUnsafe)
		}
	}
	c := path.Clean(name)
	if !filepath.IsLocal(filepath.FromSlash(c)) { // also catches Windows device names
		return "", fmt.Errorf("%w: path leaves the archive", errUnsafe)
	}
	return c, nil
}

// checkSymlink rejects relative targets that climb above the root. Absolute
// targets are normal in images and only have meaning inside the container.
func checkSymlink(name, target string) error {
	if target == "" || strings.ContainsRune(target, 0) {
		return fmt.Errorf("%w: invalid link target", errUnsafe)
	}
	if strings.HasPrefix(target, "/") {
		return nil
	}
	depth := strings.Count(path.Dir(name), "/") + 1
	if path.Dir(name) == "." {
		depth = 0
	}
	for _, p := range strings.Split(target, "/") {
		switch p {
		case "", ".":
		case "..":
			if depth--; depth < 0 {
				return fmt.Errorf("%w: link target %.100q leaves the root", errUnsafe, target)
			}
		default:
			depth++
		}
	}
	return nil
}

func (u *unpacker) entry(h *tar.Header, r io.Reader) error {
	name, err := cleanName(h.Name)
	if err != nil {
		return err
	}
	name = path.Join(u.o.Prefix, name)
	if u.o.Shift >= 0 && (h.Uid < 0 || h.Uid >= idCount || h.Gid < 0 || h.Gid >= idCount) {
		return fmt.Errorf("%w: owner %d:%d is out of range", errUnsafe, h.Uid, h.Gid)
	}
	mode := fs.FileMode(h.Mode & 0o777)
	if h.Mode&0o4000 != 0 {
		mode |= fs.ModeSetuid
	}
	if h.Mode&0o2000 != 0 {
		mode |= fs.ModeSetgid
	}
	if h.Mode&0o1000 != 0 {
		mode |= fs.ModeSticky
	}
	base := path.Base(name)
	if u.o.Whiteouts && strings.HasPrefix(base, ".wh.") {
		return u.whiteout(name, strings.TrimPrefix(base, ".wh."))
	}
	if h.Typeflag == tar.TypeDir {
		if err := u.parents(name); err != nil {
			return err
		}
		if st, err := u.root.Lstat(name); err != nil || !st.IsDir() {
			if err == nil {
				if err := u.root.Remove(name); err != nil {
					return err
				}
			}
			if err := u.root.Mkdir(name, 0o755); err != nil {
				return err
			}
		}
		if err := u.own(name, h); err != nil {
			return err
		}
		return u.root.Chmod(name, mode)
	}
	if name == "." || name == u.o.Prefix {
		return fmt.Errorf("%w: the root must be a directory", errUnsafe)
	}
	switch h.Typeflag {
	case tar.TypeReg, tar.TypeLink, tar.TypeSymlink, tar.TypeFifo:
	case tar.TypeChar, tar.TypeBlock:
		return nil // a user namespace could not open the device anyway
	case tar.TypeXGlobalHeader:
		return nil
	default:
		return fmt.Errorf("%w: entry type %q", errUnsafe, h.Typeflag)
	}
	if err := u.parents(name); err != nil {
		return err
	}
	// Never write through something that already exists: it could be a
	// symlink, or a hard link to a file that was unpacked earlier.
	if err := u.root.RemoveAll(name); err != nil {
		return err
	}
	switch h.Typeflag {
	case tar.TypeSymlink:
		if err := checkSymlink(name, h.Linkname); err != nil {
			return err
		}
		if err := u.root.Symlink(h.Linkname, name); err != nil {
			return err
		}
		return u.own(name, h)
	case tar.TypeLink:
		old, err := cleanName(h.Linkname)
		if err != nil {
			return err
		}
		return u.root.Link(path.Join(u.o.Prefix, old), name)
	case tar.TypeFifo:
		if err := mkfifo(u.root, name); err != nil {
			return err
		}
	default:
		f, err := u.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		left := u.o.Limits.Bytes - u.bytes
		if u.o.Limits.Bytes <= 0 {
			left = 1 << 62
		}
		n, err := io.Copy(f, io.LimitReader(r, left+1))
		u.bytes += n
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		if n > left {
			return fmt.Errorf("%w: larger than %d bytes unpacked", errUnsafe, u.o.Limits.Bytes)
		}
	}
	if err := u.own(name, h); err != nil { // chown clears setuid, so it goes first
		return err
	}
	if err := u.root.Chmod(name, mode); err != nil {
		return err
	}
	if h.ModTime.Unix() > 0 {
		return u.root.Chtimes(name, h.ModTime, h.ModTime)
	}
	return nil
}

func (u *unpacker) own(name string, h *tar.Header) error {
	if u.o.Shift < 0 {
		return nil
	}
	return u.root.Lchown(name, h.Uid+u.o.Shift, h.Gid+u.o.Shift)
}

// parents creates missing directories above name, owned by container root.
func (u *unpacker) parents(name string) error {
	dir := path.Dir(name)
	if dir == "." {
		return nil
	}
	if st, err := u.root.Stat(dir); err == nil {
		if !st.IsDir() {
			return fmt.Errorf("%w: parent is not a directory", errUnsafe)
		}
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %w", errUnsafe, err)
	}
	if err := u.parents(dir); err != nil {
		return err
	}
	if err := u.root.Mkdir(dir, 0o755); err != nil {
		return err
	}
	return u.own(dir, &tar.Header{})
}

func (u *unpacker) whiteout(name, target string) error {
	if err := u.parents(name); err != nil {
		return err
	}
	dir := path.Dir(name)
	if target == ".wh..opq" {
		return setOpaque(u.root, dir)
	}
	if strings.HasPrefix(target, ".wh.") { // AUFS bookkeeping
		return nil
	}
	if target == "" || target == "." || target == ".." {
		return fmt.Errorf("%w: invalid whiteout", errUnsafe)
	}
	if err := u.root.RemoveAll(path.Join(dir, target)); err != nil {
		return err
	}
	return makeWhiteout(u.root, dir, target)
}
