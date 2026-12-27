#!/bin/bash
# Installs TabKoala Cloud and starts it, now and at every boot. Usage, from the directory with all the files: sudo ./install.sh
#
# It adds this, and nothing else:
#   the user and group tabkoala-cloud, without a password or a shell
#   /opt/tabkoala-cloud, about 60 MB: the programs that run as root, where only root can change them
#   /data/tabkoala-cloud, about 300 MB: the disks of the virtual machines and the program of the gateway. They belong to
#     the account that runs sudo, so that account can update them later without root.
#   /etc/tabkoala: the settings of the gateway, with the secret for your server. Only root and that account can read them.
#   /etc/systemd/system/tabkoala*: the launcher, the gateway on 127.0.0.1:8790, and a watch that restarts the gateway
#     when its program is replaced.
# It installs no packages, opens no port to the network, and changes no firewall or kernel setting.
#
# What that account, or a program that took it over, can do with this: replace the gateway and the disks, which gives
# it the user tabkoala-cloud (the secret, the sessions and their proxies, new virtual machines) and no root. It can also
# change these scripts, and so get root the next time somebody runs one with sudo.
#
# It can run more than once: then it replaces the installation and keeps the settings. If a step fails, everything
# above is removed again, but the settings of an earlier installation stay.
set -euo pipefail
cd "$(dirname "$0")"
programs=/opt/tabkoala-cloud
disks=/data/tabkoala-cloud
settings=/etc/tabkoala
units="tabkoala.slice tabkoala-launcher@.service tabkoala-gateway.service tabkoala-gateway.path tabkoala-gateway-update.service"
stop() {
  echo "Nothing was changed: $1"
  exit 1
}
# True if a program listens on the gateway's port, and it is not our gateway.
port_taken() {
  local listener gateway
  listener=$(ss -Hlntp 'sport = :8790')
  gateway=$(systemctl show -p MainPID --value tabkoala-gateway.service 2>/dev/null) || gateway=0
  [ -n "$listener" ] && { [ "${gateway:-0}" = 0 ] || [[ $listener != *"pid=$gateway,"* ]]; }
}

# Every check runs before the first change.
[ "$(id -u)" = 0 ] || stop "run it with sudo"
owner=${SUDO_USER:-}
[ -n "$owner" ] && [ "$owner" != root ] || stop "run it with sudo from the account that will update it"
sha256sum -c --quiet SHA256SUMS || stop "a file is damaged"
grep -q "$(uname -m)" VERSIONS || stop "these files are for another processor"
[ -c /dev/kvm ] || stop "there is no /dev/kvm"
[ "$(stat -fc %T /sys/fs/cgroup)" = cgroup2fs ] || stop "this needs cgroup v2"
[ "$(df --output=avail -m /data | tail -1)" -gt 5000 ] || stop "less than 5 GB are free on /data"
[ "$(df --output=avail -m /opt | tail -1)" -gt 2000 ] || stop "less than 2 GB are free on /opt"
if [ ! -e $programs/OURS ]; then
  for path in $programs $disks; do [ ! -e "$path" ] || stop "$path belongs to something else"; done
  [ ! -e $settings ] || [ -e $settings/OURS ] || stop "$settings belongs to something else"
  for unit in $units; do [ ! -e "/etc/systemd/system/$unit" ] || stop "$unit exists already"; done
  ! id tabkoala-cloud >/dev/null 2>&1 || stop "the user tabkoala-cloud exists already"
fi
! port_taken || stop "another program listens on port 8790"
! awk -F: '$3 >= 990000 && $3 < 990100 {found = 1} END {exit !found}' /etc/passwd || stop "user ids from 990000 are in use"
# Telling systemd about our files makes it read all others again too. That must not bring in somebody else's changes.
waiting=$(systemctl show '*' -p Id -p NeedDaemonReload | awk 'BEGIN {RS = ""} /NeedDaemonReload=yes/ && !/Id=tabkoala/ {print $1, $2}')
[ -z "$waiting" ] || stop "other services have changes that systemd has not read yet: $waiting"

# The settings of an earlier installation, or the defaults.
setting() { # $1 = name, $2 = default
  local value=
  [ ! -r $settings/gateway.env ] || value=$(sed -n "s/^$1=//p" $settings/gateway.env | head -1)
  echo "${value:-$2}"
}
secret=$(setting CLOUD_SECRET "")
[ -n "$secret" ] || secret=$(openssl rand -hex 32)
sync_url=$(setting SYNC_URL http://127.0.0.1:8787/v1/cloud/sync)
check_url=$(setting CHECK_URL https://example.com/)
public_ip=$(setting PUBLIC_IP "")

# An earlier installation goes first. Its settings stay where they are.
[ ! -e $programs/OURS ] || KEEP_SETTINGS=1 ./uninstall.sh
if [ -e $settings ]; then keep=1; else keep=; fi
undo() {
  trap - ERR INT TERM
  echo "A step failed. Removing everything again."
  KEEP_SETTINGS=$keep ./uninstall.sh
  exit 1
}
trap undo ERR INT TERM

install -d -m 755 $programs
echo "Made by install.sh of TabKoala Cloud. uninstall.sh removes it." >$programs/OURS
install -d -m 755 $settings
cp $programs/OURS $settings/OURS
useradd --system --user-group --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin tabkoala-cloud
install -m 755 firecracker jailer tabkoala-cloud vmtest $programs/
install -m 644 vmlinux VERSIONS $programs/
install -d -m 755 -o "$owner" $disks $disks/gateway
install -m 644 -o "$owner" browser.squashfs probe.squashfs $disks/
install -m 755 -o "$owner" tabkoala-cloud $disks/gateway/
runuser -u tabkoala-cloud -- test -x $disks/gateway/tabkoala-cloud
# An empty file with its owner and mode first, then the content. printf is part of bash, so it is in no process list.
install -m 600 -o "$owner" /dev/null $settings/gateway.env
printf 'CLOUD_SECRET=%s\nSYNC_URL=%s\nCHECK_URL=%s\nPUBLIC_IP=%s\n' "$secret" "$sync_url" "$check_url" "$public_ip" >$settings/gateway.env
for unit in $units; do install -m 644 "$unit" /etc/systemd/system/; done
systemd-analyze verify /etc/systemd/system/tabkoala-launcher@browser.service /etc/systemd/system/tabkoala-gateway.*
systemctl daemon-reload
systemctl enable --now --quiet tabkoala-launcher@browser.service tabkoala-gateway.service tabkoala-gateway.path
sleep 3
systemctl is-active --quiet tabkoala-launcher@browser.service
systemctl is-active --quiet tabkoala-gateway.path
# The port is open, and the one who has it is our gateway.
[ -n "$(ss -Hlnt 'sport = :8790')" ]
if port_taken; then false; fi # set -e does not stop at a command with ! in front.

trap - ERR INT TERM
cat VERSIONS
echo "Installed and running. The settings are in $settings/gateway.env."
