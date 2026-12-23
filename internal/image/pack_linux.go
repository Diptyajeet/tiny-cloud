package image

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"
)

// Pack writes dir as a compressed archive and returns its digest. The content
// was produced by an untrusted build, so nothing is followed out of dir.
func Pack(w io.Writer, dir string, shift int, maxBytes int64) (Digest, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	h := sha256.New()
	zw, err := gzip.NewWriterLevel(io.MultiWriter(w, h), gzip.BestSpeed)
	if err != nil {
		return "", err
	}
	tw := tar.NewWriter(zw)
	var total int64
	err = fs.WalkDir(root.FS(), ".", func(name string, e fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		st, err := root.Lstat(name)
		if err != nil {
			return err
		}
		link := ""
		switch {
		case st.Mode()&fs.ModeSymlink != 0:
			if link, err = root.Readlink(name); err != nil {
				return err
			}
			if checkSymlink(name, link) != nil {
				return fmt.Errorf("%s is a link that leaves the app directory", name)
			}
		case !st.Mode().IsRegular() && !st.IsDir():
			return nil // sockets, pipes
		}
		hd, err := tar.FileInfoHeader(st, link)
		if err != nil {
			return err
		}
		hd.Name = name
		if st.IsDir() {
			hd.Name += "/"
		}
		hd.Uname, hd.Gname = "", ""
		sys := st.Sys().(*syscall.Stat_t)
		if hd.Uid, hd.Gid = int(sys.Uid)-shift, int(sys.Gid)-shift; hd.Uid < 0 || hd.Gid < 0 {
			hd.Uid, hd.Gid = 0, 0
		}
		if err := tw.WriteHeader(hd); err != nil || !st.Mode().IsRegular() {
			return err
		}
		if total += st.Size(); total > maxBytes {
			return fmt.Errorf("build output is larger than %d MB", maxBytes>>20)
		}
		f, err := root.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.CopyN(tw, f, st.Size())
		return err
	})
	if err = errors.Join(err, tw.Close(), zw.Close()); err != nil {
		return "", err
	}
	return Digest("sha256:" + hex.EncodeToString(h.Sum(nil))), nil
}
