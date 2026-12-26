#!/bin/sh
# Shows on a real machine that the network check notices a missing block:
# removes the block on purpose, expects the check to fail, and puts it back.
# Job VMs that run now are ended, and no job can start in between.
#
#   sudo test/drill.sh "$(command -v homerun)"
set -eu
homerun=${1:?usage: sudo test/drill.sh path/to/homerun}
[ "$(id -u)" = 0 ] && [ -n "${SUDO_USER:-}" ] || { echo "run this with sudo, as the user who set up homerun" >&2; exit 1; }
flag=/run/homerun/drill-without-block
output=$(mktemp)

check() { sudo -u "$SUDO_USER" -H "$homerun" test >"$output" 2>&1; status=$?; cat "$output"; return $status; }

restore() {
  rm -f "$flag" "$output"
  systemctl reload homerun-net.service
  systemctl start homerun.service
}

[ -e /run/homerun/ready ] || { echo "the network block is not installed; run homerun setup first" >&2; exit 1; }
trap restore EXIT
trap 'exit 1' INT TERM HUP
systemctl stop homerun.service
systemctl stop 'homerun-vm-*.service'

echo "== with the block: the check must pass"
check || { echo "DRILL FAILED: the check does not pass to begin with" >&2; exit 1; }

echo "== without the block: the check must fail"
: >"$flag"
systemctl reload homerun-net.service
if check; then
  echo "DRILL FAILED: the check passed without the block" >&2
  exit 1
fi
grep -q "a job can reach" "$output" || { echo "DRILL FAILED: the check failed for another reason" >&2; exit 1; }

# This machine's own IPv6 addresses, also those of Tailscale. VMs have others.
six=$(ip -6 -o address show scope global | grep -v ' homerun' || true)
if [ -n "$six" ] && ! grep -q "a job can reach.*IPv6 (" "$output"; then
  echo "DRILL FAILED: IPv6 was open too, but the check did not reach this machine over it." >&2
  echo "The check may be blind to IPv6, or another firewall of this machine drops it." >&2
  exit 1
fi

echo "== with the block again: the check must pass"
rm "$flag"
systemctl reload homerun-net.service
check || { echo "DRILL FAILED: the check does not pass any more" >&2; exit 1; }
if [ -n "$six" ]; then
  echo "DRILL PASSED, for IPv4 and IPv6"
else
  echo "IPv6 WAS NOT TESTED: this machine has no IPv6 address, so nothing could be reached over it." >&2
  echo "DRILL PASSED, for IPv4 only"
fi
