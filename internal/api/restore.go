package api

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/Diptyajeet/tiny-cloud/internal/image"
	"github.com/Diptyajeet/tiny-cloud/internal/secrets"
	"github.com/Diptyajeet/tiny-cloud/internal/store"
)

// Restore unpacks a backup into an empty data directory. It checks that the
// master key fits before it reports success.
func Restore(r io.Reader, dir, keyFile string) error {
	box, err := secrets.Load(keyFile)
	if err != nil {
		return fmt.Errorf("a backup is useless without its master key: %w", err)
	}
	if ents, err := os.ReadDir(dir); err == nil && len(ents) > 0 {
		return fmt.Errorf("%s is not empty; restore only writes to an empty directory", dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := image.Unpack(r, dir, image.UnpackOptions{Shift: -1}); err != nil {
		return err
	}
	db, err := store.Open(filepath.Join(dir, dbFile))
	if err != nil {
		return err
	}
	defer db.Close()
	all, err := db.List(store.Secrets, "")
	if err != nil {
		return err
	}
	for k, v := range all {
		if _, err := box.Open(k, v); err != nil {
			return err
		}
	}
	st, err := db.Load()
	if err != nil {
		return err
	}
	// Agents have seen higher numbers than the backup knows. Jump far ahead,
	// so they accept orders again and no container id is ever used twice.
	const jump = 1 << 32
	st.Meta.Version += jump
	st.Meta.NextID += jump
	st.Meta.RouteGen += jump
	for _, n := range []string{artifactDir, repoDir} {
		err = errors.Join(err, os.MkdirAll(filepath.Join(dir, n), 0o700))
	}
	return errors.Join(err, db.Save(st))
}
