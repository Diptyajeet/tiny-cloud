// Package agent runs on every machine. It asks the control plane what the
// machine should run, makes that happen and reports what is running.
package agent

import (
	"log/slog"
	"net/netip"
)

// Options configure an agent.
type Options struct {
	Dir       string // state, images, volumes and containers
	Name      string
	Server    string // control plane host:port
	Token     string // join token, needed once
	Listen    string // address for the proxy and the control plane
	Advertise string // address others use to reach Listen
	Direct    bool   // the proxy runs on this machine
	Bridge    string
	Subnet    netip.Prefix
	Cgroup    string
	Memory    int64 // bytes offered to containers
	CPU       float64
	Mirror    string // registry mirror for Docker Hub
	Self      string // path of the tcloud binary
	Log       *slog.Logger
}
