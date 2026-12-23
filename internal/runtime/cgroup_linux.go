package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const cgroupRoot = "/sys/fs/cgroup"

// cgroup is a cgroup v2 directory.
type cgroup string

// setupCgroupParent creates the parent of all containers and turns on the
// controllers whose limits the platform promises to enforce.
func setupCgroupParent(name string) (cgroup, error) {
	b, err := os.ReadFile(filepath.Join(cgroupRoot, "cgroup.controllers"))
	if err != nil {
		return "", fmt.Errorf("cgroup v2 is not mounted at %s: %w", cgroupRoot, err)
	}
	have := " " + strings.TrimSpace(string(b)) + " "
	for _, c := range []string{"memory", "cpu", "pids"} {
		if !strings.Contains(have, " "+c+" ") {
			return "", fmt.Errorf("cgroup controller %q is not available", c)
		}
	}
	const enable = "+memory +cpu +pids"
	if err := os.WriteFile(filepath.Join(cgroupRoot, "cgroup.subtree_control"), []byte(enable), 0); err != nil {
		return "", fmt.Errorf("enable cgroup controllers: %w", err)
	}
	p := filepath.Join(cgroupRoot, name)
	if err := os.Mkdir(p, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(p, "cgroup.subtree_control"), []byte(enable), 0); err != nil {
		return "", fmt.Errorf("delegate cgroup controllers: %w", err)
	}
	return cgroup(p), nil
}

func (c cgroup) child(id string) cgroup { return cgroup(filepath.Join(string(c), id)) }

func (c cgroup) write(file, value string) error {
	if err := os.WriteFile(filepath.Join(string(c), file), []byte(value), 0); err != nil {
		return fmt.Errorf("set %s: %w", file, err)
	}
	return nil
}

func (c cgroup) create(s *Spec) error {
	if err := os.Mkdir(string(c), 0o755); err != nil {
		return err
	}
	const period = 100000
	quota := max(int64(s.CPU*period), 1000)
	errs := []error{
		c.write("memory.max", strconv.FormatInt(s.Memory, 10)),
		// Kill the whole container on OOM instead of leaving it half alive.
		c.write("memory.oom.group", "1"),
		c.write("pids.max", strconv.FormatInt(s.Pids, 10)),
		c.write("cpu.max", fmt.Sprintf("%d %d", quota, period)),
	}
	// Absent when the kernel has no swap accounting, and then there is no
	// swap to escape into either.
	if _, err := os.Stat(filepath.Join(string(c), "memory.swap.max")); err == nil {
		errs = append(errs, c.write("memory.swap.max", "0"))
	}
	return errors.Join(errs...)
}

func (c cgroup) kill() error {
	err := os.WriteFile(filepath.Join(string(c), "cgroup.kill"), []byte("1"), 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// remove kills whatever is left and removes the directory. rmdir fails with
// EBUSY until the kernel has finished the exits, hence the polling.
func (c cgroup) remove(ctx context.Context) error {
	for {
		if err := c.kill(); err != nil {
			return err
		}
		err := os.Remove(string(c))
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("remove cgroup: %w", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (c cgroup) keyed(file, key string) int64 {
	b, _ := os.ReadFile(filepath.Join(string(c), file))
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == key {
			n, _ := strconv.ParseInt(f[1], 10, 64)
			return n
		}
	}
	return 0
}

func (c cgroup) number(file string) int64 {
	b, _ := os.ReadFile(filepath.Join(string(c), file))
	n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return n
}

func (c cgroup) oomKilled() bool { return c.keyed("memory.events", "oom_kill") > 0 }

func (c cgroup) stats() Stats {
	return Stats{
		MemoryBytes: c.number("memory.current"),
		CPUTime:     time.Duration(c.keyed("cpu.stat", "usage_usec")) * time.Microsecond,
		Pids:        c.number("pids.current"),
	}
}
