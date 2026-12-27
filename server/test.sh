#!/bin/bash
# Runs all tests and measurements, about 10 minutes. Usage, after install.sh: sudo ./test.sh
#
# It starts the launcher and the test program, and stops both at the end. The test program runs as tabkoala-cloud, may
# also watch the network and look at the machines' processes, and listens on 127.0.0.1 only. It adds sessions one by one
# and stops when less than 15 GB of memory are free or another service answers slowly.
# It asks the other services for their first page, and it shows no packets but its own.
#
# The results are in ./results, readable for everybody. They contain no passwords and no keys.
set -uo pipefail
umask 022
cd "$(dirname "$0")" || exit 1
dir=/opt/tabkoala-cloud
[ "$(id -u)" = 0 ] || {
  echo "Run it with sudo."; exit 1
}
[ -e $dir/OURS ] || {
  echo "Run install.sh first."; exit 1
}
# WATCH: ports of other services on this host, which the test must not slow down. For example WATCH="80 443".
most=${MOST:-18} watch=${WATCH:-}

mkdir -p results
results=$PWD/results/$(date +%Y%m%d-%H%M%S)
failed=0

stop_all() {
  systemctl stop 'tabkoala-vmtest*.service' 'tabkoala-launcher@*.service' tabkoala.slice 2>/dev/null
  systemctl reset-failed 'tabkoala*' 2>/dev/null
}
# shellcheck disable=SC2329 # The EXIT trap calls it.
finish() {
  stop_all
  for unit in $installed; do systemctl start "$unit"; done
  chown -h "${SUDO_UID:-0}:${SUDO_GID:-0}" results results/*.txt
}
# What install.sh started is stopped for the test, and started again at the end.
installed=
for unit in tabkoala-launcher@browser.service tabkoala-gateway.service tabkoala-gateway.path; do
  ! systemctl is-active --quiet "$unit" || installed="$installed $unit"
done
trap finish EXIT
for unit in $installed; do systemctl stop "$unit"; done

launcher() { # $1 = browser or probe
  systemctl start "tabkoala-launcher@$1.service" || return 1
  for _ in $(seq 50); do
    [ -S "/run/tabkoala-$1/launcher.sock" ] && return
    sleep 0.1
  done
  echo "FAIL    the launcher did not start"
  journalctl -u "tabkoala-launcher@$1.service" -n 20 --no-pager
  return 1
}

vmtest() { # $1 = part of the test, $2 = launcher, the rest = options for systemd-run
  part=$1 kind=$2 && shift 2
  systemd-run --quiet --collect --unit=tabkoala-vmtest --slice=tabkoala.slice --uid=tabkoala-cloud --gid=tabkoala-cloud \
    -p AmbientCapabilities='CAP_NET_RAW CAP_SYS_PTRACE' -p CapabilityBoundingSet='CAP_NET_RAW CAP_SYS_PTRACE' \
    -p ProtectSystem=strict -p ProtectHome=yes -p PrivateTmp=yes -p LimitNOFILE=65536 -p RuntimeMaxSec=1500 \
    -E LAUNCHER="/run/tabkoala-$kind/launcher.sock" -E CGROUP="/sys/fs/cgroup/tabkoala.slice/tabkoala-launcher@$kind.service" \
    -E MOST="$most" -E WATCH="$watch" -E KEEP_FREE_MIB=15000 "$@" $dir/vmtest "$part"
}

machines() { pgrep -xc firecracker; }

until_machines() { # Waits until there are $1 machines.
  for _ in $(seq 150); do
    [ "$(machines)" = "$1" ] && return
    sleep 0.1
  done
  return 1
}

crash() { # $1 = what dies, $2 = its unit
  if ! launcher browser || ! vmtest hold browser || ! until_machines 3; then
    echo "FAIL    could not start 3 machines"; return 1
  fi
  systemctl kill -s KILL "$2"
  if until_machines 0 && sleep 1 && until_machines 0; then echo "PASS    no machine is left when $1 is killed"; else
    echo "FAIL    $(machines) machines are left when $1 is killed"; return 1
  fi
}

run() {
  cat $dir/VERSIONS
  uname -r
  launcher browser && vmtest browser browser --pipe --wait || failed=1
  stop_all
  crash "the gateway" tabkoala-vmtest.service || failed=1
  stop_all
  crash "the launcher" tabkoala-launcher@browser.service || failed=1
  stop_all
  launcher probe && vmtest probe probe --pipe --wait || failed=1
  stop_all
  # The launcher's log. vmtest looks at the gateway's own. An empty log would prove nothing.
  log=$(journalctl -u 'tabkoala-*' --since "$began" --no-pager)
  if ! grep -q 'machine started' <<<"$log"; then
    echo "FAIL    the log has no machines, so it shows nothing about addresses"
    failed=1
  elif grep -q 'site\.test\|proxy\.test' <<<"$log"; then
    echo "FAIL    the log contains addresses"
    failed=1
  else echo "PASS    the log contains no addresses"; fi

  ./status.sh >"$results-after.txt"
  above() { sed '/^== numbers/,$d' "$1"; }
  if changes=$(diff <(above "$results-before.txt") <(above "$results-after.txt")); then
    echo "PASS    the server is the same as before"
  else
    echo "FAIL    the server changed while the test ran. The differences, from this test or from another program:"
    echo "$changes"
    failed=1
  fi
  if [ $failed = 0 ]; then echo "ALL PASSED"; else echo "SOMETHING FAILED"; fi
}

began=$(date '+%F %T')
./status.sh >"$results-before.txt" || {
  echo "status.sh failed. Nothing was started."; exit 1
}
run > >(tee "$results.txt") 2>&1
wait
echo "Results: $results.txt"
exit $failed
