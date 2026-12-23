#!/bin/sh
# On a fresh CI machine: install, deploy, visit, roll back, uninstall, and
# compare the machine with how it was before. Runs as a normal user with sudo.
# Usage: ci-install-test.sh <directory with tcloud, install.sh and uninstall.sh>
set -eu
[ -d /home/runner ] || { echo "CI runners only" >&2; exit 1; }
root=$(cd "$(dirname "$0")/.." && pwd)
from=$(cd "$1" && pwd)
work=$(mktemp -d)
snapshot() {
	{
		sudo find /etc /usr/local/bin /var/lib -maxdepth 2 -iname '*tcloud*' 2>/dev/null
		sudo find /etc/systemd /run/systemd/system -iname '*tcloud*' 2>/dev/null
		getent passwd | cut -d: -f1
		getent group | cut -d: -f1
		ls /sys/class/net
		sudo nft list tables
		find /sys/fs/cgroup -maxdepth 2 -name '*tcloud*' 2>/dev/null
		grep tcloud /proc/mounts || true
		echo "ip_forward $(cat /proc/sys/net/ipv4/ip_forward)"
		ps -eo args | grep -E '[t]cloud (server|proxy|agent|__)' || true
	} | sort
}
get() { curl -fsS --retry 10 --retry-all-errors --retry-delay 1 --resolve "$1.localhost:8080:127.0.0.1" "http://$1.localhost:8080/"; }

# Answers the question of an installer on a terminal, like a user.
answer() { printf '%s\n' "$1" | script -qefc "sudo '$from/$2' $3" /dev/null; }

snapshot >"$work/before"
if answer n install.sh ""; then echo "a refusal must end the installer" >&2; exit 1; fi
snapshot | diff "$work/before" - # and must not change anything
answer y install.sh "--mirror mirror.gcr.io"
export HOME="$work/home"; mkdir "$HOME"
git config --global user.name ci && git config --global user.email ci@localhost && git config --global init.defaultBranch main
sudo cat /var/lib/tcloud/admin.token | tcloud login http://127.0.0.1:7070
tcloud version; tcloud doctor || true # the ports are in use now
cp -r "$root/examples/static" "$work/hello" && cd "$work/hello"
git init -q
tcloud init --name hello
git add . && git commit -qm "First version"
tcloud deploy
get hello | grep 'Hello from a static site'
sed -i 's/Hello from a static site/Second version/' index.html
git commit -qam "Second version"
git push tcloud main
get hello | grep 'Second version'
tcloud rollback
get hello | grep 'Hello from a static site'
tcloud status; tcloud apps; tcloud nodes; tcloud releases; tcloud logs --tail 5
tcloud scale 3
timeout 5 tcloud logs --follow || [ $? = 124 ] # it only ends when it is stopped
printf 'top secret' | tcloud secrets set GREETING; tcloud secrets
tcloud help >/dev/null; tcloud apps --json
sudo systemctl restart tcloud-server tcloud-agent tcloud-proxy
get hello | grep 'Hello from a static site'
tcloud backup "$work/backup.tar"
systemctl --no-pager --failed
answer y uninstall.sh --purge
snapshot >"$work/after"
diff "$work/before" "$work/after" && echo "Nothing was left behind."
