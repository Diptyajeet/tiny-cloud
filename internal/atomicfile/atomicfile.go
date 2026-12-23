// Package atomicfile replaces files so that a reader, or a crash, only ever
// sees the complete old or the complete new content.
package atomicfile

import (
	"errors"
	"os"
	"path/filepath"
)

// Write replaces name with b.
func Write(name string, b []byte, mode os.FileMode) error {
	tmp := name + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return Rename(tmp, name)
}

// Rename moves a file that has already been synced and records the new name
// durably. Not every platform can sync a directory, so that part is best effort.
func Rename(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(to)); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}
