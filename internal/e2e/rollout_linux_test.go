package e2e

import (
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/api"
	"github.com/Diptyajeet/tiny-cloud/internal/store"
)

// TestZeroFailedRequests keeps three machines under load while releases come
// and go. The proxy reaches every container through its agent's tunnel.
func TestZeroFailedRequests(t *testing.T) {
	c := newCluster(t, 3)
	d := c.project("web", "replicas: 3\n")
	c.mustRelease(d, "v1")
	nodes := map[string]bool{}
	for _, i := range c.status("web").Instances {
		nodes[i.Node] = true
	}
	if len(nodes) != 3 {
		t.Errorf("replicas run on %d machines, want 3", len(nodes))
	}

	l := c.startLoad("web", 16)
	c.mustRelease(d, "v2")
	l.stop(t, "deploy")
	if b := c.get("web", "/"); b != "v2" {
		t.Errorf("after the deploy: %q", b)
	}

	l = c.startLoad("web", 16)
	c.cli("rollback", "web")
	l.stop(t, "rollback")
	if b := c.get("web", "/"); b != "v1" {
		t.Errorf("after the rollback: %q", b)
	}

	// A release that crashes at its start.
	l = c.startLoad("web", 16)
	out, err := c.release(d, "crash")
	if err == nil || !strings.Contains(out, "exited with code 1") || !strings.Contains(out, "this release is broken") {
		t.Errorf("crashing release: %v\n%s", err, out)
	}
	l.stop(t, "crashing release")
	if l.seen["v1"] == 0 || len(l.seen) != 1 {
		t.Errorf("a broken release answered: %v", l.seen)
	}
	c.settled("web")
}

// TestUnhealthyRelease runs, but never passes its health check.
func TestUnhealthyRelease(t *testing.T) {
	c := newCluster(t, 1)
	d := c.project("web", "replicas: 2\n")
	c.mustRelease(d, "v1")
	l := c.startLoad("web", 8)
	out, err := c.release(d, "sick")
	l.stop(t, "unhealthy release")
	if err == nil || !strings.Contains(out, "not healthy") {
		t.Errorf("unhealthy release: %v\n%s", err, out)
	}
	if len(l.seen) != 1 || c.get("web", "/") != "v1" {
		t.Errorf("answers %v", l.seen)
	}
}

// TestControlPlaneCrash kills the control plane while it deploys.
func TestControlPlaneCrash(t *testing.T) {
	c := newCluster(t, 1)
	d := c.project("web", "replicas: 2\n")
	c.mustRelease(d, "v1")
	l := c.startLoad("web", 8)
	c.commit(d, "v2")
	pushed := make(chan string, 1)
	go func() { out, _ := c.run(d, "", c.bin, "deploy"); pushed <- out }()
	c.eventually(30*time.Second, "the deploy to start", func() bool { x := c.status("web").Deploy; return x != nil && x.Reason == "push" && x.Release != 1 })
	c.server.signal(syscall.SIGKILL)
	if out := <-pushed; strings.Contains(out, "is live") {
		t.Fatalf("the deploy finished before the crash:\n%s", out)
	}
	before := l.ok.Load()
	c.eventually(10*time.Second, "traffic without a control plane", func() bool { return l.ok.Load() > before+500 })
	c.server.start()
	c.eventually(60*time.Second, "the deploy to finish after the restart", func() bool {
		if out, err := c.run(c.dir, "", c.bin, "apps"); err != nil {
			_ = out
			return false // still starting
		}
		x := c.status("web").Deploy
		return x.Phase == store.Succeeded && x.Release == 2
	})
	l.stop(t, "control plane crash during a deploy")
	if b := c.get("web", "/"); b != "v2" {
		t.Errorf("answer %q", b)
	}

	// An agent restart leaves containers alone.
	ids := map[string]bool{}
	for _, i := range c.settled("web").Instances {
		ids[i.ID] = true
	}
	l = c.startLoad("web", 8)
	c.agents[0].signal(syscall.SIGKILL)
	time.Sleep(time.Second)
	c.agents[0].start()
	c.eventually(20*time.Second, "the agent to report again", func() bool {
		return strings.Contains(c.agents[0].output(), "recovered=2")
	})
	time.Sleep(3 * time.Second) // several reports
	// The proxy restarts too, and must know its routes without anyone's help.
	l.stop(t, "agent crash")
	c.server.signal(syscall.SIGKILL)
	c.proxy.signal(syscall.SIGKILL)
	c.proxy.start()
	c.eventually(10*time.Second, "the proxy to answer alone", func() bool { code, _, _ := c.request("GET", "web", "/", ""); return code == 200 })
	c.server.start()
	c.eventually(20*time.Second, "the control plane", func() bool { _, err := c.run(c.dir, "", c.bin, "apps"); return err == nil })
	a := c.status("web")
	for _, i := range a.Instances {
		if !ids[i.ID] {
			t.Errorf("replica %s was replaced for no reason", i.ID)
		}
	}
	if a.Healthy != 2 {
		t.Errorf("status %+v", a)
	}
}

// TestDeadAgent loses a machine. Its containers keep running unattended, and
// must go away when the machine returns.
func TestDeadAgent(t *testing.T) {
	c := newCluster(t, 2)
	c.mustRelease(c.project("web", "replicas: 2\n"), "v1")
	c.mustRelease(c.project("db", "volumes:\n  - name: data\n    path: /data\n"), "v1")
	if code, b, err := c.request("PUT", "db", "/data", "precious"); code != 200 {
		t.Fatal(code, b, err)
	}
	home := c.status("db").Node
	victim := 0
	if home == "node-1" {
		victim = 1
	}
	c.agents[victim].signal(syscall.SIGKILL)
	c.eventually(60*time.Second, "web to move", func() bool {
		a := c.status("web")
		if a.Healthy != 2 {
			return false
		}
		for _, i := range a.Instances {
			if i.Node == home && i.Phase == "ready" {
				return false
			}
		}
		return true
	})
	if b := c.get("web", "/"); b != "v1" {
		t.Errorf("web answers %q", b)
	}
	a := c.status("db")
	if a.Node != home || a.Healthy != 0 || !strings.Contains(a.Problem, home) {
		t.Errorf("an app with a volume must wait for its machine: %+v", a)
	}
	for _, i := range a.Instances {
		if i.Node != home {
			t.Errorf("db moved away from its data")
		}
	}
	c.agents[victim].start()
	c.eventually(60*time.Second, "db to come back", func() bool { return c.status("db").Healthy == 1 })
	c.answers("db", "/data", "precious")
	c.eventually(60*time.Second, "old containers to go", func() bool {
		var ns []api.Node
		c.json(&ns, "nodes", "--json")
		n := 0
		for _, x := range ns {
			n += x.Containers
		}
		return n == 3
	})
}
