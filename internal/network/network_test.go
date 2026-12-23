package network

import (
	"net/netip"
	"testing"
)

func TestAllocate(t *testing.T) {
	n := Node{Bridge: "tc0", Table: "tcloud", Subnet: netip.MustParsePrefix("10.1.2.0/29")}
	if err := n.Validate(); err != nil {
		t.Fatal(err)
	}
	used := map[netip.Addr]bool{}
	for i := 2; i <= 6; i++ {
		a, err := n.Allocate(used)
		if err != nil {
			t.Fatal(err)
		}
		if want := netip.AddrFrom4([4]byte{10, 1, 2, byte(i)}); a != want {
			t.Fatalf("got %v want %v", a, want)
		}
		used[a] = true
	}
	if a, err := n.Allocate(used); err == nil {
		t.Fatalf("exhausted subnet handed out %v", a)
	}
	delete(used, netip.MustParseAddr("10.1.2.4"))
	if a, _ := n.Allocate(used); a.String() != "10.1.2.4" {
		t.Fatalf("freed address not reused, got %v", a)
	}
}

func TestValidateRejectsInjection(t *testing.T) {
	p := netip.MustParsePrefix("10.1.0.0/24")
	for _, bad := range []string{"", "a b", "x;drop", "x\"", "waytoolongbridgename"} {
		if (Node{Bridge: bad, Table: "t", Subnet: p}).Validate() == nil {
			t.Errorf("accepted bridge %q", bad)
		}
	}
}
