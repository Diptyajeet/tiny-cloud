// Package itest holds tests that need root, real images and a network.
package itest

import (
	"bytes"
	"context"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Diptyajeet/tiny-cloud/internal/image"
	"github.com/Diptyajeet/tiny-cloud/internal/network"
	rt "github.com/Diptyajeet/tiny-cloud/internal/runtime"
	"github.com/Diptyajeet/tiny-cloud/internal/testutil"
)

const (
	alpine = "alpine:3.22"
	mirror = "mirror.gcr.io" // avoids Docker Hub's rate limit on shared CI machines
)

func TestAlpineNetworkingAndCleanup(t *testing.T) {
	testutil.Privileged(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	dir := testutil.DataDir(t)
	node := network.Node{Bridge: "tcitest0", Table: "tcitest", Subnet: netip.MustParsePrefix("10.213.7.0/24")}
	changed, err := network.Setup(node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := network.Teardown(node, changed); err != nil {
			t.Error(err)
		}
		if err := network.Teardown(node, false); err != nil {
			t.Errorf("second teardown: %v", err)
		}
		if _, err := os.Stat("/sys/class/net/" + node.Bridge); err == nil {
			t.Error("bridge left behind")
		}
		if out, _ := exec.Command("nft", "list", "tables").Output(); bytes.Contains(out, []byte(node.Table)) {
			t.Error("firewall table left behind")
		}
	})
	if again, err := network.Setup(node); err != nil || again {
		t.Fatalf("setup is not idempotent: %v %v", again, err)
	}
	store, err := image.NewStore(filepath.Join(dir, "images"), runtime.GOARCH, rt.IDBase, &image.Client{Mirror: mirror})
	if err != nil {
		t.Fatal(err)
	}
	img, err := store.Pull(ctx, alpine, func(s string) { t.Log(s) })
	if err != nil {
		t.Fatal(err)
	}
	self := testutil.Build(t, "github.com/Diptyajeet/tiny-cloud/cmd/tcloud", filepath.Join(dir, "tcloud"))
	r, err := rt.New(filepath.Join(dir, "containers"), "tctest-net", self)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	used := map[netip.Addr]bool{}
	start := func(id string, script string) string {
		ip, err := node.Allocate(used)
		if err != nil {
			t.Fatal(err)
		}
		used[ip] = true
		s := rt.Spec{ID: id, Hostname: id, Layers: store.LayerPaths(img), Args: []string{"/bin/sh", "-c", script},
			Env: img.Config.Config.Env, Memory: 64 << 20, CPU: 1, Pids: 32, DNS: network.Nameservers(),
			Endpoint: &network.Endpoint{Bridge: node.Bridge, HostIf: "tci" + id, IP: ip, Bits: 24, Gateway: node.Gateway()}}
		if err := r.Create(s); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := r.Delete(context.Background(), id); err != nil {
				t.Error(err)
			}
			if _, err := os.Stat("/sys/class/net/tci" + id); err == nil {
				t.Error("veth left behind")
			}
		})
		if err := r.Start(ctx, id, nil); err != nil {
			t.Fatal(err)
		}
		return ip.String()
	}
	logs := func(id string) string {
		b, _ := os.ReadFile(r.LogPath(id))
		return string(b)
	}
	ip := start("srv", `echo started; while true; do echo hello-from-srv | nc -l -p 8000; done`)
	testutil.Eventually(t, 10*time.Second, "server", func() bool { return strings.Contains(logs("srv"), "started") })
	// A new container gets an address that was in use a moment ago. Hosts
	// remember which interface an address belonged to for half a minute, unless
	// the bridge is empty in between, so another container keeps running.
	start("other", "sleep 600")
	reach := func() error {
		var err error
		for range 15 {
			var conn net.Conn
			if conn, err = net.DialTimeout("tcp", ip+":8000", 200*time.Millisecond); err == nil {
				return conn.Close()
			}
			time.Sleep(100 * time.Millisecond)
		}
		return err
	}
	if err := reach(); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(ctx, "srv"); err != nil {
		t.Fatal(err)
	}
	delete(used, netip.MustParseAddr(ip))
	if again := start("srv2", `echo started; while true; do echo hello-from-srv | nc -l -p 8000; done`); again != ip {
		t.Fatalf("got %s, want the address %s again", again, ip)
	}
	if err := reach(); err != nil {
		t.Errorf("a reused address is not reachable: %v", err)
	}
	start("cli", `. /etc/os-release; echo "os=$ID"
		for i in 1 2 3 4 5 6 7 8 9 10; do nc -w 2 `+ip+` 8000 </dev/null && break; sleep 0.2; done
		wget -T 15 -qO- https://example.com | grep -i -o '<title>.*</title>'
		nc -w 2 -z `+node.Gateway().String()+` 22 && echo HOST-REACHABLE
		echo done`)
	info, err := r.Wait(ctx, "cli")
	out := logs("cli")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"os=alpine", "hello-from-srv", "Example Domain", "done"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(out, "HOST-REACHABLE") {
		t.Error("the firewall lets containers reach the host")
	}
	if t.Failed() {
		t.Logf("%+v\n%s", info, out)
	}
}
