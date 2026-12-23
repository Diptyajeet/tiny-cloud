package reconcile

import (
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/build"
	"github.com/Diptyajeet/tiny-cloud/internal/store"
)

// cluster drives a Controller by hand, with agents that do as they are told.
type cluster struct {
	*Controller
	t    *testing.T
	now  time.Time
	seq  uint64
	seen map[string]uint64
	sick map[string]bool    // instances that never become healthy
	cpu  map[string]float64 // by app
	off  map[string]bool
}

func newCluster(t *testing.T, nodes ...string) *cluster {
	now := time.Unix(1000, 0).UTC()
	c := &cluster{Controller: New(store.NewState(), Defaults(), rand.New(rand.NewPCG(1, 1)), now), t: t, now: now,
		seen: map[string]uint64{}, sick: map[string]bool{}, cpu: map[string]float64{}, off: map[string]bool{}}
	for _, n := range nodes {
		if err := c.Join(n, "", now); err != nil {
			t.Fatal(err)
		}
	}
	c.run(2)
	return c
}

func (c *cluster) run(seconds int) {
	for range seconds {
		c.now = c.now.Add(time.Second)
		for n := range c.St.Nodes {
			if c.off[n] {
				continue
			}
			c.seq++
			r := Report{Node: n, Seq: c.seq, Seen: c.seen[n], Memory: 4 << 30, CPU: 8}
			for _, i := range c.St.Instances {
				if i.Node != n || !i.Wanted() || i.Version > c.seen[n] {
					continue
				}
				it := Item{ID: i.ID, State: Running, Healthy: !c.sick[i.ID], IP: "10.0.0.2", CPU: c.cpu[i.App]}
				if i.IsBuild() {
					it = Item{ID: i.ID, State: Built, Image: "img", Artifact: "sha"}
				}
				r.Items = append(r.Items, it)
			}
			reply, err := c.Sync(r, c.now)
			if err != nil {
				c.t.Fatal(err)
			}
			c.seen[n] = reply.Version
		}
		c.ProxyAck(ProxyStatus{Gen: c.St.Meta.RouteGen})
		c.Step(c.now)
	}
}

func conf(mut func(*build.Config)) build.Config {
	c := build.Config{Name: "web", Replicas: 2}
	mut(&c)
	if err := c.Complete(); err != nil {
		panic(err)
	}
	return c
}

func (c *cluster) push(mut func(*build.Config)) *store.Deploy {
	c.t.Helper()
	if c.St.Apps["web"] == nil {
		if _, err := c.CreateApp("web", c.now); err != nil {
			c.t.Fatal(err)
		}
	}
	d, err := c.Push("web", "abc", conf(mut), build.Plan{}, c.now)
	if err != nil {
		c.t.Fatal(err)
	}
	return d
}

func same(*build.Config) {}

func TestDeployThenIdempotent(t *testing.T) {
	c := newCluster(t, "aa", "bb")
	d := c.push(same)
	c.run(10)
	if d.Phase != store.Succeeded || len(c.St.Meta.Routes["web"]) != 2 {
		t.Fatalf("%+v routes %v", d, c.St.Meta.Routes)
	}
	if r := c.St.Meta.Routes["web"]; r[0].Node == r[1].Node {
		t.Error("replicas were not spread")
	}
	for range 50 {
		if c.Step(c.now) {
			t.Fatal("a second pass changed a converged system")
		}
	}
}

func TestUnhealthyReleaseNeverReplacesTheOldOne(t *testing.T) {
	c := newCluster(t, "aa", "bb")
	c.push(same)
	c.run(10)
	before := c.St.Meta.Routes["web"]
	d := c.push(same)
	for range 120 {
		for id, i := range c.St.Instances {
			if i.Release == 2 {
				c.sick[id] = true
			}
		}
		c.run(1)
		if r := c.St.Meta.Routes["web"]; len(r) != 2 || r[0] != before[0] || r[1] != before[1] {
			t.Fatalf("routes changed to %v", r)
		}
	}
	if d.Phase != store.Failed || !strings.Contains(d.Error, "not healthy") || c.St.Apps["web"].Stable != 1 {
		t.Errorf("%+v", d)
	}
	if len(c.St.Instances) != 2 {
		t.Errorf("%d instances left", len(c.St.Instances))
	}
}

func TestRollback(t *testing.T) {
	c := newCluster(t, "aa")
	c.push(same)
	c.run(10)
	if _, err := c.Rollback("web", 0, c.now); err == nil {
		t.Error("rolled back without an earlier release")
	}
	c.push(same)
	c.run(20)
	if _, err := c.Rollback("web", 0, c.now); err != nil {
		t.Fatal(err)
	}
	c.run(20)
	if a := c.St.Apps["web"]; a.Stable != 1 || a.LastRelease != 2 {
		t.Errorf("%+v", a)
	}
}

func TestDeadNode(t *testing.T) {
	c := newCluster(t, "aa", "bb")
	c.push(same)
	c.run(10)
	c.off["aa"] = true
	c.run(30)
	r := c.St.Meta.Routes["web"]
	if len(r) != 2 || r[0].Node != "bb" || r[1].Node != "bb" {
		t.Fatalf("did not move: %v", r)
	}
	var charged int64
	for _, i := range c.St.Instances {
		if i.Node == "aa" {
			charged += i.Memory
		}
	}
	if charged != 256<<20 {
		t.Errorf("memory of an unreachable container was freed without proof (%d)", charged)
	}
	c.off["aa"] = false
	c.run(5)
	if len(c.St.Instances) != 2 {
		t.Errorf("old replica not cleaned up after the machine returned")
	}
}

func TestVolumeStaysOnItsNode(t *testing.T) {
	c := newCluster(t, "aa", "bb")
	c.push(func(b *build.Config) { b.Replicas, b.Volumes = 1, []build.Volume{{Name: "d", Path: "/data"}} })
	c.run(10)
	home := c.St.Apps["web"].Node
	c.off[home] = true
	c.run(60)
	for _, i := range c.St.Instances {
		if i.Node != home {
			t.Fatalf("app moved away from its data to %s", i.Node)
		}
	}
	if len(c.St.Meta.Routes["web"]) != 0 {
		t.Error("still routed to a dead machine")
	}
	c.off[home] = false
	c.run(5)
	if len(c.St.Meta.Routes["web"]) != 1 {
		t.Error("did not come back with its machine")
	}
}

func TestAutoscale(t *testing.T) {
	c := newCluster(t, "aa", "bb")
	c.push(func(b *build.Config) {
		b.Replicas, b.CPU = 1, 0.5
		b.Autoscale = &build.Autoscale{Min: 1, Max: 4, CPU: 50}
	})
	c.run(40)
	c.cpu["web"] = 0.5 // 100% of the limit, target 50%
	c.run(20)
	if n := c.St.Apps["web"].Replicas; n != 2 {
		t.Errorf("%d replicas after the first step, want 2", n)
	}
	c.run(120)
	if n := c.St.Apps["web"].Replicas; n != 4 {
		t.Errorf("%d replicas under constant load, want the maximum 4", n)
	}
	c.cpu["web"] = 0.01
	c.run(60)
	if n := c.St.Apps["web"].Replicas; n != 4 {
		t.Errorf("scaled down to %d during the cooldown", n)
	}
	c.run(200)
	if n := c.St.Apps["web"].Replicas; n != 1 {
		t.Errorf("%d replicas when idle, want 1", n)
	}
}

func TestBackoffIsCappedWithJitter(t *testing.T) {
	c := newCluster(t)
	seen := map[time.Duration]bool{}
	for f := 1; f < 100; f++ {
		d := c.backoff(f)
		if d <= 0 || d > c.set.BackoffMax*12/10 {
			t.Fatalf("backoff(%d) = %v", f, d)
		}
		seen[d] = true
	}
	if len(seen) < 90 {
		t.Error("no jitter")
	}
}

func TestNodeNames(t *testing.T) {
	c := newCluster(t, "aa")
	if c.Join("aa", "", c.now) == nil {
		t.Error("a live machine's name was taken over")
	}
	if c.RemoveNode("aa") == nil {
		t.Error("a live machine was removed")
	}
	c.off["aa"] = true
	c.run(20)
	if err := c.RemoveNode("aa"); err != nil {
		t.Error(err)
	}
}

func TestDeleteApp(t *testing.T) {
	c := newCluster(t, "aa")
	c.push(same)
	c.run(10)
	if err := c.DeleteApp("web"); err != nil {
		t.Fatal(err)
	}
	c.run(5)
	if len(c.St.Apps)+len(c.St.Instances)+len(c.St.Releases)+len(c.St.Deploys) != 0 {
		t.Errorf("left behind: %+v", c.St)
	}
}
