#!/bin/sh
# Runs the tests that need no virtual machine. server/test.sh does the rest on a host with KVM. Needs Go, Node.js and
# Google Chrome or Chromium, which stands in for the TabKoala browser.
set -eu
cd "$(dirname "$0")"
if [ -z "${BROWSER:-}" ]; then
  if [ "$(uname)" = Darwin ]; then
    BROWSER='/Applications/Google Chrome.app/Contents/MacOS/Google Chrome'
  else
    BROWSER=/usr/bin/google-chrome
  fi
fi
export BROWSER
test -x "$BROWSER" || {
  echo "Set BROWSER to a Chromium-based browser."
  exit 1
}
tmp=$(cd "$(mktemp -d "${TMPDIR:-/tmp}/tabkoala-cloud.XXXXXX")" && pwd -P)

go vet ./...
for arch in amd64 arm64; do GOOS=linux GOARCH=$arch go vet ./...; done
for script in server/*.sh image/*.sh; do bash -n "$script"; done
go build -o "$tmp/devhost" ./test/devhost
test -d test/node_modules || (cd test && npm ci --silent --no-audit --no-fund)

go test -race -count=1 -timeout 100s ./gateway ./vm &
unit=$!
mkdir "$tmp/e2e"
node test/e2e.mjs "$tmp/devhost" "$tmp/e2e" &
e2e=$!
failed=0
wait $unit || failed=1
wait $e2e || failed=1
test $failed = 0 || {
  echo "FAILED, logs are in $tmp"
  exit 1
}
echo "all checks passed"
