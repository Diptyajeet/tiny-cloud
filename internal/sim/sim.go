// Package sim runs the real reconciler against a simulated cluster.
//
// There are no goroutines and no real time. Events sit in a queue ordered by
// virtual time, and one seeded random source decides everything, so a seed
// always replays exactly the same history.
package sim

import (
	"container/heap"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/build"
	"github.com/Diptyajeet/tiny-cloud/internal/reconcile"
	"github.com/Diptyajeet/tiny-cloud/internal/store"
)

const (
	faultyFor  = 4 * time.Minute
	settleTime = 10 * time.Minute // longer than every timeout below
	mb         = 1 << 20
)

type event struct {
	at  time.Time
	seq int
	run func()
}
type queue []event

func (q queue) Len() int { return len(q) }
func (q queue) Less(i, j int) bool {
	if !q[i].at.Equal(q[j].at) {
		return q[i].at.Before(q[j].at)
	}
	return q[i].seq < q[j].seq
}
func (q queue) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q *queue) Push(x any)   { *q = append(*q, x.(event)) }
func (q *queue) Pop() any     { o := *q; e := o[len(o)-1]; *q = o[:len(o)-1]; return e }

// box is a container on a simulated machine.
type box struct {
	id       string
	app      string
	release  int
	build    string // deploy id
	mem      int64
	state    reconcile.ItemState
	healthy  bool
	stuck    bool
	crashed  bool // by a fault, not by the platform
	artifact string
}

type machine struct {
	name  string
	mem   int64
	cpu   float64
	up    bool
	boot  uint64 // counts restarts; on disk in a real agent
	n     uint64
	seen  uint64 // on disk too
	boxes map[string]*box
	gone  map[string]bool // containers removed on request; for checking only
}

// Sim is one simulated history.
type Sim struct {
	Seed  uint64
	calm  bool // no faults at all: the strictest checks apply
	r     *rand.Rand
	start time.Time
	now   time.Time
	q     queue
	seq   int
	log   []string

	set      reconcile.Settings
	c        *reconcile.Controller // nil while the control plane is down
	disk     []byte                // last persisted state
	machines []*machine

	proxyGen    uint64
	proxyRoutes store.Routes

	accepted map[string]string // deploy id -> app, once persisted
	bad      map[string]string // commit -> kind of defect
	served   map[string]bool   // apps that have been routed at least once
	deleted  map[string]bool
	faults   bool
	last     map[string]string // phases already logged
	err      error
}

// Run simulates one seed. On failure the returned log ends at the violation.
func Run(seed uint64) (log []string, err error) {
	s := &Sim{Seed: seed, r: rand.New(rand.NewPCG(seed, 0x7463)), start: time.Unix(1_700_000_000, 0).UTC(), set: reconcile.Defaults(),
		proxyRoutes: store.Routes{}, accepted: map[string]string{}, bad: map[string]string{}, served: map[string]bool{}, deleted: map[string]bool{}}
	s.now = s.start
	s.calm = seed%4 == 0
	s.faults = !s.calm
	s.set.BuildMemory = 512 * mb
	s.set.RollTimeout, s.set.AssignTimeout, s.set.BuildTimeout = 5*time.Minute, 4*time.Minute, 4*time.Minute
	st := store.NewState()
	s.save(st)
	s.c = reconcile.New(st, s.set, s.r, s.now)
	for i := range 3 + s.r.IntN(3) {
		m := &machine{name: fmt.Sprintf("node-%d", i), mem: int64(1024+512*s.r.IntN(5)) * mb, cpu: 8, up: true, boxes: map[string]*box{}, gone: map[string]bool{}}
		s.machines = append(s.machines, m)
		if err := s.c.Join(m.name, "", s.now); err != nil {
			return nil, err
		}
		s.agentLoop(m)
	}
	s.save(st)
	s.controlLoop()
	s.proxyLoop()
	apps := 1 + s.r.IntN(3)
	for i := range apps {
		s.userLoop(fmt.Sprintf("app-%d", i))
	}
	if s.faults {
		s.faultLoop()
	}
	s.runUntil(s.start.Add(faultyFor))
	s.faults = false
	s.logf("--- faults end ---")
	for _, m := range s.machines {
		m.up = true
	}
	if s.c == nil {
		s.restart()
	}
	s.runUntil(s.now.Add(settleTime))
	if s.err == nil {
		s.checkConverged()
	}
	if s.err != nil {
		return s.log, fmt.Errorf("seed %d at +%v: %w\nreplay with: go test ./internal/sim -run TestSeeds -v -args -seed=%d",
			seed, s.now.Sub(s.start), s.err, seed)
	}
	return s.log, nil
}

func (s *Sim) logf(f string, a ...any) {
	s.log = append(s.log, fmt.Sprintf("%9.3fs ", s.now.Sub(s.start).Seconds())+fmt.Sprintf(f, a...))
}

func (s *Sim) fail(f string, a ...any) {
	if s.err == nil {
		s.err = fmt.Errorf(f, a...)
	}
}

func (s *Sim) after(d time.Duration, f func()) {
	s.seq++
	heap.Push(&s.q, event{s.now.Add(d), s.seq, f})
}

func (s *Sim) between(a, b time.Duration) time.Duration {
	return a + time.Duration(s.r.Int64N(int64(b-a)))
}

func (s *Sim) runUntil(t time.Time) {
	for s.err == nil && len(s.q) > 0 && !s.q[0].at.After(t) {
		e := heap.Pop(&s.q).(event)
		s.now = e.at
		e.run()
		s.checkAlways()
	}
	if s.err != nil {
		return // keep the time of the violation
	}
	s.now = t
}

// send models the network: messages are delayed, dropped and repeated.
func (s *Sim) send(f func()) {
	if s.faults && s.r.Float64() < 0.15 {
		return
	}
	s.after(s.between(time.Millisecond, 50*time.Millisecond), f)
	if s.faults && s.r.Float64() < 0.1 {
		s.after(s.between(time.Millisecond, 20*time.Second), f) // late duplicate
	}
}

func (s *Sim) save(st *store.State) {
	b, err := json.Marshal(st)
	if err != nil {
		panic(err)
	}
	s.disk = b
}

// commit persists the state, or crashes just before doing so. Callers must not
// act on the state when it returns false.
func (s *Sim) commit(changed bool) bool {
	if s.faults && s.r.Float64() < 0.002 {
		s.crash("before persisting")
		return false
	}
	if changed {
		s.save(s.c.St)
		for id, d := range s.c.St.Deploys {
			s.accepted[id] = d.App
		}
	}
	if s.faults && s.r.Float64() < 0.002 {
		s.crash("after persisting")
		return false
	}
	return true
}

func (s *Sim) crash(when string) {
	s.logf("control plane crashes %s", when)
	s.c = nil
	s.after(s.between(100*time.Millisecond, 40*time.Second), func() {
		if s.c == nil {
			s.restart()
		}
	})
}

func (s *Sim) restart() {
	st := store.NewState()
	if err := json.Unmarshal(s.disk, st); err != nil {
		panic(err)
	}
	s.logf("control plane starts")
	s.c = reconcile.New(st, s.set, s.r, s.now)
}

func (s *Sim) controlLoop() {
	s.after(200*time.Millisecond, func() {
		if s.c != nil {
			changed := s.c.Step(s.now)
			if s.commit(changed) && changed {
				s.logPhases()
			}
		}
		s.controlLoop()
	})
}

func (s *Sim) phases() map[string]string {
	out := map[string]string{}
	for id, d := range s.c.St.Deploys {
		out["deploy "+d.App+" "+id] = string(d.Phase)
	}
	for id, i := range s.c.St.Instances {
		out["instance "+id+" on "+i.Node] = string(i.Phase)
	}
	return out
}

func (s *Sim) logPhases() {
	after := s.phases()
	for _, k := range slices.Sorted(maps.Keys(after)) {
		if s.last[k] != after[k] {
			s.logf("%s: %s -> %s", k, s.last[k], after[k])
		}
	}
	s.last = after
}

func (s *Sim) proxyLoop() {
	s.after(250*time.Millisecond, func() {
		if s.c != nil {
			b, _ := json.Marshal(s.c.St.Meta.Routes)
			gen := s.c.St.Meta.RouteGen
			s.send(func() {
				if gen > s.proxyGen { // an old table never replaces a newer one
					var r store.Routes
					_ = json.Unmarshal(b, &r)
					s.proxyGen, s.proxyRoutes = gen, r
				}
				ack := reconcile.ProxyStatus{Gen: s.proxyGen, InFlight: map[string]int{}}
				s.send(func() {
					if s.c != nil {
						s.c.ProxyAck(ack)
					}
				})
			})
		}
		s.proxyLoop()
	})
}

func (s *Sim) agentLoop(m *machine) {
	s.after(s.between(400*time.Millisecond, 600*time.Millisecond), func() {
		if m.up {
			m.n++
			rep := reconcile.Report{Node: m.name, Seq: m.boot<<32 | m.n, Seen: m.seen, Memory: m.mem, CPU: m.cpu}
			for _, id := range slices.Sorted(maps.Keys(m.boxes)) {
				b := m.boxes[id]
				rep.Items = append(rep.Items, reconcile.Item{ID: b.id, State: b.state, Healthy: b.healthy, Stuck: b.stuck,
					IP: "10.0.0.1", Artifact: b.artifact, Image: "img"})
			}
			boot := m.boot
			s.send(func() {
				if s.c == nil {
					return
				}
				reply, err := s.c.Sync(rep, s.now)
				if err != nil {
					s.fail("sync: %v", err)
					return
				}
				if !s.commit(s.c.Changed()) {
					return
				}
				details := map[string]store.Instance{}
				for _, id := range reply.Want {
					details[id] = *s.c.St.Instances[id]
				}
				commits := map[string]string{}
				for id, i := range details {
					if i.IsBuild() {
						commits[id] = s.c.St.Deploys[i.Deploy].Commit
					} else {
						commits[id] = s.c.St.Releases[store.ReleaseKey(i.App, i.Release)].Commit
					}
				}
				s.send(func() {
					if m.up && m.boot == boot {
						s.apply(m, reply, details, commits)
					}
				})
			})
		}
		s.agentLoop(m)
	})
}

func (s *Sim) apply(m *machine, r reconcile.Reply, details map[string]store.Instance, commits map[string]string) {
	if r.Version < m.seen {
		return
	}
	want := map[string]bool{}
	for _, id := range r.Want {
		want[id] = true
	}
	for id, b := range m.boxes {
		if !want[id] {
			s.checkStop(b)
			delete(m.boxes, id)
			m.gone[id] = true
		}
	}
	for _, id := range r.Want {
		if m.boxes[id] != nil {
			continue
		}
		if m.gone[id] {
			s.fail("%s starts %s again after removing it", m.name, id)
		}
		i := details[id]
		b := &box{id: id, app: i.App, release: i.Release, build: i.Deploy, mem: i.Memory, state: reconcile.Pending}
		m.boxes[id] = b
		s.launch(m, b, commits[id])
	}
	m.seen = r.Version
}

func (s *Sim) launch(m *machine, b *box, commit string) {
	boot := m.boot
	alive := func() bool { return m.boot == boot && m.boxes[b.id] == b && b.state != reconcile.Exited }
	defect := s.bad[commit]
	s.after(s.between(50*time.Millisecond, 5*time.Second), func() {
		if !alive() {
			return
		}
		b.state = reconcile.Running
		s.after(s.between(50*time.Millisecond, 8*time.Second), func() {
			if !alive() {
				return
			}
			switch {
			case b.build != "" && defect == "build":
				b.state = reconcile.Exited
			case b.build != "":
				b.state, b.artifact = reconcile.Built, "sha"
			case defect == "crash":
				b.state = reconcile.Exited
			case defect == "unhealthy":
			default:
				b.healthy = true
				if defect == "late crash" { // passes its first check, then dies
					s.after(s.between(0, 1500*time.Millisecond), func() {
						if alive() {
							b.state, b.healthy, b.crashed = reconcile.Exited, false, true
						}
					})
				}
			}
		})
	})
}

// checkStop is guarantee 2 seen from the machine: the platform may only stop a
// healthy container that the proxy no longer sends requests to.
func (s *Sim) checkStop(b *box) {
	if !b.healthy || s.faults || !s.calm || s.deleted[b.app] {
		return
	}
	for _, r := range s.proxyRoutes[b.app] {
		if r.ID == b.id {
			s.fail("container %s was stopped while the proxy still routes to it", b.id)
		}
	}
}

func (s *Sim) userLoop(app string) {
	n := 0
	var act func()
	act = func() {
		if s.now.Sub(s.start) > faultyFor-30*time.Second {
			return
		}
		s.after(s.between(3*time.Second, 50*time.Second), act)
		if s.c == nil {
			return
		}
		a, err := s.c.App(app)
		if err != nil {
			if s.c.St.Apps[app] != nil {
				return // still being deleted
			}
			if _, err := s.c.CreateApp(app, s.now); err != nil {
				s.fail("create: %v", err)
			}
			s.deleted[app] = false
			s.served[app] = false
			s.commit(true)
			return
		}
		switch p := s.r.Float64(); {
		case p < 0.65:
			n++
			commit := fmt.Sprintf("%s-c%d-%d", app, n, s.seq)
			if s.r.Float64() < 0.4 {
				s.bad[commit] = []string{"build", "crash", "unhealthy", "late crash"}[s.r.IntN(4)]
			}
			cfg := build.Config{Name: app, Port: 80, Replicas: 1 + s.r.IntN(3), Memory: build.Bytes(64*(1+s.r.Int64N(4))) * mb, CPU: 0.25}
			if app == "app-2" { // this one keeps data
				cfg.Replicas, cfg.Volumes = 1, []build.Volume{{Name: "d", Path: "/data"}}
			}
			if _, err := s.c.Push(app, commit, cfg, build.Plan{}, s.now); err != nil {
				s.fail("push: %v", err)
			}
			s.logf("user pushes %s (%d replicas) defect=%q", commit, cfg.Replicas, s.bad[commit])
		case p < 0.75 && a.Node == "":
			k := 1 + s.r.IntN(4)
			s.logf("user scales %s to %d", app, k)
			if err := s.c.Scale(app, k); err != nil {
				s.fail("scale: %v", err)
			}
		case p < 0.85:
			if _, err := s.c.Rollback(app, 0, s.now); err == nil {
				s.logf("user rolls back %s", app)
			}
		case p < 0.95:
			if d, _ := s.c.Redeploy(app, "secrets changed", s.now); d != nil {
				s.logf("user changes a secret of %s", app)
			}
		default:
			s.logf("user deletes %s", app)
			s.deleted[app] = true
			if err := s.c.DeleteApp(app); err != nil {
				s.fail("delete: %v", err)
			}
		}
		if !s.commit(true) {
			s.deleted[app] = true // the outcome is unknown to the user, so relax
		}
	}
	s.after(s.between(0, 5*time.Second), act)
}

func (s *Sim) faultLoop() {
	s.after(s.between(time.Second, 20*time.Second), func() {
		if !s.faults {
			return
		}
		m := s.machines[s.r.IntN(len(s.machines))]
		switch p := s.r.Float64(); {
		case p < 0.3 && m.up: // power failure: containers die, the disk stays
			s.logf("%s loses power", m.name)
			m.up = false
			for _, b := range m.boxes {
				if b.state != reconcile.Built {
					b.state, b.healthy = reconcile.Exited, false
				}
			}
			s.reboot(m)
		case p < 0.5 && m.up: // the agent stops, its containers keep running
			s.logf("agent on %s stops", m.name)
			m.up = false
			s.reboot(m)
		case p < 0.8:
			ids := slices.Sorted(maps.Keys(m.boxes))
			if len(ids) > 0 {
				b := m.boxes[ids[s.r.IntN(len(ids))]]
				if b.build == "" && b.state == reconcile.Running {
					if s.r.Float64() < 0.5 {
						s.logf("container %s crashes", b.id)
						b.state = reconcile.Exited
					} else {
						s.logf("container %s hangs", b.id)
						b.stuck = true
					}
					b.healthy = false
				}
			}
		case s.c != nil:
			s.crash("on its own")
		}
		s.faultLoop()
	})
}

func (s *Sim) reboot(m *machine) {
	s.after(s.between(time.Second, 60*time.Second), func() {
		if !m.up {
			s.logf("%s is back", m.name)
			m.up = true
		}
		m.boot++
		m.n = 0
		// What was still pending is started again by a new agent.
		for _, id := range slices.Sorted(maps.Keys(m.boxes)) {
			b := m.boxes[id]
			if b.state == reconcile.Pending || b.build != "" && b.state == reconcile.Running {
				delete(m.boxes, id)
			} else if b.state == reconcile.Running && !b.healthy && !b.stuck {
				b.stuck = true // its pending health event belonged to the old boot
			}
		}
	})
}

// checkAlways holds after every single event.
func (s *Sim) checkAlways() {
	for _, m := range s.machines {
		var used int64
		for _, b := range m.boxes {
			used += b.mem
		}
		if used > m.mem {
			s.fail("%s holds %d MB of containers but has %d MB", m.name, used/mb, m.mem/mb)
		}
	}
	if s.c == nil {
		return
	}
	for _, m := range s.machines {
		for id := range m.boxes {
			if s.c.St.Instances[id] == nil {
				s.fail("%s holds %s, which the control plane has forgotten", m.name, id)
			}
		}
	}
	assigned := map[string]int64{}
	for _, i := range s.c.St.Instances {
		assigned[i.Node] += i.Memory
	}
	for _, m := range s.machines {
		if n := s.c.St.Nodes[m.name]; n != nil && n.Memory > 0 && assigned[m.name] > n.Memory {
			s.fail("%d MB assigned to %s, which has %d MB", assigned[m.name]/mb, m.name, n.Memory/mb)
		}
	}
	for id, app := range s.accepted {
		if d := s.c.St.Deploys[id]; d == nil && s.c.St.Apps[app] != nil && !s.c.St.Apps[app].Deleting && !s.everDeleted(app) {
			if !s.pruned(app, id) {
				s.fail("accepted deploy %s of %s disappeared", id, app)
			}
		}
	}
	for name, a := range s.c.St.Apps {
		if a.Stable == 0 {
			continue
		}
		// Guarantee 1: a defective version is never made the stable release.
		if d := s.bad[s.c.St.Releases[store.ReleaseKey(name, a.Stable)].Commit]; d != "" {
			s.fail("release %d of %s became stable despite defect %q", a.Stable, name, d)
		}
		// Guarantee 2: without faults there is always someone to answer.
		if s.calm && !a.Deleting && a.Replicas > 0 {
			if len(s.proxyRoutes[name]) > 0 {
				s.served[name] = true
			} else if s.served[name] {
				s.fail("%s has no backend although nothing failed", name)
			}
		}
	}
}

func (s *Sim) everDeleted(app string) bool { _, ok := s.deleted[app]; return ok }

func (s *Sim) pruned(app, id string) bool {
	n := 0
	for _, d := range s.c.St.Deploys {
		if d.App == app && d.Done() {
			n++
		}
	}
	return n >= 30
}

// checkConverged runs once faults have been over for a while.
func (s *Sim) checkConverged() {
	st := s.c.St
	running := map[string]int{}
	for _, m := range s.machines {
		for id, b := range m.boxes {
			i := st.Instances[id]
			if i == nil || i.Phase != store.Ready || !b.healthy {
				s.fail("%s still holds %s (state %s, known as %+v)", m.name, id, b.state, i)
				return
			}
			if b.release != st.Apps[b.app].Stable {
				s.fail("%s runs release %d of %s, stable is %d", id, b.release, b.app, st.Apps[b.app].Stable)
			}
			running[b.app]++
		}
	}
	for _, d := range st.Deploys {
		if !d.Done() {
			s.fail("deploy %s of %s is stuck in %s", d.ID, d.App, d.Phase)
		}
		if k := s.bad[d.Commit]; k != "" && d.Reason == "push" && d.Phase == store.Succeeded {
			s.fail("deploy %s succeeded despite defect %q", d.ID, k)
		}
	}
	for name, a := range st.Apps {
		want := a.Replicas
		if a.Stable == 0 {
			want = 0
		}
		if a.Deleting {
			s.fail("%s was never deleted", name)
		}
		if running[name] != want && !strings.HasPrefix(a.Problem, "no machine") {
			s.fail("%s has %d of %d replicas (%s)", name, running[name], want, a.Problem)
		}
		if len(s.proxyRoutes[name]) != running[name] {
			s.fail("%s has %d replicas but %d routes", name, running[name], len(s.proxyRoutes[name]))
		}
	}
	// Guarantee 4: more passes over a correct system change nothing.
	before, _ := json.Marshal(st)
	for range 10 {
		s.now = s.now.Add(time.Second)
		for _, m := range s.machines { // machines keep reporting
			m.n++
			rep := reconcile.Report{Node: m.name, Seq: m.boot<<32 | m.n, Seen: m.seen, Memory: m.mem, CPU: m.cpu}
			for _, b := range m.boxes {
				rep.Items = append(rep.Items, reconcile.Item{ID: b.id, State: b.state, Healthy: b.healthy, IP: "10.0.0.1"})
			}
			if _, err := s.c.Sync(rep, s.now); err != nil {
				s.fail("sync: %v", err)
			}
		}
		if s.c.Step(s.now) {
			s.fail("the reconciler changed a converged system")
		}
	}
	if after, _ := json.Marshal(st); string(after) != string(before) {
		s.fail("state differs after idempotent passes")
	}
}
