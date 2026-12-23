package e2e

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	rt "github.com/Diptyajeet/tiny-cloud/internal/runtime"
)

func percentiles(d []time.Duration) string {
	slices.Sort(d)
	r := func(x time.Duration) string { return x.Round(10 * time.Microsecond).String() }
	p99 := "too few samples"
	if len(d) >= 100 {
		p99 = r(d[len(d)*99/100])
	}
	return fmt.Sprintf("| %d | %s | %s | %s |", len(d), r(d[len(d)/2]), p99, r(d[len(d)-1]))
}

// explain logs what every process that belongs to a container, and the
// benchmark itself, is waiting for in the kernel.
func explain(t *testing.T, id string) {
	dirs, _ := filepath.Glob("/proc/[0-9]*")
	for _, d := range append(dirs, "/proc/self") {
		cmd, _ := os.ReadFile(d + "/cmdline")
		state := grep(sh("cat", d+"/status"), "State:")
		if d != "/proc/self" && !strings.Contains(string(cmd), id) && !strings.Contains(state, "Z") && !strings.Contains(state, "D (") {
			continue
		}
		tasks, _ := filepath.Glob(d + "/task/*/stack")
		for _, s := range tasks {
			if b, _ := os.ReadFile(s); len(b) > 0 && !strings.Contains(string(b), "futex") {
				t.Logf("%s is slow: %s %q %s\n%s", id, s, strings.ReplaceAll(string(cmd), "\x00", " "), state, b)
			}
		}
	}
}

// TestBenchmarks measures and prints a Markdown table. It has no opinion about
// the results, so it only runs when asked to: scripts/bench.sh.
func TestBenchmarks(t *testing.T) {
	if os.Getenv("TCLOUD_BENCH") != "1" {
		t.Skip("set TCLOUD_BENCH=1")
	}
	c := newCluster(t, 1)
	var out strings.Builder
	out.WriteString("| What | Samples | p50 | p99 | slowest |\n|---|---|---|---|---|\n")
	row := func(what string, d []time.Duration) { fmt.Fprintf(&out, "| %s %s\n", what, percentiles(d)) }

	// Container start: from Create until the kernel has executed the app.
	r, err := rt.New(c.path("bench-containers"), fmt.Sprintf("tctest-e%d-bench", c.n), c.shim)
	c.must(err)
	defer func() { c.must(r.Close()) }()
	root := c.path("bench-root")
	c.must(os.MkdirAll(root, 0o755))
	b, err := os.ReadFile(c.app)
	c.must(err)
	c.must(os.WriteFile(filepath.Join(root, "app"), b, 0o755))
	var start, remove []time.Duration
	for i := range 300 {
		id := fmt.Sprintf("bench-%d", i)
		t0 := time.Now()
		c.must(r.Create(rt.Spec{ID: id, Hostname: id, Layers: []string{root}, Args: []string{"/app"}, Env: []string{"PORT=3000"}, Memory: 64 << 20, CPU: 1, Pids: 64}))
		c.must(r.Start(context.Background(), id, nil))
		t1 := time.Now()
		slow := time.AfterFunc(500*time.Millisecond, func() { explain(t, id) })
		c.must(r.Kill(context.Background(), id))
		t2 := time.Now()
		c.must(r.Delete(context.Background(), id))
		if !slow.Stop() {
			t.Logf("%s: kill %v, delete %v", id, t2.Sub(t1), time.Since(t2))
		}
		start, remove = append(start, t1.Sub(t0)), append(remove, time.Since(t1))
	}
	row("Start a container", start)
	row("Kill and remove a container", remove)

	// Deploys, from "tcloud deploy" until it reports that the release is live.
	d := c.project("web", "replicas: 2\n")
	c.mustRelease(d, "v0") // pulls the base image
	var deploy []time.Duration
	for i := range 10 {
		c.commit(d, fmt.Sprintf("v%d", i+1))
		t0 := time.Now()
		if o, err := c.run(d, "", c.bin, "deploy"); err != nil {
			t.Fatal(o)
		}
		deploy = append(deploy, time.Since(t0))
	}
	row("Deploy without a build step, 2 replicas", deploy)

	// Latency of one request at a time, straight to the app and through the proxy.
	c.settled("web")
	measure := func(client *http.Client, url string) (out []time.Duration) {
		for range 5000 {
			t0 := time.Now()
			resp, err := client.Get(url)
			c.must(err)
			resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatal(resp.Status)
			}
			out = append(out, time.Since(t0))
		}
		return out
	}
	var direct string
	for _, f := range strings.Split(sh("ip", "-o", "neigh", "show", "dev", fmt.Sprintf("tce%d-0", c.n)), "\n") {
		if w := strings.Fields(f); len(w) > 0 {
			if conn, err := net.DialTimeout("tcp", w[0]+":3000", 200*time.Millisecond); err == nil {
				conn.Close()
				direct = w[0]
			}
		}
	}
	if direct == "" {
		t.Fatal("no replica answers")
	}
	row("GET /health directly from the container", measure(&http.Client{}, "http://"+direct+":3000/health"))
	row("GET /health through the proxy", measure(c.client, "http://web.localhost/health"))

	cpu := grep(sh("cat", "/proc/cpuinfo"), "model name")
	cpu, _, _ = strings.Cut(cpu, "\n")
	_, cpu, _ = strings.Cut(cpu, ": ")
	mem := strings.Fields(grep(sh("cat", "/proc/meminfo"), "MemTotal"))
	fmt.Printf("BENCH-BEGIN\nHardware: %s, %d threads, %s kB memory, Linux %s, %s\n\n%sBENCH-END\n", cpu, runtime.NumCPU(), mem[1],
		strings.TrimSpace(sh("uname", "-r")), runtime.Version(), out.String())
}
