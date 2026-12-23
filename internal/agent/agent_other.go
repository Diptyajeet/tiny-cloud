//go:build !linux

package agent

import (
	"context"
	"errors"
)

var errLinux = errors.New("the agent only runs on Linux")

// Run is not available on this system.
func Run(context.Context, Options) error { return errLinux }

// Cleanup is not available on this system.
func Cleanup(context.Context, Options) error { return errLinux }
