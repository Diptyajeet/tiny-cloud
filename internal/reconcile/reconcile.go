// Package reconcile compares what should run with what does run and decides
// the next steps.
//
// The Controller is a deterministic state machine. It never reads a clock,
// opens a connection or writes a file: time, reports and acknowledgements are
// passed in, and the caller persists the state before acting on it. The
// simulator in internal/sim therefore exercises exactly the code that runs in
// production.
package reconcile

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/build"
	"github.com/Diptyajeet/tiny-cloud/internal/scheduler"
	"github.com/Diptyajeet/tiny-cloud/internal/store"
)

// Settings are the controller's time limits and sizes.
type Settings struct {
	NodeTimeout   time.Duration // silence after which a machine counts as dead
	StartTimeout  time.Duration // running but never healthy
	AssignTimeout time.Duration // assigned but not running, for example pulling
	BuildTimeout  time.Duration
	RollTimeout   time.Duration
	MinReady      time.Duration // healthy this long before it replaces an old replica
	DrainTimeout  time.Duration // for requests still in flight
	ProxyTimeout  time.Duration // for a proxy that does not confirm new routes
	BackoffMin    time.Duration
	BackoffMax    time.Duration
	ResetAfter    time.Duration // healthy this long clears the crash counter
	ScaleUpWait   time.Duration
	ScaleDownWait time.Duration
	BuildAttempts int
	BuildMemory   int64
	BuildCPU      float64
	NoProxy       bool // do not wait for a proxy
}

// Defaults are the production settings.
func Defaults() Settings {
	return Settings{
		NodeTimeout: 15 * time.Second, StartTimeout: 60 * time.Second, AssignTimeout: 10 * time.Minute,
		BuildTimeout: 20 * time.Minute, RollTimeout: 15 * time.Minute, MinReady: 2 * time.Second,
		DrainTimeout: 30 * time.Second, ProxyTimeout: 2 * time.Minute, BackoffMin: time.Second,
		BackoffMax: time.Minute, ResetAfter: time.Minute, ScaleUpWait: 30 * time.Second,
		ScaleDownWait: 3 * time.Minute, BuildAttempts: 3, BuildMemory: 1 << 30, BuildCPU: 1,
	}
}

// ItemState is an agent's view of one container.
type ItemState string

const (
	Pending ItemState = "pending" // preparing: pulling, unpacking
	Running ItemState = "running"
	Exited  ItemState = "exited" // stopped by itself or could not start
	Built   ItemState = "built"  // a build that produced an artifact
)

// Item is one entry of a report.
type Item struct {
	ID       string    `json:"id"`
	State    ItemState `json:"state"`
	Healthy  bool      `json:"healthy,omitempty"` // passes its readiness check now
	Stuck    bool      `json:"stuck,omitempty"`   // failed so many checks that it should be replaced
	IP       string    `json:"ip,omitempty"`
	Error    string    `json:"error,omitempty"`
	Artifact string    `json:"artifact,omitempty"`
	Image    string    `json:"image,omitempty"`
	CPU      float64   `json:"cpu,omitempty"` // cores in use
	Memory   int64     `json:"memory,omitempty"`
}

// Report is the complete list of containers on a machine.
type Report struct {
	Node   string  `json:"node"`
	Seq    uint64  `json:"seq"`  // grows with every report, also across restarts
	Seen   uint64  `json:"seen"` // newest Reply.Version the agent has acted on
	Items  []Item  `json:"items"`
	Memory int64   `json:"memory"`
	CPU    float64 `json:"cpu"`
	Addr   string  `json:"addr"`
	Direct bool    `json:"direct"`
}

// Reply is the complete list of containers a machine should have. Agents
// ignore a reply whose version is lower than one they have already seen, so
// delayed and repeated messages cannot bring anything back.
type Reply struct {
	Version uint64   `json:"version"`
	Want    []string `json:"want"`
}

// ProxyStatus is what the proxy answers after applying routes.
type ProxyStatus struct {
	Gen      uint64             `json:"gen"`
	InFlight map[string]int     `json:"in_flight"` // by instance
	Rate     map[string]float64 `json:"rate"`      // requests per second by app
}

type observation struct {
	Item
	at           time.Time // when the report arrived
	runningSince time.Time
}

// Controller owns a State.
type Controller struct {
	St  *store.State
	set Settings
	rng *rand.Rand

	seen    map[string]time.Time // last report by node
	seq     map[string]uint64
	obs     map[string]*observation
	proxy   ProxyStatus
	changed bool
}

// New wraps a state loaded from disk. Machines get a full NodeTimeout to report
// before they can be declared dead, so a control-plane restart harms nobody.
func New(st *store.State, set Settings, rng *rand.Rand, now time.Time) *Controller {
	c := &Controller{St: st, set: set, rng: rng, seen: map[string]time.Time{}, seq: map[string]uint64{}, obs: map[string]*observation{}}
	for n, node := range st.Nodes {
		if !node.Dead {
			c.seen[n] = now
		}
	}
	return c
}

func (c *Controller) bump() uint64 { c.St.Meta.Version++; c.changed = true; return c.St.Meta.Version }

// Changed reports whether the state was modified since the last Step.
func (c *Controller) Changed() bool { return c.changed }

// Observed returns the latest report about an instance.
func (c *Controller) Observed(id string) (Item, bool) {
	if o := c.obs[id]; o != nil {
		return o.Item, true
	}
	return Item{}, false
}

// LastSeen returns when a node last reported.
func (c *Controller) LastSeen(node string) time.Time { return c.seen[node] }

// Rate returns an app's request rate as last reported by the proxy.
func (c *Controller) Rate(app string) float64 { return c.proxy.Rate[app] }

// Sync takes in a report and returns what the machine should run.
func (c *Controller) Sync(r Report, now time.Time) (Reply, error) {
	n := c.St.Nodes[r.Node]
	if n == nil {
		return Reply{}, fmt.Errorf("node %q has not joined", r.Node)
	}
	if r.Seq > c.seq[r.Node] {
		c.seq[r.Node] = r.Seq
		c.seen[r.Node] = now
		c.observe(n, r, now)
	}
	return c.reply(r.Node), nil
}

func (c *Controller) reply(node string) Reply {
	out := Reply{Version: c.St.Meta.Version, Want: []string{}}
	for _, i := range c.instances(func(i *store.Instance) bool { return i.Node == node && i.Wanted() }) {
		out.Want = append(out.Want, i.ID)
	}
	return out
}

func (c *Controller) observe(n *store.Node, r Report, now time.Time) {
	if n.Dead || n.Memory != r.Memory || n.CPU != r.CPU || n.Addr != r.Addr || n.Direct != r.Direct {
		n.Dead, n.Memory, n.CPU, n.Addr, n.Direct = false, r.Memory, r.CPU, r.Addr, r.Direct
		c.changed = true
	}
	items := map[string]Item{}
	for _, it := range r.Items {
		items[it.ID] = it
	}
	for _, i := range c.instances(func(i *store.Instance) bool { return i.Node == n.Name }) {
		it, present := items[i.ID]
		if !present {
			delete(c.obs, i.ID)
			switch {
			case !i.Wanted() && r.Seen >= i.StopVer:
				// Confirmed gone: only now is its memory free again.
				delete(c.St.Instances, i.ID)
				c.changed = true
			case i.Wanted() && r.Seen >= i.Version:
				c.setHealthy(i, false, now)
			}
			continue
		}
		o := &observation{Item: it, at: now}
		if old := c.obs[i.ID]; old != nil {
			o.runningSince = old.runningSince
		}
		if it.State == Running && o.runningSince.IsZero() {
			o.runningSince = now
		}
		c.obs[i.ID] = o
		if it.IP != "" && it.IP != i.IP {
			i.IP = it.IP
			c.changed = true
		}
		c.setHealthy(i, it.State == Running && it.Healthy, now)
	}
}

func (c *Controller) setHealthy(i *store.Instance, ok bool, now time.Time) {
	if i.IsBuild() || i.Healthy == ok {
		return
	}
	i.Healthy = ok
	c.changed = true
	if ok && i.Phase == store.Starting {
		i.Phase = store.Ready
	}
	if ok {
		i.ReadyAt = now
	}
}

// ProxyAck records the proxy's answer.
func (c *Controller) ProxyAck(s ProxyStatus) {
	if s.Gen > c.St.Meta.RouteGen {
		// The proxy remembers routes of a control plane whose data is gone.
		// Move past it, or it would ignore everything sent from now on.
		c.St.Meta.RouteGen = s.Gen + 1
		c.changed = true
		return
	}
	if s.Gen >= c.proxy.Gen {
		c.proxy = s
	}
}

func (c *Controller) instances(keep func(*store.Instance) bool) []*store.Instance {
	var out []*store.Instance
	for _, i := range c.St.Instances {
		if keep(i) {
			out = append(out, i)
		}
	}
	slices.SortFunc(out, func(a, b *store.Instance) int {
		return cmp.Or(cmp.Compare(a.Version, b.Version), cmp.Compare(a.ID, b.ID))
	})
	return out
}

// Switched reports whether the proxy has stopped sending an app's requests to
// replicas that are going away.
func (c *Controller) Switched(app string) bool {
	for _, i := range c.St.Instances {
		if i.App == app && i.Phase == store.Draining && !c.set.NoProxy && (i.DrainGen == 0 || c.proxy.Gen < i.DrainGen) {
			return false
		}
	}
	return true
}

// Step moves the state towards the desired one and reports whether anything
// changed. On a system that is as it should be it changes nothing.
func (c *Controller) Step(now time.Time) bool {
	c.checkNodes(now)
	for _, name := range slices.Sorted(maps.Keys(c.St.Apps)) {
		a := c.St.Apps[name]
		c.checkInstances(a, now)
		if a.Deleting {
			c.delete(a)
			continue
		}
		c.advanceDeploy(a, now)
		c.autoscale(a, now)
		c.converge(a, now)
	}
	c.drain(now)
	c.updateRoutes()
	changed := c.changed
	c.changed = false
	return changed
}

func (c *Controller) checkNodes(now time.Time) {
	for _, name := range slices.Sorted(maps.Keys(c.St.Nodes)) {
		n := c.St.Nodes[name]
		if n.Dead || now.Sub(c.seen[name]) < c.set.NodeTimeout {
			continue
		}
		n.Dead = true
		c.changed = true
		for _, i := range c.instances(func(i *store.Instance) bool { return i.Node == name }) {
			delete(c.obs, i.ID)
			a := c.St.Apps[i.App]
			if a != nil && a.Node != "" && !i.IsBuild() && i.Active() {
				// The data is on that machine, so the app waits for it.
				c.setHealthy(i, false, now)
				continue
			}
			if i.Wanted() {
				i.Phase, i.Healthy, i.StopVer = store.Lost, false, c.bump()
			}
		}
	}
}

func (c *Controller) stop(i *store.Instance) {
	if i.Wanted() {
		i.Phase, i.Healthy, i.StopVer = store.Stopping, false, c.bump()
	}
}

// checkInstances notices containers that failed.
func (c *Controller) checkInstances(a *store.App, now time.Time) {
	for _, i := range c.instances(func(i *store.Instance) bool { return i.App == a.Name && i.Wanted() && !i.IsBuild() }) {
		o := c.obs[i.ID]
		why := ""
		switch {
		case c.St.Nodes[i.Node] == nil:
			c.stop(i)
			delete(c.St.Instances, i.ID)
			continue
		case c.St.Nodes[i.Node].Dead:
		case o != nil && o.State == Exited:
			why = cmp.Or(o.Error, "the container exited")
		case o != nil && o.Stuck:
			why = "the app stopped answering its health check"
		case i.Phase == store.Starting && o != nil && o.State == Running && now.Sub(o.runningSince) > c.set.StartTimeout:
			why = fmt.Sprintf("not healthy after %v", c.set.StartTimeout)
		case i.Phase == store.Starting && (o == nil || o.State == Pending) && now.Sub(i.CreatedAt) > c.set.AssignTimeout:
			why = fmt.Sprintf("not started after %v", c.set.AssignTimeout)
		}
		if why == "" {
			continue
		}
		wasDraining := i.Phase == store.Draining
		c.stop(i)
		if wasDraining {
			continue
		}
		if a.Target != 0 && i.Release == a.Target {
			c.failRollout(a, why, now)
			continue
		}
		a.LastCrash = why
		if i.Release == a.Stable {
			a.Failures++
			a.NextStart = now.Add(c.backoff(a.Failures))
		}
	}
	if a.Failures > 0 && a.Stable != 0 {
		// Clear the counter once everything has been healthy for a while.
		ok := 0
		for _, i := range c.instances(func(i *store.Instance) bool { return i.App == a.Name && i.Release == a.Stable }) {
			if i.Phase == store.Ready && i.Healthy && now.Sub(i.ReadyAt) >= c.set.ResetAfter {
				ok++
			}
		}
		if ok >= max(a.Replicas, 1) {
			a.Failures, a.NextStart = 0, time.Time{}
			c.changed = true
		}
	}
}

// backoff doubles up to a cap, with jitter so that apps that crashed together
// do not all restart together.
func (c *Controller) backoff(failures int) time.Duration {
	d := float64(c.set.BackoffMin) * math.Pow(2, float64(min(failures-1, 20)))
	d = min(d, float64(c.set.BackoffMax))
	return time.Duration(d * (0.8 + 0.4*c.rng.Float64()))
}

func (c *Controller) activeDeploy(app string) *store.Deploy {
	var first *store.Deploy
	for _, d := range c.St.Deploys {
		if d.App == app && !d.Done() && (first == nil || d.Seq < first.Seq) {
			first = d
		}
	}
	return first
}

func (c *Controller) finish(d *store.Deploy, p store.DeployPhase, msg string, now time.Time) {
	d.Phase, d.Error, d.DoneAt = p, msg, now
	c.changed = true
}

func (c *Controller) failRollout(a *store.App, why string, now time.Time) {
	if d := c.activeDeploy(a.Name); d != nil && d.Phase == store.Rolling {
		c.finish(d, store.Failed, why, now)
	}
	a.Target = 0
	c.changed = true
}

// advanceDeploy moves the oldest unfinished deploy of an app forward. Deploys
// of one app never overlap.
func (c *Controller) advanceDeploy(a *store.App, now time.Time) {
	d := c.activeDeploy(a.Name)
	if d == nil {
		return
	}
	switch d.Phase {
	case store.Queued:
		if d.Release != 0 { // a rollback or configuration change needs no build
			c.startRollout(a, d, now)
			return
		}
		if d.Attempts >= c.set.BuildAttempts {
			c.finish(d, store.Failed, "the machine building this release failed repeatedly", now)
			return
		}
		if i := c.place(a, 0, d, now); i != nil {
			d.Phase, d.Waiting = store.Building, ""
			d.Attempts++
		} else if w := fmt.Sprintf("no machine has %v memory and %g cpu free for the build", build.Bytes(c.set.BuildMemory), c.set.BuildCPU); d.Waiting != w {
			d.Waiting = w
			c.changed = true
		}
	case store.Building:
		var job *store.Instance
		for _, i := range c.St.Instances {
			if i.Deploy == d.ID && i.Active() {
				job = i
			}
		}
		if job == nil { // its machine died
			d.Phase = store.Queued
			c.changed = true
			return
		}
		o := c.obs[job.ID]
		switch {
		case o != nil && o.State == Built:
			a.LastRelease++
			r := &store.Release{App: a.Name, Number: a.LastRelease, Commit: d.Commit, Reason: d.Reason, Image: o.Image,
				Artifact: o.Artifact, Config: d.Config, Plan: d.Plan, CreatedAt: now}
			c.St.Releases[store.ReleaseKey(a.Name, r.Number)] = r
			d.Release = r.Number
			c.stop(job)
			c.startRollout(a, d, now)
		case o != nil && o.State == Exited:
			c.stop(job)
			c.finish(d, store.Failed, cmp.Or(o.Error, "build failed"), now)
		case now.Sub(job.CreatedAt) > c.set.BuildTimeout:
			c.stop(job)
			c.finish(d, store.Failed, fmt.Sprintf("build took longer than %v", c.set.BuildTimeout), now)
		}
	case store.Rolling:
		if now.Sub(d.RollAt) > c.set.RollTimeout {
			c.failRollout(a, cmp.Or(a.Problem, fmt.Sprintf("rollout took longer than %v", c.set.RollTimeout)), now)
		}
	}
}

func (c *Controller) startRollout(a *store.App, d *store.Deploy, now time.Time) {
	if c.St.Releases[store.ReleaseKey(a.Name, d.Release)] == nil {
		c.finish(d, store.Failed, fmt.Sprintf("release %d no longer exists", d.Release), now)
		return
	}
	d.Phase, d.RollAt = store.Rolling, now
	a.Target = d.Release
	c.changed = true
}

func (c *Controller) release(a *store.App, n int) *store.Release {
	return c.St.Releases[store.ReleaseKey(a.Name, n)]
}

// converge starts and drains replicas. During a rollout it adds one new
// replica at a time and removes an old one only after the new one has proven
// itself, so the number of healthy replicas never drops below the target.
func (c *Controller) converge(a *store.App, now time.Time) {
	want := a.Replicas
	goal := a.Stable
	if a.Target != 0 {
		goal = a.Target
		want = max(want, 1) // a release has to prove itself even when scaled to zero
	}
	if goal == 0 {
		for _, i := range c.replicas(a) { // a first release that failed
			c.startDrain(i, now)
		}
		c.problem(a, "")
		return
	}
	var fresh, old []*store.Instance
	settled, stableHealthy := 0, 0
	for _, i := range c.replicas(a) {
		if i.Release == a.Stable && i.Healthy {
			stableHealthy++
		}
		if i.Release != goal {
			old = append(old, i)
			continue
		}
		fresh = append(fresh, i)
		// Time passing is not evidence: reports may have been lost. Only one
		// that arrived after the waiting period proves the replica held up.
		if o := c.obs[i.ID]; i.Healthy && o != nil && o.at.Sub(i.ReadyAt) >= c.set.MinReady {
			settled++
		}
	}
	problem := ""
	start := func(n int) bool {
		i := c.place(a, n, nil, now)
		if i == nil {
			r := c.release(a, n)
			problem = fmt.Sprintf("no machine has %v memory and %g cpu free", r.Config.Memory, r.Config.CPU)
			if a.Node != "" {
				problem += " (the app's volumes are on " + a.Node + ")"
			}
		}
		return i != nil
	}

	if a.Target == 0 {
		if n := c.St.Nodes[a.Node]; n != nil && n.Dead {
			problem = "machine " + a.Node + ", which holds the app's volumes, is offline"
		}
		if !now.Before(a.NextStart) {
			for n := len(fresh); n < want && start(goal); n++ {
			}
		} else if len(fresh) < want {
			problem = "restarting after a crash: " + a.LastCrash
		}
		for _, i := range surplus(fresh, want) {
			c.startDrain(i, now)
		}
		// Leftovers of a failed rollout go at once, unless they are all that
		// is currently able to answer.
		for _, i := range old {
			if stableHealthy > 0 || !i.Healthy || want == 0 {
				c.startDrain(i, now)
			}
		}
		c.problem(a, problem)
		return
	}

	pending := len(fresh) - settled
	limit := 1
	if a.Stable == 0 {
		limit = want // nothing to protect yet
	}
	for len(fresh) < want && pending < limit && start(goal) {
		fresh = append(fresh, nil)
		pending++
	}
	if a.Stable != 0 && len(old)+len(fresh) < want && !now.Before(a.NextStart) {
		if start(a.Stable) { // an old replica crashed meanwhile
			old = append(old, nil)
		}
	}
	for _, i := range surplus(old, max(0, want-settled)) {
		if i != nil {
			c.startDrain(i, now)
		}
	}
	if settled >= want && want-settled <= 0 {
		if d := c.activeDeploy(a.Name); d != nil && d.Phase == store.Rolling {
			c.finish(d, store.Succeeded, "", now)
		}
		a.Stable, a.Target, a.Failures, a.NextStart, a.LastCrash = a.Target, 0, 0, time.Time{}, ""
		c.changed = true
	}
	c.problem(a, problem)
}

func (c *Controller) problem(a *store.App, p string) {
	if a.Problem != p {
		a.Problem = p
		c.changed = true
	}
}

func (c *Controller) replicas(a *store.App) []*store.Instance {
	return c.instances(func(i *store.Instance) bool { return i.App == a.Name && !i.IsBuild() && i.Active() })
}

// surplus picks what to remove: unhealthy replicas first, then the newest.
func surplus(list []*store.Instance, keep int) []*store.Instance {
	if len(list) <= keep {
		return nil
	}
	l := slices.Clone(list)
	slices.SortStableFunc(l, func(a, b *store.Instance) int {
		rank := func(i *store.Instance) int {
			if i != nil && i.Healthy {
				return 0
			}
			return 1
		}
		return cmp.Compare(rank(a), rank(b))
	})
	return l[keep:]
}

func (c *Controller) startDrain(i *store.Instance, now time.Time) {
	if !i.Active() {
		return
	}
	if !i.Healthy { // not on any route
		c.stopAfterRoutes(i, now)
		return
	}
	i.Phase, i.DrainAt, i.DrainGen = store.Draining, now, 0
	c.changed = true
}

// stopAfterRoutes drains too: an unhealthy replica may still be on the routes
// that the proxy currently uses.
func (c *Controller) stopAfterRoutes(i *store.Instance, now time.Time) {
	i.Phase, i.DrainAt, i.DrainGen = store.Draining, now, 0
	c.changed = true
}

// place creates an instance on a suitable machine. n is the release of a
// replica; a build passes its deploy instead.
func (c *Controller) place(a *store.App, n int, d *store.Deploy, now time.Time) *store.Instance {
	req := scheduler.Request{Memory: c.set.BuildMemory, CPU: c.set.BuildCPU}
	volumes := false
	if d != nil && d.Plan.Build == "" {
		req = scheduler.Request{} // the agent only repacks the source; no container runs
	} else if d == nil {
		r := c.release(a, n)
		volumes = len(r.Config.Volumes) > 0
		req = scheduler.Request{Memory: int64(r.Config.Memory), CPU: r.Config.CPU}
		if volumes {
			req.Node = a.Node
		}
	}
	var nodes []scheduler.Node
	for _, name := range slices.Sorted(maps.Keys(c.St.Nodes)) {
		nd := c.St.Nodes[name]
		if nd.Dead {
			continue
		}
		s := scheduler.Node{Name: name, Memory: nd.Memory, CPU: nd.CPU, FreeMemory: nd.Memory, FreeCPU: nd.CPU}
		for _, i := range c.St.Instances {
			if i.Node == name {
				s.FreeMemory -= i.Memory
				s.FreeCPU -= i.CPU
				if i.App == a.Name && i.Active() && !i.IsBuild() {
					s.Replicas++
				}
			}
		}
		nodes = append(nodes, s)
	}
	node, ok := scheduler.Place(nodes, req)
	if !ok {
		return nil
	}
	c.St.Meta.NextID++
	i := &store.Instance{ID: a.Name + "-" + strconv.FormatUint(c.St.Meta.NextID, 36), App: a.Name, Release: n, Node: node,
		Memory: req.Memory, CPU: req.CPU, Phase: store.Starting, CreatedAt: now, Version: c.bump()}
	if d != nil {
		i.Deploy = d.ID
	}
	if volumes && a.Node == "" {
		a.Node = node // from now on the data lives here
	}
	c.St.Instances[i.ID] = i
	return i
}

// drain waits until the proxy has confirmed routes without the instance and
// its last request has finished.
func (c *Controller) drain(now time.Time) {
	for _, i := range c.instances(func(i *store.Instance) bool { return i.Phase == store.Draining && i.DrainGen != 0 }) {
		age := now.Sub(i.DrainAt)
		off := c.set.NoProxy || c.proxy.Gen >= i.DrainGen
		if off && (c.proxy.InFlight[i.ID] == 0 || age > c.set.DrainTimeout) || age > c.set.ProxyTimeout {
			c.stop(i)
		}
	}
}

func (c *Controller) updateRoutes() {
	m := &c.St.Meta
	next := store.Routes{}
	for name, a := range c.St.Apps {
		if a.Deleting {
			continue
		}
		list := []store.Backend{}
		for _, i := range c.replicas(a) {
			if i.Phase == store.Ready && i.Healthy && i.IP != "" {
				list = append(list, store.Backend{ID: i.ID, Node: i.Node, IP: i.IP, Port: c.release(a, i.Release).Config.Port})
			}
		}
		next[name] = list
	}
	if !maps.EqualFunc(m.Routes, next, slices.Equal) {
		m.Routes = next
		m.RouteGen++
		c.changed = true
	}
	for _, i := range c.St.Instances {
		if i.Phase == store.Draining && i.DrainGen == 0 {
			i.DrainGen = m.RouteGen
			c.changed = true
		}
	}
}

// delete removes an app once the last of its containers is confirmed gone.
func (c *Controller) delete(a *store.App) {
	left := c.instances(func(i *store.Instance) bool { return i.App == a.Name })
	for _, i := range left {
		c.stop(i)
	}
	for id, d := range c.St.Deploys {
		if d.App == a.Name {
			delete(c.St.Deploys, id)
			c.changed = true
		}
	}
	if len(left) > 0 {
		return
	}
	for k, r := range c.St.Releases {
		if r.App == a.Name {
			delete(c.St.Releases, k)
		}
	}
	delete(c.St.Apps, a.Name)
	c.changed = true
}

// autoscale changes the replica count in proportion to the measured load.
func (c *Controller) autoscale(a *store.App, now time.Time) {
	if a.Stable == 0 || a.Target != 0 || a.Replicas == 0 {
		return
	}
	r := c.release(a, a.Stable)
	s := r.Config.Autoscale
	if s == nil {
		return
	}
	want := min(max(a.Replicas, s.Min), s.Max)
	healthy, cpu := 0, 0.0
	for _, i := range c.replicas(a) {
		if o := c.obs[i.ID]; o != nil && i.Healthy {
			healthy++
			cpu += o.CPU
		}
	}
	if want == a.Replicas && healthy == a.Replicas {
		load := 0.0 // 1 means exactly on target
		if s.CPU > 0 {
			load = max(load, cpu/float64(healthy)/r.Config.CPU*100/s.CPU)
		}
		if s.RPS > 0 {
			load = max(load, c.proxy.Rate[a.Name]/float64(healthy)/s.RPS)
		}
		if load > 1.1 || load < 0.9 { // small deviations are noise
			want = min(max(int(math.Ceil(float64(healthy)*load)), s.Min), s.Max)
		}
		wait := c.set.ScaleUpWait
		if want < a.Replicas {
			wait = c.set.ScaleDownWait
		}
		if now.Sub(a.LastScale) < wait {
			return
		}
	}
	if want != a.Replicas {
		a.Replicas, a.LastScale = want, now
		c.changed = true
	}
}
