package build

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Plan says how to turn a source tree into a running app.
type Plan struct {
	Kind       string   `json:"kind"`
	BuildImage string   `json:"build_image,omitempty"`
	Build      string   `json:"build,omitempty"` // shell command, empty when there is nothing to build
	BuildEnv   []string `json:"build_env,omitempty"`
	RunImage   string   `json:"run_image"`
	Run        []string `json:"run"`
	RunEnv     []string `json:"run_env,omitempty"`
}

// AppDir is where the source and the build output live in the container.
const AppDir = "/app"

const (
	goImage     = "golang:1.27-alpine"
	nodeImage   = "node:24-alpine"
	pythonImage = "python:3.14-alpine"
	webImage    = "busybox:stable-musl"
	baseImage   = "alpine:3.22"
)

// Source gives access to the root directory of an app.
type Source interface {
	Files() ([]string, error) // names in the root directory
	Read(name string) ([]byte, error)
}

// Detect reads the configuration, or works it out from the files present.
// fallback names the app when the configuration does not.
func Detect(src Source, fallback string) (Config, Plan, error) {
	var c Config
	files, err := src.Files()
	if err != nil {
		return c, Plan{}, err
	}
	has := func(n string) bool { return slices.Contains(files, n) }
	if has(ConfigFile) {
		b, err := src.Read(ConfigFile)
		if err != nil {
			return c, Plan{}, err
		}
		if c, err = ParseConfig(b); err != nil {
			return c, Plan{}, fmt.Errorf("%s: %w", ConfigFile, err)
		}
	}
	if c.Name == "" {
		c.Name = fallback
	}
	if err := c.Complete(); err != nil {
		return c, Plan{}, fmt.Errorf("%s: %w", ConfigFile, err)
	}
	p, err := detectKind(src, has, &c)
	if err != nil {
		return c, Plan{}, err
	}
	if c.Build != "" {
		p.Build = c.Build
		if p.BuildImage == "" {
			p.BuildImage = p.RunImage
		}
	}
	if c.Run != "" {
		p.Run = Command(c.Run)
	}
	if len(p.Run) == 0 {
		return c, Plan{}, fmt.Errorf("could not tell how to start this %s app: add \"run: <command>\" to %s", p.Kind, ConfigFile)
	}
	return c, p, nil
}

func detectKind(src Source, has func(string) bool, c *Config) (Plan, error) {
	switch {
	case has("go.mod"):
		return Plan{Kind: "Go", BuildImage: goImage, RunImage: baseImage,
			Build:    "go build -trimpath -o .tcloud/app .",
			BuildEnv: []string{"CGO_ENABLED=0", "GOCACHE=/cache/go-build", "GOMODCACHE=/cache/go-mod", "GOFLAGS=-buildvcs=false"},
			Run:      []string{AppDir + "/.tcloud/app"}}, nil
	case has("package.json"):
		p := Plan{Kind: "Node.js", BuildImage: nodeImage, RunImage: nodeImage,
			BuildEnv: []string{"npm_config_cache=/cache/npm", "npm_config_update_notifier=false", "npm_config_fund=false"},
			RunEnv:   []string{"NODE_ENV=production", "npm_config_update_notifier=false"}}
		b, err := src.Read("package.json")
		if err != nil {
			return p, err
		}
		var pkg struct {
			Main    string            `json:"main"`
			Scripts map[string]string `json:"scripts"`
		}
		if err := json.Unmarshal(b, &pkg); err != nil {
			return p, fmt.Errorf("package.json: %w", err)
		}
		p.Build = "npm install"
		if has("package-lock.json") {
			p.Build = "npm ci"
		}
		if pkg.Scripts["build"] != "" {
			p.Build += " && npm run build"
		}
		switch {
		case pkg.Scripts["start"] != "":
			p.Run = []string{"npm", "start"}
		case pkg.Main != "" && !strings.HasPrefix(pkg.Main, "-"):
			p.Run = []string{"node", pkg.Main}
		case has("server.js"):
			p.Run = []string{"node", "server.js"}
		case has("index.js"):
			p.Run = []string{"node", "index.js"}
		}
		return p, nil
	case has("requirements.txt"), has("main.py"), has("app.py"):
		p := Plan{Kind: "Python", RunImage: pythonImage,
			RunEnv: []string{"PYTHONUNBUFFERED=1", "PYTHONPATH=" + AppDir + "/.tcloud/py"}}
		if has("requirements.txt") {
			p.BuildImage = pythonImage
			p.Build = "pip install --disable-pip-version-check --root-user-action=ignore --target .tcloud/py -r requirements.txt"
			p.BuildEnv = []string{"PIP_CACHE_DIR=/cache/pip"}
		}
		for _, f := range []string{"main.py", "app.py"} {
			if has(f) {
				p.Run = []string{"python", f}
				break
			}
		}
		return p, nil
	case has("index.html"), has("public"):
		dir := AppDir
		if !has("index.html") {
			dir += "/public"
		}
		return Plan{Kind: "static site", RunImage: webImage,
			Run: []string{"httpd", "-f", "-p", strconv.Itoa(c.Port), "-h", dir}}, nil
	case c.Run != "":
		return Plan{Kind: "custom", RunImage: baseImage}, nil
	}
	return Plan{}, fmt.Errorf("could not detect the app type: expected go.mod, package.json, requirements.txt, main.py, app.py or index.html, or a \"run\" command in %s", ConfigFile)
}

// Command turns the configured command into arguments. Simple commands run
// directly, so signals reach the app; anything using shell syntax is given to
// the container's own shell as a single argument.
func Command(s string) []string {
	if s = strings.TrimSpace(s); s == "" {
		return nil
	}
	if first, _, _ := strings.Cut(s, " "); strings.ContainsAny(s, "|&;<>()$`\\\"'*?[]#~%{}\n!") || strings.Contains(first, "=") {
		return []string{"/bin/sh", "-c", s}
	}
	return strings.Fields(s)
}

// Describe summarises what was chosen, for the person who pushed.
func Describe(c Config, p Plan) []string {
	out := []string{fmt.Sprintf("App %q detected as %s", c.Name, p.Kind)}
	if p.Build != "" {
		out = append(out, fmt.Sprintf("Build: %s (in %s)", p.Build, p.BuildImage))
	}
	run := strings.Join(p.Run, " ")
	if len(p.Run) == 3 && p.Run[1] == "-c" {
		run = p.Run[2]
	}
	health := "TCP connection to port " + strconv.Itoa(c.Port)
	if c.Health != "" {
		health = "GET " + c.Health
	}
	return append(out, fmt.Sprintf("Run:   %s (in %s, port %d)", run, p.RunImage, c.Port),
		fmt.Sprintf("Size:  %d replica(s), %s memory, %g cpu, health check: %s", c.Replicas, c.Memory, c.CPU, health))
}
