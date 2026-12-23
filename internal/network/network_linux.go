package network

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

const forwardPath = "/proc/sys/net/ipv4/ip_forward"

// Setup creates the bridge and firewall table. It can be run repeatedly.
// It reports whether it had to switch IPv4 forwarding on.
func Setup(n Node) (changedForwarding bool, err error) {
	if err := n.Validate(); err != nil {
		return false, err
	}
	link, err := netlink.LinkByName(n.Bridge)
	if err != nil {
		if !errors.As(err, new(netlink.LinkNotFoundError)) {
			return false, err
		}
		la := netlink.NewLinkAttrs()
		la.Name = n.Bridge
		if err := netlink.LinkAdd(&netlink.Bridge{LinkAttrs: la}); err != nil {
			return false, fmt.Errorf("create bridge %s: %w", n.Bridge, err)
		}
		if link, err = netlink.LinkByName(n.Bridge); err != nil {
			return false, err
		}
	}
	if link.Type() != "bridge" {
		return false, fmt.Errorf("interface %s exists and is not a bridge", n.Bridge)
	}
	// Without a fixed one, a bridge takes over the lowest hardware address of
	// its ports, so the gateway would change under running containers.
	if hw := hardwareAddr(n.Gateway()); !bytes.Equal(link.Attrs().HardwareAddr, hw) {
		if err := netlink.LinkSetHardwareAddr(link, hw); err != nil {
			return false, fmt.Errorf("hardware address of the bridge: %w", err)
		}
	}
	addr := &netlink.Addr{IPNet: ipnet(n.Gateway(), n.Subnet.Bits())}
	if err := netlink.AddrReplace(link, addr); err != nil {
		return false, fmt.Errorf("address bridge: %w", err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return false, err
	}
	if err := nft(ruleset(n)); err != nil {
		return false, err
	}
	b, err := os.ReadFile(forwardPath)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(string(b)) != "1" {
		if err := os.WriteFile(forwardPath, []byte("1"), 0); err != nil {
			return false, fmt.Errorf("enable ip_forward: %w", err)
		}
		return true, nil
	}
	return false, nil
}

// Teardown removes everything Setup created. Missing objects are not errors.
func Teardown(n Node, restoreForwarding bool) error {
	if err := n.Validate(); err != nil {
		return err
	}
	var errs []error
	if link, err := netlink.LinkByName(n.Bridge); err == nil {
		errs = append(errs, netlink.LinkDel(link))
	}
	// "add" before "delete" makes the delete succeed when the table is absent.
	errs = append(errs, nft(fmt.Sprintf("add table inet %s\ndelete table inet %s\n", n.Table, n.Table)))
	if restoreForwarding {
		errs = append(errs, os.WriteFile(forwardPath, []byte("0"), 0))
	}
	return errors.Join(errs...)
}

// ruleset replaces the whole table in one transaction.
func ruleset(n Node) string {
	return fmt.Sprintf(`add table inet %[1]s
delete table inet %[1]s
table inet %[1]s {
	chain postrouting {
		type nat hook postrouting priority srcnat; policy accept;
		ip saddr %[2]s oifname != "%[3]s" masquerade
	}
	chain input {
		type filter hook input priority filter; policy accept;
		iifname "%[3]s" ct state established,related accept
		iifname "%[3]s" icmp type echo-request accept
		iifname "%[3]s" drop
	}
	chain forward {
		type filter hook forward priority filter; policy accept;
		iifname "%[3]s" ip daddr 169.254.0.0/16 drop
	}
}
`, n.Table, n.Subnet.Masked(), n.Bridge)
}

func nft(script string) error {
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(script)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("nft: %w: %s", err, strings.TrimSpace(out.String()))
	}
	return nil
}

func ipnet(a netip.Addr, bits int) *net.IPNet {
	return &net.IPNet{IP: a.AsSlice(), Mask: net.CIDRMask(bits, 32)}
}

// hardwareAddr derives a locally administered address from an IP address. The
// host and other containers cache which hardware address belongs to an IP
// address; with this rule the cache is still right when the IP is used again.
func hardwareAddr(a netip.Addr) net.HardwareAddr {
	b := a.As4()
	return net.HardwareAddr{0x02, 0x7c, b[0], b[1], b[2], b[3]}
}

// Attach creates a veth pair between the bridge and the network namespace of
// pid, and configures the container's end.
func Attach(pid int, ep Endpoint) (err error) {
	br, err := netlink.LinkByName(ep.Bridge)
	if err != nil {
		return fmt.Errorf("bridge %s: %w", ep.Bridge, err)
	}
	la := netlink.NewLinkAttrs()
	la.Name = ep.HostIf
	la.MasterIndex = br.Attrs().Index
	veth := &netlink.Veth{LinkAttrs: la, PeerName: "eth0", PeerNamespace: netlink.NsPid(pid)}
	if err := netlink.LinkAdd(veth); err != nil {
		return fmt.Errorf("create veth: %w", err)
	}
	defer func() {
		if err != nil {
			_ = Detach(ep)
		}
	}()
	host, err := netlink.LinkByName(ep.HostIf)
	if err != nil {
		return err
	}
	if err := netlink.LinkSetUp(host); err != nil {
		return err
	}

	ns, err := netns.GetFromPid(pid)
	if err != nil {
		return err
	}
	defer ns.Close()
	h, err := netlink.NewHandleAt(ns, unix.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer h.Close()
	lo, err := h.LinkByName("lo")
	if err != nil {
		return err
	}
	if err := h.LinkSetUp(lo); err != nil {
		return err
	}
	eth, err := h.LinkByName("eth0")
	if err != nil {
		return err
	}
	if err := h.LinkSetHardwareAddr(eth, hardwareAddr(ep.IP)); err != nil {
		return err
	}
	if err := h.AddrAdd(eth, &netlink.Addr{IPNet: ipnet(ep.IP, ep.Bits)}); err != nil {
		return err
	}
	if err := h.LinkSetUp(eth); err != nil {
		return err
	}
	return h.RouteAdd(&netlink.Route{LinkIndex: eth.Attrs().Index, Gw: ep.Gateway.AsSlice()})
}

// Detach removes the veth pair. The kernel also removes it when the namespace
// dies, but asynchronously; doing it here makes cleanup deterministic.
func Detach(ep Endpoint) error {
	l, err := netlink.LinkByName(ep.HostIf)
	if err != nil {
		if errors.As(err, new(netlink.LinkNotFoundError)) {
			return nil
		}
		return err
	}
	if err := netlink.LinkDel(l); err != nil && !errors.Is(err, unix.ENODEV) && !errors.Is(err, unix.EINVAL) {
		return err
	}
	return nil
}

// Nameservers returns resolvers a container can reach. Loopback resolvers such
// as systemd-resolved's stub live in the host's namespace, so they are skipped.
func Nameservers() []string {
	for _, f := range []string{"/run/systemd/resolve/resolv.conf", "/etc/resolv.conf"} {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var out []string
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) < 2 || f[0] != "nameserver" {
				continue
			}
			if a, err := netip.ParseAddr(f[1]); err == nil && a.Is4() && !a.IsLoopback() {
				out = append(out, a.String())
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return []string{"1.1.1.1", "8.8.8.8"}
}
