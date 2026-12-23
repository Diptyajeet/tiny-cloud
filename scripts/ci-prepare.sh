#!/bin/sh
# Only for disposable CI machines. The preinstalled Docker sets the kernel's
# FORWARD policy to DROP, which would also drop this project's traffic.
set -eu
[ -n "${SUDO_USER:-}" ] && [ -d /home/runner ] || { echo "CI runners only" >&2; exit 1; }
systemctl stop docker.socket docker containerd 2>/dev/null || true
command -v nft >/dev/null || { apt-get update -q && apt-get install -yq nftables; }
nft flush ruleset
uname -r; stat -fc 'cgroup filesystem: %T' /sys/fs/cgroup; nft --version
