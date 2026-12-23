// Package runtime runs processes in isolated Linux containers.
//
// Three processes cooperate, all of them this same binary:
//
//	shim    one per container, outlives the agent; owns the mounts, cgroup,
//	        logs and exit status
//	init    PID 1 inside the container; builds the root filesystem, reaps
//	        zombies and forwards signals
//	exec    drops every privilege and then becomes the application
package runtime

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/network"
)

// Hidden sub-commands of the tcloud binary.
const (
	ShimCommand = "__shim"
	InitCommand = "__init"
	ExecCommand = "__exec"
)

// Container uid 0 is host uid IDBase. Every container shares this range; see
// docs/SECURITY.md for what that means.
const (
	IDBase  = 100000
	IDCount = 65536
)

var idRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// ValidID reports whether s can safely name a container, cgroup and directory.
func ValidID(s string) bool { return idRE.MatchString(s) }

// Mount binds a host directory or file into the container.
type Mount struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// Spec describes a container. SecretEnv is handed to the shim through a pipe
// and is never written to disk.
type Spec struct {
	ID        string            `json:"id"`
	Hostname  string            `json:"hostname"`
	Layers    []string          `json:"layers"` // absolute paths, top layer first
	Args      []string          `json:"args"`
	Env       []string          `json:"env"`
	SecretEnv []string          `json:"secret_env,omitempty"`
	Cwd       string            `json:"cwd"`
	User      string            `json:"user"`
	Mounts    []Mount           `json:"mounts,omitempty"`
	Memory    int64             `json:"memory"` // bytes
	CPU       float64           `json:"cpu"`    // cores
	Pids      int64             `json:"pids"`
	Endpoint  *network.Endpoint `json:"endpoint,omitempty"`
	DNS       []string          `json:"dns,omitempty"`
	LogSize   int64             `json:"log_size,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
}

// Validate checks everything that is later used in a path or a kernel file.
func (s *Spec) Validate() error {
	switch {
	case !ValidID(s.ID):
		return fmt.Errorf("invalid container id %q", s.ID)
	case len(s.Args) == 0:
		return errors.New("no command to run")
	case len(s.Layers) == 0:
		return errors.New("no root filesystem layers")
	case s.Memory < 4<<20:
		return errors.New("memory limit must be at least 4MB")
	case s.CPU < 0.01:
		return errors.New("cpu limit must be at least 0.01")
	case s.Pids < 2:
		return errors.New("process limit must be at least 2")
	}
	for _, l := range s.Layers {
		if !strings.HasPrefix(l, "/") || strings.ContainsAny(l, ":,\\") {
			return fmt.Errorf("invalid layer path %q", l)
		}
	}
	for _, m := range s.Mounts {
		if !path.IsAbs(m.Target) || path.Clean(m.Target) != m.Target || m.Target == "/" {
			return fmt.Errorf("invalid mount target %q", m.Target)
		}
	}
	for _, e := range append(append([]string{}, s.Env...), s.SecretEnv...) {
		if k, _, ok := strings.Cut(e, "="); !ok || k == "" || strings.ContainsRune(e, 0) {
			return errors.New("invalid environment entry")
		}
	}
	return nil
}

// Status is the lifecycle state of a container.
type Status string

const (
	Created Status = "created"
	Running Status = "running"
	Exited  Status = "exited"
)

// Info is what Inspect returns.
type Info struct {
	ID         string    `json:"id"`
	Status     Status    `json:"status"`
	Pid        int       `json:"pid,omitempty"` // init, in the host's PID namespace
	ExitCode   int       `json:"exit_code"`
	OOMKilled  bool      `json:"oom_killed,omitempty"`
	StartedAt  time.Time `json:"started_at,omitzero"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
	Spec       Spec      `json:"spec"` // without secrets
}

// Stats is a sample of kernel counters.
type Stats struct {
	MemoryBytes int64         `json:"memory_bytes"`
	CPUTime     time.Duration `json:"cpu_time"`
	Pids        int64         `json:"pids"`
}

var (
	ErrNotFound   = errors.New("container not found")
	ErrNotRunning = errors.New("container is not running")
)
