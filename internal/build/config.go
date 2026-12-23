// Package build understands app configuration, detects what kind of app a
// source tree holds and decides how to build and run it.
package build

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// ConfigFile is the optional configuration in an app's root directory.
const ConfigFile = "tcloud.yaml"

const maxConfigFile = 64 << 10

// Config is the content of tcloud.yaml.
type Config struct {
	Name      string     `yaml:"name" json:"name"`
	Build     string     `yaml:"build,omitempty" json:"build,omitempty"`
	Run       string     `yaml:"run,omitempty" json:"run,omitempty"`
	Port      int        `yaml:"port,omitempty" json:"port"`
	Replicas  int        `yaml:"replicas,omitempty" json:"replicas"`
	Memory    Bytes      `yaml:"memory,omitempty" json:"memory"`
	CPU       float64    `yaml:"cpu,omitempty" json:"cpu"`
	Health    string     `yaml:"health,omitempty" json:"health,omitempty"`
	Volumes   []Volume   `yaml:"volumes,omitempty" json:"volumes,omitempty"`
	Autoscale *Autoscale `yaml:"autoscale,omitempty" json:"autoscale,omitempty"`
}

// Volume is a directory that outlives releases.
type Volume struct {
	Name string `yaml:"name" json:"name"`
	Path string `yaml:"path" json:"path"`
}

// Autoscale adjusts the replica count between Min and Max. A target of zero is
// not considered.
type Autoscale struct {
	Min int     `yaml:"min" json:"min"`
	Max int     `yaml:"max" json:"max"`
	CPU float64 `yaml:"cpu,omitempty" json:"cpu,omitempty"` // percent of the cpu limit
	RPS float64 `yaml:"rps,omitempty" json:"rps,omitempty"` // requests per second and replica
}

// Bytes is a size written as 256MB or 1GB (powers of 1024).
type Bytes int64

var units = []struct {
	name string
	size int64
}{{"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}}

// ParseBytes reads a size with a unit.
func ParseBytes(s string) (Bytes, error) {
	t := strings.ToUpper(strings.TrimSpace(s))
	t = strings.NewReplacer("GIB", "GB", "MIB", "MB", "KIB", "KB").Replace(t)
	for _, u := range units {
		if n, ok := strings.CutSuffix(t, u.name); ok {
			f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
			if err != nil || !(f > 0) || f*float64(u.size) > 1<<50 {
				break
			}
			return Bytes(f * float64(u.size)), nil
		}
	}
	return 0, fmt.Errorf("invalid size %.40q, write for example 256MB", s)
}

func (b Bytes) String() string {
	for _, u := range units {
		if int64(b) >= u.size && int64(b)%u.size == 0 {
			return strconv.FormatInt(int64(b)/u.size, 10) + u.name
		}
	}
	return strconv.FormatFloat(float64(b)/(1<<20), 'f', 1, 64) + "MB"
}

// UnmarshalYAML implements yaml.Unmarshaler.
func (b *Bytes) UnmarshalYAML(n *yaml.Node) (err error) {
	*b, err = ParseBytes(n.Value)
	return err
}

// MarshalYAML implements yaml.Marshaler.
func (b Bytes) MarshalYAML() (any, error) { return b.String(), nil }

var (
	nameRE   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,38}[a-z0-9]$`)
	volumeRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}$`)
	healthRE = regexp.MustCompile(`^/[A-Za-z0-9/._~-]*$`)
)

// ValidName reports whether s can name an app. Names become host names,
// directories and container ids.
func ValidName(s string) bool { return nameRE.MatchString(s) }

// ParseConfig reads tcloud.yaml strictly: a misspelt key is an error instead of
// a setting that silently does nothing.
func ParseConfig(b []byte) (Config, error) {
	var c Config
	if len(b) > maxConfigFile {
		return c, errors.New("file is too large")
	}
	d := yaml.NewDecoder(bytes.NewReader(b))
	d.KnownFields(true)
	if err := d.Decode(&c); err != nil && err != io.EOF {
		return c, err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return c, errors.New("only one YAML document is allowed")
	}
	return c, nil
}

// Complete fills in defaults and validates.
func (c *Config) Complete() error {
	if c.Port == 0 {
		c.Port = 3000
	}
	if c.Replicas == 0 {
		c.Replicas = 1
	}
	if c.Memory == 0 {
		c.Memory = 256 << 20
	}
	if c.CPU == 0 {
		c.CPU = 0.5
	}
	return c.Validate()
}

// Validate reports the first problem in terms of the file's own keys.
func (c *Config) Validate() error {
	switch {
	case !ValidName(c.Name):
		return fmt.Errorf("name %.60q must be 2 to 40 characters: lower-case letters, digits and dashes, starting with a letter", c.Name)
	case c.Port < 1 || c.Port > 65535:
		return fmt.Errorf("port %d is out of range", c.Port)
	case c.Replicas < 0 || c.Replicas > 50:
		return errors.New("replicas must be between 1 and 50")
	case c.Memory < 16<<20:
		return errors.New("memory must be at least 16MB")
	case math.IsNaN(c.CPU) || c.CPU < 0.05 || c.CPU > 64:
		return errors.New("cpu must be between 0.05 and 64")
	case c.Health != "" && !healthRE.MatchString(c.Health):
		return fmt.Errorf("health %.60q must be a path such as /health", c.Health)
	case strings.ContainsRune(c.Build+c.Run, 0):
		return errors.New("commands must not contain NUL")
	}
	seen := map[string]bool{}
	for _, v := range c.Volumes {
		if !volumeRE.MatchString(v.Name) || seen[v.Name] {
			return fmt.Errorf("volume name %.60q is invalid or used twice", v.Name)
		}
		seen[v.Name] = true
		if !path.IsAbs(v.Path) || path.Clean(v.Path) != v.Path || strings.ContainsRune(v.Path, 0) {
			return fmt.Errorf("volume path %.60q must be a clean absolute path", v.Path)
		}
		for _, r := range []string{"/", "/proc", "/dev", "/sys", "/etc", "/app"} {
			if v.Path == r || r != "/" && r != "/app" && strings.HasPrefix(v.Path, r+"/") {
				return fmt.Errorf("a volume cannot be mounted at %s", v.Path)
			}
		}
	}
	if len(c.Volumes) > 0 && (c.Replicas > 1 || c.Autoscale != nil) {
		return errors.New("an app with volumes can only have 1 replica, because its data lives on one machine")
	}
	if a := c.Autoscale; a != nil {
		if a.Min < 1 || a.Max < a.Min || a.Max > 50 {
			return errors.New("autoscale needs 1 <= min <= max <= 50")
		}
		if !(a.CPU >= 0 && a.CPU <= 100) || !(a.RPS >= 0) || a.CPU == 0 && a.RPS == 0 {
			return errors.New("autoscale needs a cpu target (percent) or an rps target")
		}
	}
	return nil
}

// Marshal writes the configuration as YAML.
func (c Config) Marshal() ([]byte, error) { return yaml.Marshal(c) }
