package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/Diptyajeet/tiny-cloud/internal/agent"
	"github.com/Diptyajeet/tiny-cloud/internal/api"
	"github.com/Diptyajeet/tiny-cloud/internal/build"
	"github.com/Diptyajeet/tiny-cloud/internal/proxy"
	"github.com/Diptyajeet/tiny-cloud/internal/reconcile"
)

const (
	defaultData   = "/var/lib/tcloud"
	defaultKey    = "/etc/tcloud/master.key"
	defaultDomain = "localhost"
)

func daemonContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func logger() *slog.Logger { return slog.New(slog.NewTextHandler(os.Stderr, nil)) }

func self() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

func cmdServer(args []string) error {
	f := flags("server")
	o := api.Options{Settings: reconcile.Defaults(), Log: logger()}
	f.StringVar(&o.Dir, "data", defaultData, "data directory")
	f.StringVar(&o.KeyFile, "key-file", defaultKey, "master key for secrets, created on the first start")
	f.StringVar(&o.API, "api-addr", "127.0.0.1:7070", "address of the user API; anything but localhost switches TLS on")
	f.StringVar(&o.Agents, "agent-addr", "127.0.0.1:7071", "address for agents (mutual TLS)")
	hosts := f.String("api-host", "", "comma separated names and addresses for the API certificate")
	f.StringVar(&o.ProxyDir, "proxy-dir", "", "directory shared with the proxy (default <data>/proxy, \"none\" for no proxy)")
	f.StringVar(&o.Domain, "domain", defaultDomain, "apps are served at <app>.<domain>")
	f.StringVar(&o.PublicURL, "public-url", "", "address shown to users, with {app} (default http://{app}.<domain>:8080)")
	mem := f.String("build-memory", "1GB", "memory limit of a build")
	f.Float64Var(&o.Settings.BuildCPU, "build-cpu", 1, "cpu limit of a build")
	if _, err := parse(f, args); err != nil {
		return err
	}
	bm, err := build.ParseBytes(*mem)
	if err != nil {
		return err
	}
	o.Settings.BuildMemory = int64(bm)
	if *hosts != "" {
		o.Hosts = strings.Split(*hosts, ",")
	}
	switch o.ProxyDir {
	case "":
		o.ProxyDir = filepath.Join(o.Dir, "proxy")
	case "none":
		o.ProxyDir, o.Settings.NoProxy = "", true
	}
	o.PublicURL = cmp.Or(o.PublicURL, "http://{app}."+o.Domain+":8080")
	if o.Dir, err = filepath.Abs(o.Dir); err != nil {
		return err
	}
	if o.Self, err = self(); err != nil {
		return err
	}
	s, err := api.Open(o)
	if err != nil {
		return err
	}
	ctx, cancel := daemonContext()
	defer cancel()
	return s.Run(ctx)
}

func cmdProxy(args []string) error {
	f := flags("proxy")
	o := proxy.Options{Log: logger()}
	f.StringVar(&o.Dir, "dir", filepath.Join(defaultData, "proxy"), "directory shared with the control plane")
	f.StringVar(&o.HTTP, "http", "127.0.0.1:8080", "address for HTTP")
	f.StringVar(&o.HTTPS, "https", "127.0.0.1:8443", "address for HTTPS, empty to switch it off")
	f.BoolVar(&o.Redirect, "redirect", false, "send HTTP visitors to HTTPS")
	f.StringVar(&o.ACMEURL, "acme-url", "", "ACME directory, for example https://acme-v02.api.letsencrypt.org/directory (default: a local authority)")
	f.StringVar(&o.ACMEEmail, "acme-email", "", "contact address for the ACME account")
	f.StringVar(&o.ACMERoot, "acme-root", "", "root certificate of a test ACME server")
	if _, err := parse(f, args); err != nil {
		return err
	}
	ctx, cancel := daemonContext()
	defer cancel()
	return proxy.Run(ctx, o)
}

func cmdAgent(args []string) error {
	f := flags("agent")
	o := agent.Options{Log: logger()}
	host, _ := os.Hostname()
	f.StringVar(&o.Dir, "data", "/var/lib/tcloud-agent", "data directory")
	f.StringVar(&o.Name, "name", nodeName(host), "name of this machine")
	f.StringVar(&o.Server, "server", "127.0.0.1:7071", "agent address of the control plane")
	tokenFile := f.String("token-file", "", "file with a join token, needed on the first start")
	f.StringVar(&o.Listen, "listen", "127.0.0.1:7072", "address for the proxy and the control plane (mutual TLS)")
	f.StringVar(&o.Advertise, "advertise", "", "address under which others reach --listen (default: the same)")
	f.BoolVar(&o.Direct, "direct", false, "the proxy runs on this machine and may connect to containers directly")
	f.StringVar(&o.Bridge, "bridge", "tcloud0", "name of the network bridge and the firewall table")
	subnet := f.String("subnet", "10.88.0.0/20", "addresses for containers")
	f.StringVar(&o.Cgroup, "cgroup", "tcloud", "name of the parent cgroup")
	mem := f.String("memory", "", "memory for containers (default: 80% of the machine)")
	f.Float64Var(&o.CPU, "cpu", 0, "processors for containers (default: all)")
	f.StringVar(&o.Mirror, "mirror", "", "registry asked before Docker Hub, for example mirror.gcr.io")
	f.StringVar(&o.Self, "shim", "", "tcloud binary that supervises containers (default: this one)")
	rest, err := parse(f, args)
	if err != nil {
		return err
	}
	if o.Subnet, err = netip.ParsePrefix(*subnet); err != nil {
		return err
	}
	if o.Dir, err = filepath.Abs(o.Dir); err != nil {
		return err
	}
	if o.Self == "" {
		if o.Self, err = self(); err != nil {
			return err
		}
	}
	total, cpus := agent.Capacity()
	o.Memory = total / 10 * 8
	if *mem != "" {
		b, err := build.ParseBytes(*mem)
		if err != nil {
			return err
		}
		if o.Memory = int64(b); total > 0 && o.Memory > total {
			return fmt.Errorf("--memory is more than this machine has (%d MB)", total>>20)
		}
	}
	if o.CPU == 0 {
		o.CPU = cpus
	}
	o.Advertise = cmp.Or(o.Advertise, o.Listen)
	ctx, cancel := daemonContext()
	defer cancel()
	if len(rest) == 1 && rest[0] == "cleanup" {
		return agent.Cleanup(ctx, o)
	}
	if len(rest) > 0 {
		return fmt.Errorf("unknown argument %q", rest[0])
	}
	if h, _, err := net.SplitHostPort(o.Advertise); err != nil || h == "" || h == "0.0.0.0" || h == "::" {
		return errors.New("--advertise needs an address that other machines can connect to")
	}
	if *tokenFile != "" {
		b, err := os.ReadFile(*tokenFile)
		if err != nil && !errors.Is(err, os.ErrNotExist) { // may be gone after joining
			return err
		}
		o.Token = strings.TrimSpace(string(b))
	}
	return agent.Run(ctx, o)
}

// nodeName turns a host name into a valid node name.
func nodeName(h string) string {
	h, _, _ = strings.Cut(strings.ToLower(h), ".")
	h = strings.Trim(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, h), "-")
	if h = h[:min(len(h), 36)]; !build.ValidName(h) {
		h = strings.TrimRight("node-"+h, "-")
	}
	return h
}

func cmdRestore(args []string) error {
	f := flags("restore")
	dir := f.String("data", defaultData, "data directory to create; must be empty")
	key := f.String("key-file", defaultKey, "master key the backup was made with")
	rest, err := parse(f, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 {
		return errors.New("usage: tcloud restore <file>")
	}
	b, err := os.Open(rest[0])
	if err != nil {
		return err
	}
	defer b.Close()
	if err := api.Restore(b, *dir, *key); err != nil {
		return err
	}
	fmt.Printf("Restored to %s. Start the server; agents that already joined reconnect by themselves.\n", *dir)
	return nil
}
