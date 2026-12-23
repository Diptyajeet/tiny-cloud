#!/bin/sh
# Removes what install.sh created. Data stays unless --purge is given.
#
#   sudo ./uninstall.sh [--purge] [--yes]
set -eu
yes=0 purge=0
for a in "$@"; do
	case $a in
	--yes) yes=1 ;;
	--purge) purge=1 ;;
	*) echo "unknown option $a" >&2; exit 2 ;;
	esac
done
[ "$(id -u)" = 0 ] || { echo "uninstall: run this with sudo" >&2; exit 1; }

echo "This will stop all apps and remove:"
echo "  all tiny-cloud containers, the bridge and firewall table tcloud0, the cgroup tcloud"
echo "  the services tcloud-server, tcloud-proxy, tcloud-agent"
echo "  /usr/local/bin/tcloud"
if [ $purge = 1 ]; then
	echo "  ALL DATA: /var/lib/tcloud, /var/lib/tcloud-agent (with every volume), /etc/tcloud (with the master key)"
	echo "  the system user tcloud"
else
	echo "Kept: /var/lib/tcloud, /var/lib/tcloud-agent, /etc/tcloud, user tcloud. Use --purge to remove them too."
fi
if [ $yes = 0 ]; then
	printf 'Continue? [y/N] '
	read -r answer </dev/tty || answer=n
	case $answer in y | Y | yes) ;; *) echo "Nothing was changed."; exit 1 ;; esac
fi

for s in tcloud-agent tcloud-proxy tcloud-server; do
	systemctl disable --quiet --now $s 2>/dev/null || true
done
if [ -x /usr/local/bin/tcloud ] && [ -d /var/lib/tcloud-agent ]; then
	# The options may name another bridge, subnet or cgroup.
	AGENT_OPTIONS=$(sed -n 's/^AGENT_OPTIONS=//p' /etc/tcloud/options.env 2>/dev/null || true)
	# shellcheck disable=SC2086 # split into separate options, as systemd does
	/usr/local/bin/tcloud agent cleanup $AGENT_OPTIONS
fi
rm -f /etc/systemd/system/tcloud-server.service /etc/systemd/system/tcloud-proxy.service \
	/etc/systemd/system/tcloud-agent.service /usr/local/bin/tcloud
systemctl daemon-reload
systemctl reset-failed 'tcloud-*' 2>/dev/null || true
if [ $purge = 1 ]; then
	rm -rf /var/lib/tcloud /var/lib/tcloud-agent /etc/tcloud
	! id tcloud >/dev/null 2>&1 || userdel tcloud
fi
echo "Uninstalled."
