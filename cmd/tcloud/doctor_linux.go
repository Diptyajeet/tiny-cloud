package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"

	"golang.org/x/sys/unix"
)

func systemChecks(add func(name string, ok bool, detail, fix string)) {
	var u unix.Utsname
	_ = unix.Uname(&u)
	rel := unix.ByteSliceToString(u.Release[:])
	var major, minor int
	_, _ = fmt.Sscanf(rel, "%d.%d", &major, &minor)
	add("kernel", major > 5 || major == 5 && minor >= 14, rel, "Linux 5.14 or newer is needed (cgroup.kill), this is "+rel)

	b, err := os.ReadFile("/sys/fs/cgroup/cgroup.controllers")
	add("cgroup v2", err == nil, "mounted", "boot with systemd.unified_cgroup_hierarchy=1")
	if err == nil {
		have, missing := strings.Fields(string(b)), []string{}
		for _, c := range []string{"cpu", "memory", "pids"} {
			found := false
			for _, h := range have {
				found = found || h == c
			}
			if !found {
				missing = append(missing, c)
			}
		}
		add("cgroup controllers", len(missing) == 0, "cpu, memory, pids", "missing: "+strings.Join(missing, ", "))
	}
	b, _ = os.ReadFile("/proc/filesystems")
	_, modErr := os.Stat("/sys/module/overlay")
	ok := strings.Contains(string(b), "\toverlay\n") || modErr == nil
	add("overlayfs", ok, "available", "run: sudo modprobe overlay")
	b, err = os.ReadFile("/proc/sys/user/max_user_namespaces")
	add("user namespaces", err == nil && strings.TrimSpace(string(b)) != "0", "enabled", "set the sysctl user.max_user_namespaces to 10000 or more")
	p, err := exec.LookPath("nft")
	add("nftables", err == nil, p, "install the package nftables")
	if os.Geteuid() != 0 {
		add("permissions", true, "not root; that is fine for everything except \"tcloud agent\"", "")
		return
	}
	add("permissions", true, "root", "")
	if out, err := exec.Command("nft", "list", "chain", "ip", "filter", "FORWARD").Output(); err == nil && strings.Contains(string(out), "policy drop") {
		add("forwarding", false, "", "another program (often Docker) drops forwarded packets, so containers will have no internet; "+
			"run: sudo iptables -I DOCKER-USER -i tcloud0 -j ACCEPT && sudo iptables -I DOCKER-USER -o tcloud0 -j ACCEPT")
	} else {
		add("forwarding", true, "not blocked", "")
	}
}
