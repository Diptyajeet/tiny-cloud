//go:build !linux

package image

import (
	"errors"
	"os"
)

var errLinux = errors.New("only supported on Linux")

func makeWhiteout(*os.Root, string, string) error { return errLinux }
func setOpaque(*os.Root, string) error            { return errLinux }
func mkfifo(*os.Root, string) error               { return errLinux }
func syncDir(string) error                        { return nil }
