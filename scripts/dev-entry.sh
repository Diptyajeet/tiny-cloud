#!/bin/sh
# Runs inside the disposable container. A cgroup with children cannot hold
# processes itself, so move everything into a leaf before delegating.
set -eu
mkdir -p /sys/fs/cgroup/leaf
while read -r p; do echo "$p" > /sys/fs/cgroup/leaf/cgroup.procs 2>/dev/null || true; done < /sys/fs/cgroup/cgroup.procs
exec "$@"
