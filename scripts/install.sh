#!/bin/sh
# Installs tiny-cloud on one Linux machine with systemd. It lists every change
# first and asks before making any. Everything listens on localhost.
#
#   sudo ./install.sh            use the tcloud binary next to this script
#   sudo ./install.sh --yes      do not ask
#   sudo ./install.sh --binary <file> [--mirror <registry>]
set -eu

yes=0 mirror='' binary=$(dirname "$0")/tcloud
while [ $# -gt 0 ]; do
	case $1 in
	--yes) yes=1 ;;
	--binary) binary=$2; shift ;;
	--mirror) mirror=$2; shift ;;
	*) echo "unknown option $1" >&2; exit 2 ;;
	esac
	shift
done
die() { echo "install: $*" >&2; exit 1; }

[ "$(uname -s)" = Linux ] || die "the platform needs Linux"
[ "$(id -u)" = 0 ] || die "run this with sudo"
[ -d /run/systemd/system ] || die "systemd is not running here"
[ -f "$binary" ] || die "no binary at $binary; pass --binary <file>"
missing=''
for c in git nft; do command -v $c >/dev/null || missing="$missing $c"; done
[ -z "$missing" ] || die "missing:$missing. On Debian or Ubuntu: sudo apt install git nftables"
case $mirror in *[!a-zA-Z0-9.:/-]*) die "invalid mirror" ;; esac
for p in /usr/local/bin/tcloud /etc/tcloud /var/lib/tcloud /var/lib/tcloud-agent /etc/systemd/system/tcloud-server.service; do
	[ ! -e $p ] || die "$p already exists; run uninstall.sh first"
done
echo "Checking this machine:"
"$binary" doctor || die "fix the problems above first"

# Builds may use up to 1 GB, but never more than half of what containers get.
total=$(awk '/^MemTotal/ {print int($2 / 1024)}' /proc/meminfo)
build=$((total * 4 / 10)); [ $build -le 1024 ] || build=1024

cat <<EOF

tiny-cloud is a learning project. It is not safe for running untrusted code.

This will:
  create the system user   tcloud
  copy the program to      /usr/local/bin/tcloud
  create settings and key  /etc/tcloud
  create data directories  /var/lib/tcloud, /var/lib/tcloud-agent
  add systemd services     tcloud-server, tcloud-proxy (as user tcloud)
                           tcloud-agent (as root, it creates containers)
  listen on                127.0.0.1 ports 7070, 7071, 7072, 8080, 8443
While the agent runs, it also adds the network bridge and firewall table
"tcloud0", the cgroup "tcloud", and switches IPv4 forwarding on.
uninstall.sh reverts all of this.

EOF
if [ $yes = 0 ]; then
	printf 'Continue? [y/N] '
	read -r answer </dev/tty || answer=n
	case $answer in y | Y | yes) ;; *) echo "Nothing was changed."; exit 1 ;; esac
fi

useradd --system --home-dir /var/lib/tcloud --no-create-home --shell /usr/sbin/nologin tcloud
install -m 0755 "$binary" /usr/local/bin/tcloud
install -d -m 0700 -o tcloud -g tcloud /etc/tcloud /var/lib/tcloud
install -d -m 0710 /var/lib/tcloud-agent
cat >/etc/tcloud/options.env <<EOF
# Extra command line options. See "tcloud server -h", "tcloud proxy -h" and
# "tcloud agent -h". Restart the service after a change.
SERVER_OPTIONS=--build-memory ${build}MB
PROXY_OPTIONS=
AGENT_OPTIONS=--direct --name local${mirror:+ --mirror $mirror}
EOF

cat >/etc/systemd/system/tcloud-server.service <<'EOF'
[Unit]
Description=tiny-cloud control plane
After=network-online.target
Wants=network-online.target

[Service]
User=tcloud
EnvironmentFile=/etc/tcloud/options.env
ExecStart=/usr/local/bin/tcloud server $SERVER_OPTIONS
Restart=always
RestartSec=1
UMask=0077
NoNewPrivileges=yes
ProtectSystem=strict
ReadWritePaths=/var/lib/tcloud /etc/tcloud
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes

[Install]
WantedBy=multi-user.target
EOF
cat >/etc/systemd/system/tcloud-proxy.service <<'EOF'
[Unit]
Description=tiny-cloud reverse proxy
After=network-online.target
Wants=network-online.target

[Service]
User=tcloud
EnvironmentFile=/etc/tcloud/options.env
ExecStart=/usr/local/bin/tcloud proxy $PROXY_OPTIONS
Restart=always
RestartSec=1
TimeoutStopSec=40
UMask=0077
# Allows --http :80 and --https :443 without root.
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=yes
ProtectSystem=strict
ReadWritePaths=/var/lib/tcloud
InaccessiblePaths=/etc/tcloud
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes

[Install]
WantedBy=multi-user.target
EOF
cat >/etc/systemd/system/tcloud-agent.service <<'EOF'
[Unit]
Description=tiny-cloud agent
After=network-online.target tcloud-server.service
Wants=network-online.target

[Service]
EnvironmentFile=/etc/tcloud/options.env
ExecStart=/usr/local/bin/tcloud agent --token-file /etc/tcloud/join.token $AGENT_OPTIONS
Restart=always
RestartSec=1
# Containers have to survive a restart of the agent.
KillMode=process
OOMPolicy=continue
TasksMax=infinity

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable --quiet --now tcloud-server tcloud-proxy

tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
export TCLOUD_CONFIG="$tmp/login.json"
n=0
until [ -s /var/lib/tcloud/admin.token ] && tcloud login http://127.0.0.1:7070 --token-file /var/lib/tcloud/admin.token >/dev/null 2>&1; do
	n=$((n + 1)); [ $n -lt 100 ] || die "the control plane did not start: journalctl -u tcloud-server"
	sleep 0.2
done
(umask 077; tcloud nodes token >/etc/tcloud/join.token 2>/dev/null)
systemctl enable --quiet --now tcloud-agent
n=0
until tcloud nodes | grep -q online; do
	n=$((n + 1)); [ $n -lt 150 ] || die "the agent did not join: journalctl -u tcloud-agent"
	sleep 0.2
done
rm -f /etc/tcloud/join.token

cat <<'EOF'
Installed. As your normal user, run:

  sudo cat /var/lib/tcloud/admin.token | tcloud login http://127.0.0.1:7070
  cd <your app> && tcloud init && git add . && git commit -m "First version" && tcloud deploy

Keep a copy of /etc/tcloud/master.key: without it, backups of secrets are useless.
EOF
