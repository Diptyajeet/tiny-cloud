#!/bin/sh
# Fails if a test run left anything of this project on the machine.
set -u
bad=0
check() { if [ -n "$2" ]; then echo "LEFT BEHIND $1:"; echo "$2"; bad=1; fi; }
check cgroups "$(find /sys/fs/cgroup -maxdepth 2 -type d \( -name 'tctest*' -o -name 'tcloud*' \) 2>/dev/null)"
check mounts "$(grep -E 'tcloud' /proc/mounts || true)"
check interfaces "$(ls /sys/class/net | grep -E '^tc' || true)"
check firewall "$(sudo nft list tables | grep tc || true)"
check processes "$(ps -eo pid,args | grep -E '__(shim|init|exec)' | grep -v grep || true)"
exit $bad
