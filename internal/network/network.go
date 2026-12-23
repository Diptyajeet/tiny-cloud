// Package network connects containers to a Linux bridge.
//
// Every node owns one bridge, one IPv4 subnet and one nftables table. Nothing
// is ever added to a table that belongs to somebody else, so removing the
// project's table removes every firewall rule the project created.
package network

import (
	"fmt"
	"net/netip"
)

// Node describes the network that belongs to one agent.
type Node struct {
	Bridge string // bridge interface name, at most 15 bytes
	Subnet netip.Prefix
	Table  string // nftables table name
}

// Gateway is the first usable address; the bridge holds it.
func (n Node) Gateway() netip.Addr { return n.Subnet.Masked().Addr().Next() }

// Validate rejects names that could not be safely placed in an nft script.
func (n Node) Validate() error {
	if !safeName(n.Bridge, 15) || !safeName(n.Table, 31) {
		return fmt.Errorf("network: invalid bridge %q or table %q", n.Bridge, n.Table)
	}
	if !n.Subnet.IsValid() || !n.Subnet.Addr().Is4() || n.Subnet.Bits() > 29 || n.Subnet.Bits() < 16 {
		return fmt.Errorf("network: subnet %v must be IPv4 between /16 and /29", n.Subnet)
	}
	return nil
}

func safeName(s string, max int) bool {
	if s == "" || len(s) > max {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

// Endpoint is one container's attachment to the bridge.
type Endpoint struct {
	Bridge  string     `json:"bridge"`
	HostIf  string     `json:"host_if"`
	IP      netip.Addr `json:"ip"`
	Bits    int        `json:"bits"`
	Gateway netip.Addr `json:"gateway"`
}

// Allocate returns the lowest free address in the subnet. It is a pure
// function of the addresses in use, so there is no lease database to corrupt:
// the container state directories are the only source of truth.
func (n Node) Allocate(used map[netip.Addr]bool) (netip.Addr, error) {
	p := n.Subnet.Masked()
	gw := n.Gateway()
	for a := gw.Next(); p.Contains(a); a = a.Next() {
		if !p.Contains(a.Next()) { // broadcast address
			break
		}
		if !used[a] {
			return a, nil
		}
	}
	return netip.Addr{}, fmt.Errorf("network: no free addresses in %v", p)
}
