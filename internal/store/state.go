// Package store holds the control plane's durable state.
package store

import (
	"fmt"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/build"
)

// State is everything the control plane has to remember. Observations that
// agents and the proxy repeat all the time are deliberately not part of it.
type State struct {
	Meta      Meta                 `json:"meta"`
	Apps      map[string]*App      `json:"apps"`
	Releases  map[string]*Release  `json:"releases"` // key: ReleaseKey
	Deploys   map[string]*Deploy   `json:"deploys"`
	Instances map[string]*Instance `json:"instances"`
	Nodes     map[string]*Node     `json:"nodes"`
}

// Meta holds counters. They only ever grow.
type Meta struct {
	Version  uint64 `json:"version"`   // grows with every change to what agents should run
	NextID   uint64 `json:"next_id"`   // for deploys and instances
	RouteGen uint64 `json:"route_gen"` // grows with every change to Routes
	Routes   Routes `json:"routes"`
}

// Routes maps an app to the containers that receive its traffic.
type Routes map[string][]Backend

// Backend is one routable container.
type Backend struct {
	ID   string `json:"id"`
	Node string `json:"node"`
	IP   string `json:"ip"`
	Port int    `json:"port"`
}

// NewState returns an empty state.
func NewState() *State {
	return &State{Apps: map[string]*App{}, Releases: map[string]*Release{}, Deploys: map[string]*Deploy{},
		Instances: map[string]*Instance{}, Nodes: map[string]*Node{}, Meta: Meta{Routes: Routes{}}}
}

// App is a deployed application.
type App struct {
	Name        string    `json:"name"`
	CreatedAt   time.Time `json:"created_at"`
	Replicas    int       `json:"replicas"`
	Stable      int       `json:"stable"` // release that serves traffic, 0 before the first success
	Target      int       `json:"target"` // release being rolled out, 0 when there is none
	LastRelease int       `json:"last_release"`
	Node        string    `json:"node,omitempty"` // machine holding the app's volumes
	Deleting    bool      `json:"deleting,omitempty"`
	Failures    int       `json:"failures,omitempty"`   // crashes in a row
	NextStart   time.Time `json:"next_start,omitzero"`  // backoff after a crash
	LastScale   time.Time `json:"last_scale,omitzero"`  // for the autoscaler's cooldown
	Problem     string    `json:"problem,omitempty"`    // why the app is not as desired
	LastCrash   string    `json:"last_crash,omitempty"` // why a container last stopped by itself
}

// Release is immutable: what was built and how to run it.
type Release struct {
	App       string       `json:"app"`
	Number    int          `json:"number"`
	Commit    string       `json:"commit,omitempty"`
	Reason    string       `json:"reason"`
	Image     string       `json:"image"`    // pinned by digest
	Artifact  string       `json:"artifact"` // digest of the build output
	Config    build.Config `json:"config"`
	Plan      build.Plan   `json:"plan"`
	CreatedAt time.Time    `json:"created_at"`
}

// ReleaseKey is the map key of a release.
func ReleaseKey(app string, n int) string { return fmt.Sprintf("%s/%06d", app, n) }

// DeployPhase is the progress of a deploy.
type DeployPhase string

const (
	Queued    DeployPhase = "queued"
	Building  DeployPhase = "building"
	Rolling   DeployPhase = "rolling"
	Succeeded DeployPhase = "succeeded"
	Failed    DeployPhase = "failed"
)

// Deploy is an accepted request to change the running release. Release is zero
// until the build has finished.
type Deploy struct {
	ID        string       `json:"id"`
	Seq       uint64       `json:"seq"`
	App       string       `json:"app"`
	Reason    string       `json:"reason"`
	Commit    string       `json:"commit,omitempty"`
	Config    build.Config `json:"config"`
	Plan      build.Plan   `json:"plan"`
	Phase     DeployPhase  `json:"phase"`
	Release   int          `json:"release,omitempty"`
	Attempts  int          `json:"attempts,omitempty"`
	Error     string       `json:"error,omitempty"`
	Waiting   string       `json:"waiting,omitempty"` // why a queued deploy does not start
	CreatedAt time.Time    `json:"created_at"`
	RollAt    time.Time    `json:"roll_at,omitzero"`
	DoneAt    time.Time    `json:"done_at,omitzero"`
}

// Done reports whether the deploy has reached a final phase.
func (d *Deploy) Done() bool { return d.Phase == Succeeded || d.Phase == Failed }

// InstancePhase is where a container is in its life.
type InstancePhase string

const (
	Starting InstancePhase = "starting" // assigned, not yet healthy
	Ready    InstancePhase = "ready"    // has been healthy
	Draining InstancePhase = "draining" // off the routes, finishing requests
	Stopping InstancePhase = "stopping" // the agent should remove it
	Lost     InstancePhase = "lost"     // its machine disappeared; it may still run
)

// Instance is one container assigned to one machine: a replica, or a build
// when Deploy is set. Its memory counts against the machine until the agent
// has confirmed that the container is gone.
type Instance struct {
	ID        string        `json:"id"`
	App       string        `json:"app"`
	Release   int           `json:"release,omitempty"`
	Deploy    string        `json:"deploy,omitempty"`
	Node      string        `json:"node"`
	Memory    int64         `json:"memory"`
	CPU       float64       `json:"cpu"`
	Phase     InstancePhase `json:"phase"`
	Healthy   bool          `json:"healthy,omitempty"`
	IP        string        `json:"ip,omitempty"`
	CreatedAt time.Time     `json:"created_at"`
	ReadyAt   time.Time     `json:"ready_at,omitzero"`
	DrainAt   time.Time     `json:"drain_at,omitzero"`
	DrainGen  uint64        `json:"drain_gen,omitempty"` // first routes without this instance
	Version   uint64        `json:"version"`             // first version that includes it
	StopVer   uint64        `json:"stop_ver,omitempty"`  // first version without it
}

// IsBuild reports whether the instance is a build job.
func (i *Instance) IsBuild() bool { return i.Deploy != "" }

// Active reports whether the instance counts as a replica.
func (i *Instance) Active() bool { return i.Phase == Starting || i.Phase == Ready }

// Wanted reports whether the agent should keep it running.
func (i *Instance) Wanted() bool { return i.Active() || i.Phase == Draining }

// Node is a machine that has joined.
type Node struct {
	Name     string    `json:"name"`
	JoinedAt time.Time `json:"joined_at"`
	Key      string    `json:"key,omitempty"` // id of the only public key accepted for this name
	Memory   int64     `json:"memory"`        // bytes available to containers
	CPU      float64   `json:"cpu"`
	Addr     string    `json:"addr"`   // the agent's mutual-TLS address
	Direct   bool      `json:"direct"` // the proxy can reach container addresses itself
	Dead     bool      `json:"dead,omitempty"`
}
