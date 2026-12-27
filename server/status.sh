#!/bin/bash
# Shows the state of the server. Changes nothing. Needs root for the names of the listening programs and the firewall.
# test.sh compares the part above "== numbers" before and after.
set -euo pipefail

echo "== listening"
ss -Hltnup | awk '{print $1, $5, $7}' | sed -E 's/pid=[0-9]+,fd=[0-9]+//g' | sort -u
echo "== running services"
systemctl list-units --type=service --state=running --no-legend --plain | awk '{print $1}' | grep -v '^user@\|^session-' | sort
echo "== failed services"
systemctl list-units --state=failed --no-legend --plain | awk '{print $1}' | sort
echo "== firewall" # Only asks the kinds that are loaded, because asking would load the others.
if grep -q '^nf_tables ' /proc/modules; then nft -s list ruleset; fi
if grep -q '^ip_tables ' /proc/modules; then iptables-legacy-save | sed -E '/^#/d; s/ \[[0-9:]+\]$//'; fi
if grep -q '^ip6_tables ' /proc/modules; then ip6tables-legacy-save | sed -E '/^#/d; s/ \[[0-9:]+\]$//'; fi
echo "== kernel settings"
sysctl -a 2>/dev/null | grep -E '^(net\.ipv[46]\.(ip_forward|conf\.all\.forwarding)|vm\.(swappiness|overcommit_memory)|kernel\.(core_pattern|sched_core))' | sort
cat /sys/kernel/mm/ksm/run /sys/devices/system/cpu/smt/control
echo "== modules"
lsmod | awk 'NR > 1 {print $1}' | sort
echo "== network devices"
ip -o -4 address | awk '{print $2, $4}'
echo "== users"
cut -d: -f1,3 /etc/passwd
echo "== TabKoala"
ls -d /opt/tabkoala-cloud /data/tabkoala-cloud /run/tabkoala-* /etc/systemd/system/tabkoala* 2>/dev/null || true
mount | grep -i tabkoala || true
pgrep -l '^(firecracker|jailer|tabkoala-cloud|vmtest)$' || true

echo "== numbers"
date '+%F %T %Z'
uptime
free -m
df -h / /data
