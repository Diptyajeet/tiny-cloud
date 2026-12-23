#!/bin/sh
# Records scripts/demo.sh on a CI machine and renders it. Pauses are shortened
# to two seconds; nothing else is edited.
set -eu
[ -d /home/runner ] || { echo "CI runners only" >&2; exit 1; }
root=$(cd "$(dirname "$0")/.." && pwd)
out=$1; mkdir -p "$out"
sudo "$root/scripts/install.sh" --yes --binary "$root/tcloud" --mirror mirror.gcr.io
HOME=$(mktemp -d); export HOME
git config --global user.name demo && git config --global user.email demo@localhost && git config --global init.defaultBranch main
sudo cat /var/lib/tcloud/admin.token | tcloud login http://127.0.0.1:7070
grep -q hello-go.localhost /etc/hosts || echo '127.0.0.1 hello-go.localhost' | sudo tee -a /etc/hosts >/dev/null
export TERM=xterm-256color
asciinema rec --idle-time-limit 2 --cols 110 --rows 32 -c "$root/scripts/demo.sh $root/examples/go" "$out/demo.cast"
agg --theme asciinema --font-size 14 --speed 1.3 --idle-time-limit 2 "$out/demo.cast" "$out/demo.gif"
ls -l "$out"
sudo "$root/scripts/uninstall.sh" --yes --purge
