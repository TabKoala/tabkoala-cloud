#!/bin/bash
# Stops and removes everything that install.sh added. Usage: sudo ./uninstall.sh
# It can run more than once. The test results stay where they are, and so do the lines in the system log.
# With KEEP_SETTINGS=1, which install.sh uses, /etc/tabkoala stays.
set -euo pipefail
programs=/opt/tabkoala-cloud
disks=/data/tabkoala-cloud
settings=/etc/tabkoala
[ "$(id -u)" = 0 ] || {
  echo "Run it with sudo."
  exit 1
}
# Without one of these files, whatever has these names is not ours.
[ -e $programs/OURS ] || [ -e $settings/OURS ] || {
  echo "TabKoala Cloud is not installed. Nothing was changed."
  exit 0
}

if [ -e $programs/OURS ]; then
  # One by one: an older installation does not have all of these.
  for unit in tabkoala-gateway.path tabkoala-gateway.service tabkoala-launcher@browser.service; do
    systemctl disable --now --quiet "$unit" 2>/dev/null || true
  done
  systemctl stop 'tabkoala-vmtest*.service' 'tabkoala-launcher@*.service' tabkoala.slice 2>/dev/null || true
  rm -f /etc/systemd/system/tabkoala.slice /etc/systemd/system/tabkoala-launcher@.service
  rm -f /etc/systemd/system/tabkoala-gateway.service /etc/systemd/system/tabkoala-gateway.path /etc/systemd/system/tabkoala-gateway-update.service
  systemctl daemon-reload
  systemctl reset-failed 'tabkoala*' 2>/dev/null || true
  if id tabkoala-cloud >/dev/null 2>&1; then userdel tabkoala-cloud; fi
  rm -rf $disks
  rm -r $programs
fi
gone=("$programs" "$disks")
if [ -z "${KEEP_SETTINGS:-}" ]; then
  rm -rf $settings
  gone+=("$settings")
fi

left=$(
  ls -d "${gone[@]}" /run/tabkoala-* /etc/systemd/system/tabkoala* 2>/dev/null
  pgrep -l '^(firecracker|jailer|tabkoala-cloud|vmtest)$'
  grep tabkoala /proc/mounts /etc/passwd /etc/group
) || true
[ -z "$left" ] || {
  echo "Still there: $left"
  exit 1
}
echo "Removed."
