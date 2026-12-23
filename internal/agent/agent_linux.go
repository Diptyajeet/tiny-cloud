package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Diptyajeet/tiny-cloud/internal/image"
	"github.com/Diptyajeet/tiny-cloud/internal/network"
	"github.com/Diptyajeet/tiny-cloud/internal/reconcile"
	"github.com/Diptyajeet/tiny-cloud/internal/runtime"
	"github.com/Diptyajeet/tiny-cloud/internal/wire"
)

const (
	syncEvery = 500 * time.Millisecond
	stopGrace = 10 * time.Second
	gcEvery   = time.Hour
	keepImage = 24 * time.Hour
)

// saved is the agent's small durable state.
type saved struct {
	Boot       uint64 `json:"boot"`       // starts of this agent, orders reports
	Seen       uint64 `json:"seen"`       // newest version acted on
	Forwarding bool   `json:"forwarding"` // this agent switched ip_forward on
}

type agent struct {
	Options
	rt    *runtime.Runtime
	store *image.Store
	node  network.Node
	link  *link
	kick  chan struct{}
	ipMu  sync.Mutex // from choosing an address to recording it on disk

	mu      sync.Mutex
	st      saved
	seq     uint64
	workers map[string]*worker
	used    map[string]time.Time // images, for garbage collection
}

func (o Options) network() network.Node {
	return network.Node{Bridge: o.Bridge, Table: strings.ReplaceAll(o.Bridge, "-", "_"), Subnet: o.Subnet}
}

func open(o Options) (*agent, error) {
	for _, d := range []string{o.Dir, filepath.Join(o.Dir, "volumes"), filepath.Join(o.Dir, "cache"), filepath.Join(o.Dir, "builds")} {
		if err := os.MkdirAll(d, 0o711); err != nil {
			return nil, err
		}
		if err := os.Chmod(d, 0o711); err != nil {
			return nil, err
		}
	}
	// Volumes and logs of apps are nobody else's business: only host root and
	// container root may even pass through this directory.
	if err := errors.Join(os.Chown(o.Dir, 0, runtime.IDBase), os.Chmod(o.Dir, 0o710)); err != nil {
		return nil, err
	}
	rt, err := runtime.New(filepath.Join(o.Dir, "containers"), o.Cgroup, o.Self)
	if err != nil {
		return nil, err
	}
	a := &agent{Options: o, rt: rt, node: o.network(), kick: make(chan struct{}, 1), workers: map[string]*worker{}, used: map[string]time.Time{}}
	b, err := os.ReadFile(a.stateFile())
	if err == nil {
		err = json.Unmarshal(b, &a.st)
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return a, err
}

func (a *agent) stateFile() string { return filepath.Join(a.Dir, "agent.json") }

// save must be called with mu held, or before other goroutines exist.
func (a *agent) save() error {
	b, err := json.Marshal(a.st)
	if err != nil {
		return err
	}
	return writeFile(a.stateFile(), b, 0o600)
}

func writeFile(name string, b []byte, mode os.FileMode) error {
	f, err := os.OpenFile(name+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(name+".tmp", name)
}

// Run is the agent process. When ctx ends it returns at once and leaves the
// containers running; the next start picks them up again.
func Run(ctx context.Context, o Options) error {
	a, err := open(o)
	if err != nil {
		return err
	}
	if a.link, err = connect(ctx, o); err != nil {
		return err
	}
	changed, err := network.Setup(a.node)
	if err != nil {
		return err
	}
	a.st.Forwarding = a.st.Forwarding || changed
	a.st.Boot++
	if err := a.save(); err != nil {
		return err
	}
	if a.store, err = image.NewStore(filepath.Join(a.Dir, "images"), goruntime.GOARCH, runtime.IDBase, &image.Client{Mirror: a.Mirror}); err != nil {
		return err
	}
	if err := a.recover(ctx); err != nil {
		return err
	}
	errs := make(chan error, 1)
	stop, err := a.serve(errs)
	if err != nil {
		return err
	}
	defer stop()
	a.Log.Info("agent running", "node", a.Name, "listen", a.Listen, "memory_mb", a.Memory>>20, "cpu", a.CPU, "recovered", len(a.workers))
	sync, gc := time.NewTicker(syncEvery), time.NewTicker(gcEvery)
	defer sync.Stop()
	defer gc.Stop()
	online := true
	for {
		err := a.sync(ctx)
		if ctx.Err() != nil {
			return nil
		}
		var se *wire.StatusError
		if errors.As(err, &se) && se.Code == http.StatusForbidden {
			return fmt.Errorf("the control plane no longer accepts this machine: %w", err)
		}
		if (err == nil) != online {
			online = err == nil
			a.Log.Warn("connection to the control plane changed", "online", online, "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-errs:
			return err
		case <-sync.C:
		case <-a.kick:
		case <-gc.C:
			go a.collect() // may wait for a long pull; reports must not
			if err := a.link.renew(ctx); err != nil {
				a.Log.Error("could not renew the certificate", "error", err)
			}
		}
	}
}

// Cleanup removes every container, interface, cgroup and firewall rule of this
// agent. Images and volumes are files below Dir and stay.
func Cleanup(ctx context.Context, o Options) error {
	a, err := open(o)
	if err != nil {
		return err
	}
	list, err := a.rt.List()
	if err != nil {
		return err
	}
	var errs []error
	for _, c := range list {
		errs = append(errs, a.rt.Stop(ctx, c.ID, stopGrace), a.rt.Delete(ctx, c.ID))
	}
	errs = append(errs, a.rt.Close(), network.Teardown(a.node, a.st.Forwarding))
	if err := errors.Join(errs...); err != nil {
		return err
	}
	a.st.Forwarding = false
	return a.save()
}

func (a *agent) wake() {
	select {
	case a.kick <- struct{}{}:
	default:
	}
}

// sync sends a complete report and applies the complete answer.
func (a *agent) sync(ctx context.Context) error {
	r := a.report()
	var reply wire.SyncReply
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := a.link.call(ctx, http.MethodPost, "/v1/sync", r, &reply); err != nil {
		return err
	}
	return a.apply(reply)
}

func (a *agent) report() reconcile.Report {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seq++
	r := reconcile.Report{Node: a.Name, Seq: a.st.Boot<<32 | a.seq, Seen: a.st.Seen, Memory: a.Memory, CPU: a.CPU,
		Addr: a.Advertise, Direct: a.Direct}
	for _, w := range a.workers {
		if w.item.State == reconcile.Running {
			s, now := a.rt.Stats(w.ID), time.Now()
			if el := now.Sub(w.statsAt); el > time.Second {
				if !w.statsAt.IsZero() && s.CPUTime >= w.stats.CPUTime {
					w.item.CPU = float64(s.CPUTime-w.stats.CPUTime) / float64(el)
				}
				w.stats, w.statsAt = s, now
				w.item.Memory = s.MemoryBytes
			}
		}
		r.Items = append(r.Items, w.item)
	}
	return r
}

func (a *agent) apply(r wire.SyncReply) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Version < a.st.Seen {
		return nil // late answer
	}
	if r.Version > a.st.Seen {
		// Recorded before acting: after a crash an older answer must not
		// bring back what this one stops.
		old := a.st.Seen
		a.st.Seen = r.Version
		if err := a.save(); err != nil {
			a.st.Seen = old
			return err
		}
	}
	want := map[string]bool{}
	for _, as := range r.Want {
		want[as.ID] = true
		if a.workers[as.ID] == nil {
			a.launch(as)
		}
	}
	for id, w := range a.workers {
		if !want[id] && !w.stopping {
			w.stopping = true
			go a.stop(w)
		}
	}
	return nil
}

// recover takes over containers that an earlier agent started. Health is
// checked before the first report, so a restart does not disturb the routes.
func (a *agent) recover(ctx context.Context) error {
	list, err := a.rt.List()
	if err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(a.Dir, "builds")); err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(a.Dir, "builds"), 0o711); err != nil {
		return err
	}
	var wg sync.WaitGroup
	for _, c := range list {
		var as wire.Assignment
		if err := json.Unmarshal([]byte(c.Spec.Labels["assignment"]), &as); err != nil || as.Build || c.Status == runtime.Created {
			// Half-made containers and builds start over.
			if err := a.rt.Delete(ctx, c.ID); err != nil {
				return err
			}
			continue
		}
		w := a.newWorker(as)
		w.item.State = reconcile.Running
		if c.Spec.Endpoint != nil {
			w.item.IP = c.Spec.Endpoint.IP.String()
		}
		wg.Go(func() {
			for range 3 {
				if checkHealth(w.ctx, w.item.IP, as.Config) == nil {
					w.item.Healthy = true
					return
				}
			}
		})
	}
	wg.Wait()
	for _, w := range a.workers {
		go func() { defer close(w.done); a.watch(w) }()
	}
	return nil
}

func (a *agent) collect() {
	keep := image.Usage{}
	a.mu.Lock()
	for ref, t := range a.used {
		if time.Since(t) < keepImage {
			keep.Images = append(keep.Images, ref)
		} else {
			delete(a.used, ref)
		}
	}
	for _, w := range a.workers {
		keep.Images = append(keep.Images, w.Image)
		if d := image.Digest(w.Artifact); d.Validate() == nil {
			keep.Layers = append(keep.Layers, "app-"+d.Hex())
		}
	}
	a.mu.Unlock()
	list, err := a.rt.List()
	if err != nil {
		a.Log.Error("garbage collection", "error", err)
		return
	}
	for _, c := range list {
		for _, l := range c.Spec.Layers {
			keep.Layers = append(keep.Layers, filepath.Base(l))
		}
	}
	n, err := a.store.GC(keep)
	a.Log.Info("garbage collection", "layers_removed", n, "error", err)
}

func (a *agent) endpoint(id string, used map[netip.Addr]bool) (*network.Endpoint, error) {
	ip, err := a.node.Allocate(used)
	if err != nil {
		return nil, err
	}
	// Interface names are global on a machine, container ids are not: another
	// agent on it may belong to another cluster.
	h := sha256.Sum256([]byte(a.Bridge + "/" + id))
	return &network.Endpoint{Bridge: a.node.Bridge, HostIf: "tcv" + hex.EncodeToString(h[:6]), IP: ip,
		Bits: a.node.Subnet.Bits(), Gateway: a.node.Gateway()}, nil
}

// create picks a free address and creates the container in one step, so that
// two containers can never get the same one.
func (a *agent) create(s runtime.Spec) (runtime.Spec, error) {
	a.ipMu.Lock()
	defer a.ipMu.Unlock()
	list, err := a.rt.List()
	if err != nil {
		return s, err
	}
	used := map[netip.Addr]bool{}
	for _, c := range list {
		if c.Spec.Endpoint != nil {
			used[c.Spec.Endpoint.IP] = true
		}
	}
	if s.Endpoint, err = a.endpoint(s.ID, used); err != nil {
		return s, err
	}
	s.DNS = network.Nameservers()
	return s, a.rt.Create(s)
}

// Capacity returns the machine's memory and processors.
func Capacity() (memory int64, cpu float64) {
	var si unix.Sysinfo_t
	if unix.Sysinfo(&si) == nil {
		memory = int64(si.Totalram) * int64(si.Unit)
	}
	return memory, float64(goruntime.NumCPU())
}
