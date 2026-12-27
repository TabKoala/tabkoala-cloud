#!/bin/bash
# Builds everything that install.sh needs: the programs of this repository, Firecracker, and the kernel and the disks of the virtual machines.
# Runs on the cloud host as a normal user, not as root. It installs nothing: downloads and work stay in DIRECTORY/work,
# and the result is in DIRECTORY/release. It runs with the lowest priority, so the other services come first.
# Usage: image/build.sh DIRECTORY. Needs about 3 GB there, and Ubuntu's apt-get, dpkg-deb, curl and mksquashfs.
set -euo pipefail
[ "$(id -u)" != 0 ] || {
  echo "Run it as a normal user."; exit 1
}
[ "$(uname -m)" = x86_64 ] || {
  echo "This is for x86_64."; exit 1
}
renice -n 19 -p $$ >/dev/null
ionice -c 3 -p $$
source=$(cd "$(dirname "$0")/.." && pwd)
mkdir -p "$1/work" "$1/release"
work=$(cd "$1/work" && pwd) out=$(cd "$1/release" && pwd)

fetch() { # $1 = address, $2 = file name, $3 = SHA-256. Keeps a file that is already there.
  if ! echo "$3  $work/$2" | sha256sum -c --quiet >/dev/null 2>&1; then
    curl -sSfL --retry 3 -o "$work/$2" "$1"
    echo "$3  $work/$2" | sha256sum -c --quiet
  fi
}

go=1.26.12
fetch https://dl.google.com/go/go$go.linux-amd64.tar.gz go.tar.gz \
  625e6b3f7170876645a980a9c5813c1bba8b3182ba2d06f002b8dcbb599b9f1f
# A directory for each version, so that a new number is a new compiler.
[ -x "$work/go$go/bin/go" ] || {
  mkdir -p "$work/go$go"
  tar -xzf "$work/go.tar.gz" -C "$work/go$go" --strip-components=1
}
export GOPATH=$work/gopath GOCACHE=$work/gocache GOTOOLCHAIN=local CGO_ENABLED=0 GOMAXPROCS=4 GOFLAGS=-modcacherw
for program in .:tabkoala-cloud ./test/vmtest:vmtest ./test/probe:probe ./test/standin:standin; do
  (cd "$source" && "$work/go$go/bin/go" build -trimpath -ldflags='-s -w' -o "$work/${program#*:}" "${program%:*}")
done
install -m 755 "$work/tabkoala-cloud" "$work/vmtest" "$out/"

firecracker=v1.19.0
fetch https://github.com/firecracker-microvm/firecracker/releases/download/$firecracker/firecracker-$firecracker-x86_64.tgz firecracker.tgz \
  400ed33374acad0ab938d0462bfcc4b86a972ea0ae36c8caaab2cf9dc9df5d4a
tar -xzf "$work/firecracker.tgz" -C "$work"
install -m 755 "$work/release-$firecracker-x86_64/firecracker-$firecracker-x86_64" "$out/firecracker"
install -m 755 "$work/release-$firecracker-x86_64/jailer-$firecracker-x86_64" "$out/jailer"
# Firecracker's own test kernel of 2026-12-23. It gets no security updates.
kernel=vmlinux-6.18.65
fetch https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/20261223-b7cee793f541-0/x86_64/$kernel vmlinux \
  bb7efee17a28f5b360fc7e60f25e5cc74b0cf12106e6aee05e9b6193b9028569
install -m 644 "$work/vmlinux" "$out/vmlinux"

# Chromium from Debian stands in for the TabKoala browser. apt-get only finds and downloads the packages, with settings
# and lists of its own, so it does not touch the packages of the host. The packages are unpacked and never run here.
fetch https://deb.debian.org/debian/pool/main/d/debian-archive-keyring/debian-archive-keyring_2025.1_all.deb keyring.deb \
  9ea7778e443144ca490668737a8ab22dd3e748bb99e805e22ec055abeb3c7fac
dpkg-deb -x "$work/keyring.deb" "$work/keyring"
apt=$work/apt
mkdir -p "$apt/lists/partial" "$apt/cache/archives/partial"
: >"$apt/status"
for suite in "debian trixie" "debian-security trixie-security"; do
  echo "deb [signed-by=$work/keyring/usr/share/keyrings/debian-archive-keyring.gpg] https://deb.debian.org/$suite main"
done >"$apt/sources.list"
cat >"$apt/apt.conf" <<EOF
Dir::Etc "$apt";
Dir::Etc::sourcelist "sources.list";
Dir::Etc::sourceparts "/dev/null";
Dir::Etc::main "/dev/null";
Dir::Etc::parts "/dev/null";
Dir::Etc::preferences "/dev/null";
Dir::Etc::preferencesparts "/dev/null";
Dir::Etc::trusted "/dev/null";
Dir::Etc::trustedparts "/dev/null";
Dir::State "$apt";
Dir::State::status "$apt/status";
Dir::Cache "$apt/cache";
APT::Architecture "amd64";
APT::Architectures "amd64";
APT::Install-Recommends "false";
Acquire::Languages "none";
EOF
export APT_CONFIG=$apt/apt.conf
apt-get -qq update
apt-get -qq -y --download-only install base-files chromium fonts-liberation

root=$(mktemp -d "$work/root.XXXXXX")
mkdir -p "$root"/usr/{bin,sbin,lib,lib64}
ln -s usr/bin usr/sbin usr/lib usr/lib64 "$root/"
for package in "$apt"/cache/archives/*.deb; do
  dpkg-deb --fsys-tarfile "$package" |
    tar -x -C "$root" --keep-directory-symlink --exclude='./usr/share/doc/*' --exclude='./usr/share/man/*' --exclude='./dev/*'
done
install -m 755 "$work/tabkoala-cloud" "$root/init"
mkdir -p "$root"/{proc,sys,dev,tmp,run,etc}
install -m 755 "$work/standin" "$root/usr/bin/tabkoala-browser"
echo 'root:x:0:0::/:/usr/sbin/nologin
browser:x:1000:1000::/tmp:/usr/sbin/nologin' >"$root/etc/passwd"
echo '127.0.0.1 localhost' >"$root/etc/hosts"
mksquashfs "$root" "$out/browser.squashfs" -comp zstd -noappend -quiet -no-progress -all-root -processors 4

# The same machine with a program that looks for ways out, for the tests.
probe=$(mktemp -d "$work/probe.XXXXXX")
mkdir "$probe"/{proc,sys,dev}
install -m 755 "$work/probe" "$probe/init"
mksquashfs "$probe" "$out/probe.squashfs" -comp zstd -noappend -quiet -no-progress -all-root -processors 4

install -m 755 "$source"/server/*.sh "$out/"
install -m 644 "$source"/server/tabkoala* "$out/"
# This also stops here when the browser is not in the image.
chromium=$(grep -aoE -m1 '[0-9]{3}\.0\.[0-9]{4}\.[0-9]+' "$root/usr/lib/chromium/chromium" | head -1)
echo "firecracker $firecracker, $kernel, chromium $chromium, x86_64" >"$out/VERSIONS"
(cd "$out" && sha256sum firecracker jailer vmlinux browser.squashfs probe.squashfs tabkoala-cloud vmtest VERSIONS ./*.sh tabkoala*.* >SHA256SUMS)
cat "$out/VERSIONS"
echo "Built $out"
