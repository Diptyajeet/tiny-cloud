// Package e2e starts the real program as separate processes, the way systemd
// would, and uses it through the CLI, git and the proxy.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/api"
	"github.com/Diptyajeet/tiny-cloud/internal/testutil"
)

const mirror = "mirror.gcr.io" // avoids Docker Hub's rate limit on shared CI machines

// commandLimit ends a hanging command, so that its output and the logs of all
// processes are shown instead of a stack dump.
const commandLimit = 150 * time.Second

var clusters atomic.Int32

// binaries are built once per test process.
var binaries = sync.OnceValues(func() ([3]string, error) {
	d, err := os.MkdirTemp(os.Getenv("TCLOUD_TEST_DATA"), "tcloud-bin-")
	if err != nil {
		return [3]string{}, err
	}
	const main = "github.com/Diptyajeet/tiny-cloud/cmd/tcloud"
	out := [3]string{filepath.Join(d, "tcloud"), filepath.Join(d, "app"), filepath.Join(d, "shim")}
	for i, pkg := range []string{main, "./testdata/app", main} {
		c := exec.Command("go", "build", "-o", out[i], pkg)
		c.Env = append(os.Environ(), "CGO_ENABLED=0")
		if i == 0 && os.Getenv("TCLOUD_TEST_RACE") == "1" {
			// The daemons run under the race detector. The race detector needs
			// cgo, which containers cannot use, so those get the normal binary.
			c.Args = append([]string{"go", "build", "-race"}, c.Args[2:]...)
			c.Env = append(os.Environ(), "CGO_ENABLED=1")
		}
		if b, err := c.CombinedOutput(); err != nil {
			return out, fmt.Errorf("%w: %s", err, b)
		}
	}
	return out, os.Chmod(d, 0o755)
})

func TestMain(m *testing.M) {
	code := m.Run()
	if os.Getenv("TCLOUD_PRIVILEGED") == "1" {
		if b, err := binaries(); err == nil {
			_ = os.RemoveAll(filepath.Dir(b[0]))
		}
	}
	os.Exit(code)
}

type proc struct {
	t    *testing.T
	name string
	args []string
	log  string
	cmd  *exec.Cmd
	done chan struct{}
}

func (p *proc) start() {
	p.t.Helper()
	f, err := os.OpenFile(p.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		p.t.Fatal(err)
	}
	defer f.Close()
	p.cmd = exec.Command(p.args[0], p.args[1:]...)
	p.cmd.Stdout, p.cmd.Stderr = f, f
	if err := p.cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
	done := make(chan struct{})
	p.done = done
	go func() { _ = p.cmd.Wait(); close(done) }()
}

func (p *proc) signal(s syscall.Signal) {
	p.t.Helper()
	_ = p.cmd.Process.Signal(s)
	select {
	case <-p.done:
	case <-time.After(40 * time.Second):
		_ = p.cmd.Process.Kill()
		p.t.Errorf("%s did not stop after %v", p.name, s)
	}
}

func (p *proc) output() string { b, _ := os.ReadFile(p.log); return string(b) }

type cluster struct {
	t                     *testing.T
	n                     int32
	single                bool
	dir, bin, app, shim   string
	key, api              string
	http, https           string
	agentAddr             string
	server, proxy         *proc
	agents                []*proc
	agentArgs, serverArgs []string
	client                *http.Client
}

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// newCluster starts a control plane, a proxy and agents, and logs the CLI in.
// The first agent of a single-machine cluster is direct; others use tunnels.
func newCluster(t *testing.T, agents int, serverArgs ...string) *cluster {
	testutil.Privileged(t)
	t.Parallel()
	b, err := binaries()
	if err != nil {
		t.Fatal(err)
	}
	c := &cluster{t: t, n: clusters.Add(1), dir: testutil.DataDir(t), bin: b[0], app: b[1], shim: b[2], http: freeAddr(t), https: freeAddr(t),
		api: freeAddr(t), agentAddr: freeAddr(t), serverArgs: serverArgs}
	c.single = agents == 1
	c.key = filepath.Join(c.dir, "etc", "master.key")
	c.client = &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 64,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", c.http)
		}}}
	if err := os.MkdirAll(filepath.Join(c.dir, "etc"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.cleanup)
	c.server = c.proc("server", append([]string{"server", "--data", c.path("server"), "--key-file", c.key, "--api-addr", c.api,
		"--agent-addr", c.agentAddr, "--proxy-dir", c.path("proxy"), "--public-url", "http://{app}.localhost", "--build-memory", "600MB", "--build-cpu", "4"}, serverArgs...)...)
	c.server.start()
	testutil.Eventually(t, 20*time.Second, "control plane", func() bool { _, err := net.Dial("tcp", c.api); return err == nil })
	c.proxy = c.proc("proxy", "proxy", "--dir", c.path("proxy"), "--http", c.http, "--https", c.https)
	c.proxy.start()
	c.cli("login", "http://"+c.api, "--token-file", c.path("server", "admin.token"))
	for range agents {
		c.addAgent(agents == 1)
	}
	return c
}

func (c *cluster) path(p ...string) string {
	return filepath.Join(append([]string{c.dir}, p...)...)
}

func (c *cluster) proc(name string, args ...string) *proc {
	return &proc{t: c.t, name: name, args: append([]string{c.bin}, args...), log: c.path(name + ".log")}
}

func (c *cluster) agentFlags(i int) []string {
	memory := "1GB"
	if c.single {
		memory = "2500MB" // room for several builds at once
	}
	return []string{"--name", fmt.Sprintf("node-%d", i), "--data", c.path(fmt.Sprintf("agent%d", i)), "--server", c.agentAddr,
		"--bridge", fmt.Sprintf("tce%d-%d", c.n, i), "--subnet", fmt.Sprintf("10.%d.%d.0/24", 200+c.n, i),
		"--cgroup", fmt.Sprintf("tctest-e%d-%d", c.n, i), "--memory", memory, "--cpu", "8", "--mirror", mirror, "--shim", c.shim}
}

func (c *cluster) addAgent(direct bool) *proc {
	c.t.Helper()
	i := len(c.agents)
	tok := c.path(fmt.Sprintf("join%d", i))
	var j api.JoinToken
	c.json(&j, "nodes", "token", "--json")
	if err := os.WriteFile(tok, []byte(j.Token), 0o600); err != nil {
		c.t.Fatal(err)
	}
	args := append([]string{"agent", "--token-file", tok, "--listen", freeAddr(c.t)}, c.agentFlags(i)...)
	if direct {
		args = append(args, "--direct")
	}
	p := c.proc(fmt.Sprintf("agent%d", i), args...)
	c.agents = append(c.agents, p)
	p.start()
	c.eventually(30*time.Second, "agent to report", func() bool {
		var ns []api.Node
		c.json(&ns, "nodes", "--json")
		return len(ns) > i && ns[i].Online && ns[i].Memory > 0
	})
	return p
}

// cleanup stops everything and proves that nothing is left.
func (c *cluster) cleanup() {
	t := c.t
	for i, p := range append([]*proc{c.server, c.proxy}, c.agents...) {
		if p == nil || p.cmd == nil {
			continue
		}
		p.signal(syscall.SIGTERM)
		if o := p.output(); t.Failed() || testing.Verbose() || strings.Contains(o, "panic:") || strings.Contains(o, "DATA RACE") {
			t.Logf("--- %s\n%s", p.name, tail(o, 200))
			if strings.Contains(o, "panic:") || strings.Contains(o, "DATA RACE") {
				t.Errorf("%s misbehaved", p.name)
			}
		}
		_ = i
	}
	for i := range c.agents {
		out, err := exec.Command(c.bin, append([]string{"agent", "cleanup"}, c.agentFlags(i)...)...).CombinedOutput()
		if err != nil {
			t.Errorf("agent cleanup: %v\n%s", err, out)
		}
	}
	for what, left := range map[string]string{
		"interfaces": grep(sh("ls", "/sys/class/net"), fmt.Sprintf("tce%d-", c.n)),
		"cgroups":    grep(sh("ls", "/sys/fs/cgroup"), fmt.Sprintf("tctest-e%d-", c.n)),
		"firewall":   grep(sh("nft", "list", "tables"), fmt.Sprintf("tce%d_", c.n)),
		"mounts":     grep(sh("cat", "/proc/mounts"), c.dir),
		"processes":  grep(sh("ps", "-eo", "pid,args"), c.dir),
	} {
		if left != "" {
			t.Errorf("left behind %s:\n%s", what, left)
		}
	}
}

func sh(name string, args ...string) string {
	b, _ := exec.Command(name, args...).Output()
	return string(b)
}

func grep(s, sub string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

func tail(s string, n int) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	return strings.Join(l[max(0, len(l)-n):], "\n")
}

func (c *cluster) eventually(d time.Duration, what string, ok func() bool) {
	c.t.Helper()
	testutil.Eventually(c.t, d, what, ok)
}

func (c *cluster) env() []string {
	return append(os.Environ(), "TCLOUD_CONFIG="+c.path("login.json"), "HOME="+c.dir, "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@localhost",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@localhost", "GIT_CONFIG_NOSYSTEM=1")
}

// run runs a command in dir and returns its combined output.
func (c *cluster) run(dir, stdin, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandLimit)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = time.Second // children of git may keep the pipe open
	cmd.Dir, cmd.Env, cmd.Stdin = dir, c.env(), strings.NewReader(stdin)
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	err := cmd.Run()
	if ctx.Err() != nil {
		err = fmt.Errorf("no result after %v: %w", commandLimit, err)
	}
	return b.String(), err
}

func (c *cluster) cli(args ...string) string {
	c.t.Helper()
	out, err := c.run(c.dir, "", c.bin, args...)
	if err != nil {
		c.t.Fatalf("tcloud %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (c *cluster) json(v any, args ...string) {
	c.t.Helper()
	cmd := exec.Command(c.bin, args...)
	cmd.Env, cmd.Dir = c.env(), c.dir
	b, err := cmd.Output()
	if err == nil {
		err = json.Unmarshal(b, v)
	}
	if err != nil {
		c.t.Fatalf("tcloud %v: %v %s", args, err, b)
	}
}

func (c *cluster) status(app string) (a api.App) {
	c.t.Helper()
	c.json(&a, "status", app, "--json")
	return a
}

// settled waits until exactly the wanted replicas exist and are healthy.
func (c *cluster) settled(app string) (a api.App) {
	c.t.Helper()
	c.eventually(60*time.Second, app+" to settle", func() bool {
		a = c.status(app)
		return a.Rolling == 0 && len(a.Instances) == a.Replicas && a.Healthy == a.Replicas
	})
	return a
}

// answers waits until the proxy, which hears of changes a moment later than
// the CLI, gets the expected answer.
func (c *cluster) answers(app, path, want string) {
	c.t.Helper()
	c.eventually(10*time.Second, app+path+" to answer "+want, func() bool {
		code, b, _ := c.request("GET", app, path, "")
		return code == 200 && b == want
	})
}

// project makes a git repository with the test app in it.
func (c *cluster) project(name, extra string) string {
	c.t.Helper()
	d := c.path("src-" + name)
	c.must(os.MkdirAll(d, 0o755))
	b, err := os.ReadFile(c.app)
	c.must(err)
	c.must(os.WriteFile(filepath.Join(d, "app"), b, 0o755))
	c.must(os.WriteFile(filepath.Join(d, "tcloud.yaml"),
		[]byte("name: "+name+"\nrun: ./app\nport: 3000\nmemory: 64MB\ncpu: 0.5\nhealth: /health\n"+extra), 0o644))
	c.git(d, "init", "-q", "-b", "main")
	return d
}

func (c *cluster) must(err error) {
	c.t.Helper()
	if err != nil {
		c.t.Fatal(err)
	}
}

func (c *cluster) git(dir string, args ...string) {
	c.t.Helper()
	if out, err := c.run(dir, "", "git", args...); err != nil {
		c.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func (c *cluster) commit(dir, version string) {
	c.t.Helper()
	c.must(os.WriteFile(filepath.Join(dir, "version"), []byte(version), 0o644))
	c.git(dir, "add", "-A")
	c.git(dir, "commit", "-q", "--allow-empty", "-m", version)
}

// release commits a version and deploys it.
func (c *cluster) release(dir, version string) (string, error) {
	c.t.Helper()
	c.commit(dir, version)
	return c.run(dir, "", c.bin, "deploy")
}

func (c *cluster) mustRelease(dir, version string) {
	c.t.Helper()
	if out, err := c.release(dir, version); err != nil {
		c.t.Fatalf("deploy %s: %v\n%s", version, err, out)
	}
}

func (c *cluster) request(method, app, path, body string) (int, string, error) {
	req, err := http.NewRequest(method, "http://"+app+".localhost"+path, strings.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

func (c *cluster) get(app, path string) string {
	c.t.Helper()
	code, b, err := c.request("GET", app, path, "")
	if err != nil || code != 200 {
		c.t.Fatalf("GET %s%s: %d %q %v", app, path, code, b, err)
	}
	return b
}

// load sends requests without pause until stop is called.
type load struct {
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	ok       atomic.Int64
	mu       sync.Mutex
	failures []string
	seen     map[string]int
}

func (c *cluster) startLoad(app string, workers int) *load {
	ctx, cancel := context.WithCancel(context.Background())
	l := &load{cancel: cancel, seen: map[string]int{}}
	for i := range workers {
		l.wg.Go(func() {
			for ctx.Err() == nil {
				m, body := "GET", ""
				if i%2 == 1 {
					m, body = "POST", "x" // must never be sent twice, so the proxy cannot hide a failure
				}
				code, b, err := c.request(m, app, "/", body)
				if err != nil || code != 200 {
					l.mu.Lock()
					l.failures = append(l.failures, fmt.Sprintf("%s %s: %d %.200q %v", time.Now().Format("15:04:05.000"), m, code, b, err))
					l.mu.Unlock()
					time.Sleep(20 * time.Millisecond)
					continue
				}
				l.ok.Add(1)
				l.mu.Lock()
				l.seen[b]++
				l.mu.Unlock()
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
	return l
}

// stop ends the load and fails the test if any request failed.
func (l *load) stop(t *testing.T, during string) {
	t.Helper()
	l.cancel()
	l.wg.Wait()
	t.Logf("%s: %d requests answered, %d failed, versions seen: %v", during, l.ok.Load(), len(l.failures), l.seen)
	if n := len(l.failures); n > 0 {
		t.Errorf("%s: %d failed requests, first ones:\n%s", during, n, strings.Join(l.failures[:min(n, 5)], "\n"))
	}
}
