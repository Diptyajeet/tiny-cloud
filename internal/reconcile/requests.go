package reconcile

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/build"
	"github.com/Diptyajeet/tiny-cloud/internal/store"
)

// Errors that API handlers translate for users.
var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
)

const keepDeploys = 30

// App returns an app that is not being deleted.
func (c *Controller) App(name string) (*store.App, error) {
	a := c.St.Apps[name]
	if a == nil || a.Deleting {
		return nil, fmt.Errorf("app %q: %w", name, ErrNotFound)
	}
	return a, nil
}

// CreateApp registers a name.
func (c *Controller) CreateApp(name string, now time.Time) (*store.App, error) {
	if !build.ValidName(name) {
		return nil, fmt.Errorf("invalid app name %.60q", name)
	}
	if c.St.Apps[name] != nil {
		return nil, fmt.Errorf("app %q already exists or is still being deleted: %w", name, ErrConflict)
	}
	a := &store.App{Name: name, CreatedAt: now, Replicas: 1}
	c.St.Apps[name] = a
	c.changed = true
	return a, nil
}

// DeleteApp marks an app for removal.
func (c *Controller) DeleteApp(name string) error {
	a, err := c.App(name)
	if err != nil {
		return err
	}
	a.Deleting = true
	c.bump()
	return nil
}

func (c *Controller) newDeploy(a *store.App, d store.Deploy, now time.Time) *store.Deploy {
	c.St.Meta.NextID++
	d.Seq = c.St.Meta.NextID
	d.ID = "d" + strconv.FormatUint(d.Seq, 36)
	d.App, d.Phase, d.CreatedAt = a.Name, store.Queued, now
	c.St.Deploys[d.ID] = &d
	c.changed = true
	var done []*store.Deploy
	for _, x := range c.St.Deploys {
		if x.App == a.Name && x.Done() {
			done = append(done, x)
		}
	}
	slices.SortFunc(done, func(x, y *store.Deploy) int { return cmp.Compare(y.Seq, x.Seq) })
	for _, x := range done[min(len(done), keepDeploys):] {
		delete(c.St.Deploys, x.ID)
	}
	return &d
}

// Push accepts source code for deployment. Once the caller has saved the state
// the deploy survives any crash.
func (c *Controller) Push(name, commit string, cfg build.Config, p build.Plan, now time.Time) (*store.Deploy, error) {
	a, err := c.App(name)
	if err != nil {
		return nil, err
	}
	if a.Node != "" && len(cfg.Volumes) == 0 {
		return nil, errors.New("the running release uses volumes and this one does not; delete the app first if its data is no longer needed")
	}
	if a.Stable != 0 && a.Node == "" && len(cfg.Volumes) > 0 && a.Replicas > 1 {
		return nil, errors.New("scale the app to 1 replica before adding a volume")
	}
	if a.Stable == 0 {
		a.Replicas = cfg.Replicas
	} else if last := c.release(a, a.Stable); last.Config.Replicas != cfg.Replicas {
		// The file changed. Otherwise "tcloud scale" keeps the last word.
		a.Replicas = cfg.Replicas
	}
	return c.newDeploy(a, store.Deploy{Reason: "push", Commit: commit, Config: cfg, Plan: p}, now), nil
}

// Rollback deploys an older release again; zero means the one before.
func (c *Controller) Rollback(name string, to int, now time.Time) (*store.Deploy, error) {
	a, err := c.App(name)
	if err != nil {
		return nil, err
	}
	if a.Stable == 0 {
		return nil, fmt.Errorf("app %q has no working release: %w", name, ErrConflict)
	}
	if to == 0 {
		for _, d := range c.St.Deploys {
			if d.App == name && d.Phase == store.Succeeded && d.Release < a.Stable && d.Release > to {
				to = d.Release
			}
		}
		if to == 0 {
			return nil, fmt.Errorf("app %q has no earlier release: %w", name, ErrNotFound)
		}
	}
	if to == a.Stable {
		return nil, fmt.Errorf("release %d is already running: %w", to, ErrConflict)
	}
	if c.release(a, to) == nil {
		return nil, fmt.Errorf("release %d: %w", to, ErrNotFound)
	}
	return c.newDeploy(a, store.Deploy{Reason: fmt.Sprintf("rollback to release %d", to), Release: to}, now), nil
}

// Redeploy makes a new release from the running one, so that replicas restart
// one by one with changed secrets. It returns nil if nothing runs yet.
func (c *Controller) Redeploy(name, reason string, now time.Time) (*store.Deploy, error) {
	a, err := c.App(name)
	if err != nil || a.Stable == 0 {
		return nil, err
	}
	r := *c.release(a, a.Stable)
	a.LastRelease++
	r.Number, r.Reason, r.CreatedAt = a.LastRelease, reason, now
	c.St.Releases[store.ReleaseKey(name, r.Number)] = &r
	return c.newDeploy(a, store.Deploy{Reason: reason, Commit: r.Commit, Release: r.Number}, now), nil
}

// Scale sets the number of replicas.
func (c *Controller) Scale(name string, n int) error {
	a, err := c.App(name)
	if err != nil {
		return err
	}
	if n < 0 || n > 50 {
		return errors.New("replicas must be between 0 and 50")
	}
	if a.Node != "" && n > 1 {
		return errors.New("an app with volumes can only have 1 replica")
	}
	if a.Replicas != n {
		a.Replicas = n
		c.changed = true
	}
	return nil
}

// Join registers a machine. A known name can only be taken over once the old
// machine is dead, otherwise two agents would fight over it.
func (c *Controller) Join(name, key string, now time.Time) error {
	if !build.ValidName(name) {
		return fmt.Errorf("invalid node name %.60q", name)
	}
	if n := c.St.Nodes[name]; n != nil && !n.Dead {
		return fmt.Errorf("node %q is already connected: %w", name, ErrConflict)
	}
	c.St.Nodes[name] = &store.Node{Name: name, JoinedAt: now, Key: key}
	c.seen[name], c.seq[name] = now, 0
	c.changed = true
	return nil
}

// RemoveNode forgets a dead machine and everything assigned to it.
func (c *Controller) RemoveNode(name string) error {
	n := c.St.Nodes[name]
	if n == nil {
		return fmt.Errorf("node %q: %w", name, ErrNotFound)
	}
	if !n.Dead {
		return fmt.Errorf("node %q is still connected, stop its agent first: %w", name, ErrConflict)
	}
	for id, i := range c.St.Instances {
		if i.Node == name {
			delete(c.St.Instances, id)
		}
	}
	for _, a := range c.St.Apps {
		if a.Node == name {
			a.Node = "" // the owner has decided that the data is gone
		}
	}
	delete(c.St.Nodes, name)
	c.bump()
	return nil
}

// PruneReleases drops old releases, keeping the newest ones and everything
// that is running or about to. The remaining artifacts are returned.
func (c *Controller) PruneReleases(keep int) (artifacts map[string]bool) {
	needed := map[string]bool{}
	for _, i := range c.St.Instances {
		needed[store.ReleaseKey(i.App, i.Release)] = true
	}
	for _, d := range c.St.Deploys {
		if !d.Done() {
			needed[store.ReleaseKey(d.App, d.Release)] = true
		}
	}
	artifacts = map[string]bool{}
	for k, r := range c.St.Releases {
		a := c.St.Apps[r.App]
		if a != nil && r.Number+keep <= a.LastRelease && r.Number != a.Stable && r.Number != a.Target && !needed[k] {
			delete(c.St.Releases, k)
			c.changed = true
			continue
		}
		artifacts[r.Artifact] = true
	}
	return artifacts
}
