// Package api is the control plane: the HTTP API for users, the endpoints for
// agents, the git receiver and the loops that drive the reconciler.
package api

import (
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/build"
	"github.com/Diptyajeet/tiny-cloud/internal/store"
)

// App is what users see of an app.
type App struct {
	Name      string        `json:"name"`
	URL       string        `json:"url"`
	Release   int           `json:"release"`
	Rolling   int           `json:"rolling,omitempty"`
	Replicas  int           `json:"replicas"`
	Healthy   int           `json:"healthy"`
	Node      string        `json:"volume_node,omitempty"`
	Problem   string        `json:"problem,omitempty"`
	LastCrash string        `json:"last_crash,omitempty"`
	Rate      float64       `json:"requests_per_second"`
	Config    *build.Config `json:"config,omitempty"`
	Instances []Instance    `json:"instances"`
	Deploy    *Deploy       `json:"last_deploy,omitempty"`
}

// Instance is one replica.
type Instance struct {
	ID        string    `json:"id"`
	Release   int       `json:"release"`
	Node      string    `json:"node"`
	Phase     string    `json:"phase"`
	Healthy   bool      `json:"healthy"`
	CPU       float64   `json:"cpu"`
	Memory    int64     `json:"memory"`
	CreatedAt time.Time `json:"created_at"`
}

// Deploy is the progress of one deploy.
type Deploy struct {
	ID        string            `json:"id"`
	App       string            `json:"app"`
	Phase     store.DeployPhase `json:"phase"`
	Reason    string            `json:"reason"`
	Release   int               `json:"release,omitempty"`
	Error     string            `json:"error,omitempty"`
	Waiting   string            `json:"waiting,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
	DoneAt    time.Time         `json:"done_at,omitzero"`
}

// Release is one entry of an app's history.
type Release struct {
	Number    int       `json:"number"`
	Commit    string    `json:"commit,omitempty"`
	Reason    string    `json:"reason"`
	CreatedAt time.Time `json:"created_at"`
	Current   bool      `json:"current,omitempty"`
}

// Node is a machine.
type Node struct {
	Name       string    `json:"name"`
	Online     bool      `json:"online"`
	Memory     int64     `json:"memory"`
	MemoryUsed int64     `json:"memory_assigned"`
	CPU        float64   `json:"cpu"`
	CPUUsed    float64   `json:"cpu_assigned"`
	Containers int       `json:"containers"`
	LastSeen   time.Time `json:"last_seen"`
}

// ScaleRequest changes the number of replicas.
type ScaleRequest struct {
	Replicas int `json:"replicas"`
}

// RollbackRequest names a release; zero means the previous one.
type RollbackRequest struct {
	Release int `json:"release"`
}

// JoinToken lets one machine join.
type JoinToken struct {
	Token   string    `json:"token"`
	Expires time.Time `json:"expires"`
	Server  string    `json:"server"`
}

// HookRequest is sent by the git hook after a push.
type HookRequest struct {
	Commit string `json:"commit"`
}
