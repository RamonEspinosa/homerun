#!/bin/sh
# Shows on a real machine that the network block holds when its parts are removed or
# killed while a VM runs: the nftables table, the watcher, the VM's root helper and
# Firecracker. Then it compares the machine's settings with those of before.
#
# The VMs are those of `homerun test`; no job of GitHub's is in them. The service is
# stopped meanwhile, so jobs wait at GitHub for some minutes. Rules of other programs
# are only read, and connections such as SSH go on.
#
#   sudo test/network-drill.sh "$(command -v homerun)"
set -eu
homerun=${1:?usage: sudo test/network-drill.sh path/to/homerun}
[ "$(id -u)" = 0 ] && [ -n "${SUDO_USER:-}" ] || { echo "run this with sudo, as the user who set up homerun" >&2; exit 1; }
PATH=/usr/sbin:/usr/bin:/sbin:/bin
net=homerun-net.service watch=homerun-watch.service service=homerun.service
v4=/proc/sys/net/ipv4

fail() { echo "DRILL FAILED: $*" >&2; exit 1; }
as_user() { sudo -u "$SUDO_USER" -H "$homerun" "$@"; }
vms() { systemctl list-units --plain --no-legend --state=active,activating,deactivating 'homerun-vm-*.service' | awk '{print $1}'; }
table() { nft --stateless --terse list table inet homerun 2>/dev/null && nft list set inet homerun blocked 2>/dev/null; }
settings() { for f in "$v4/ip_forward" "$v4"/conf/*/accept_redirects "$v4"/conf/*/forwarding; do
  case $f in */homerun[0-9]*|*/veth*) ;; *) echo "$f $(cat "$f")" ;; esac
done; }
# What belongs to others: every other table, and iptables with our one rule in it.
others() {
  nft --stateless --terse list ruleset 2>/dev/null | awk '/^table /{ours = ($0 == "table inet homerun {")} !ours'
  if command -v iptables >/dev/null; then iptables -w 10 -S; iptables -w 10 -t nat -S; fi
}
# until_true SECONDS COMMAND...: whether it comes true in that time
until_true() {
  tries=$(($1 * 5)); shift
  while ! "$@"; do
    tries=$((tries - 1)); [ "$tries" -gt 0 ] || return 1
    sleep 0.2
  done
}
no_vms() { [ -z "$(vms)" ]; }
a_vm() { vm=$(systemctl list-units --plain --no-legend --state=active 'homerun-vm-*.service' | awk 'NR == 1 {print $1}'); [ -n "$vm" ]; }
ends() { ! systemctl is-active --quiet "$1"; }
# The rules have one part more while a VM runs on a machine that did not forward before.
whole() { [ -e /run/homerun/ready ] && [ "$(table)" = "$expected" ]; }
as_before() { expected=$rules; [ "$(settings)" = "$settings" ] && whole; }
pid_of() { systemctl show --property=MainPID --value "$1"; }
kill_unit() {
  pid=$(pid_of "$1")
  case $pid in '' | 0 | *[!0-9]*) fail "$1 has no process to kill" ;; esac # 0 would be this script
  kill -KILL "$pid"
}
id_of() { systemctl show --property=InvocationID --value "$1"; }
# The very VM that start_vm found, not a later one in its place.
same_vm() { systemctl is-active --quiet "$vm" && [ "$(id_of "$vm")" = "$vm_id" ]; }
loaded_again() { journalctl --quiet --output=cat --unit="$watch" --since="@$1" | grep -q 'they are loaded again'; }

for tool in nft systemctl awk sudo setsid diff journalctl; do command -v "$tool" >/dev/null || fail "$tool is missing"; done
[ -e "/etc/systemd/system/$watch" ] || { echo "the root helper is from an older version; run homerun setup first" >&2; exit 1; }
[ -e /run/homerun/ready ] || { echo "the network block is not in place; run homerun setup first" >&2; exit 1; }
[ ! -e /run/homerun/drill-without-block ] || { echo "test/drill.sh runs, or was killed: delete /run/homerun/drill-without-block, then run homerun setup" >&2; exit 1; }
systemctl is-active --quiet "$service" || { echo "homerun.service does not run; run homerun setup first" >&2; exit 1; }
busy() { echo "a job or a test runs now; try again when homerun status shows none" >&2; exit 1; }
status=$(as_user status --json) || { echo "homerun status reports a problem; solve that first" >&2; exit 1; }
if printf '%s\n' "$status" | grep -q '^  "runners": \[$'; then busy; fi

cat <<'TEXT'
This takes homerun out of service for about 10 minutes. With a test VM running, it
  - deletes the nftables table "inet homerun", which must come back by itself
  - kills the watcher, the VM's root helper and Firecracker
  - restarts nftables.service, but only if there are no rules of anybody else
Then it compares packet forwarding, redirects and all firewall rules with those of
before, and starts homerun again. Do not change the firewall or a VPN meanwhile.
TEXT
printf 'Type yes to start: '
answer=
read -r answer </dev/tty || true
[ "$answer" = yes ] || { echo "nothing was changed"; exit 1; }

test_pid='' settings='' rules='' expected=''
log=$(mktemp)

# In a session of its own, or sudo would not pass our signal on.
start_test() {
  setsid sudo -u "$SUDO_USER" -H "$homerun" test >"$log" 2>&1 </dev/null &
  test_pid=$!
}

second_vm() { a_vm && vm_id=$(id_of "$vm") && [ -n "$vm_id" ] && [ "$vm_id" != "$first" ]; }

# lose_table deletes it, and expects the watcher to bring it back for the same VM.
lose_table() {
  since=$(date +%s)
  nft delete table inet homerun
  until_true 15 whole || fail "the table did not come back"
  until_true 5 loaded_again "$since" || fail "the table came back, but not from the watcher"
  same_vm || fail "the VM ended, although the table came back"
}

stop_test() {
  if [ -n "$test_pid" ]; then
    kill "$test_pid" 2>/dev/null || true
    wait "$test_pid" 2>/dev/null || true
    test_pid=
  fi
}

# Runs at every end, also when the connection is lost: then nothing may stop it.
restore() {
  code=$?
  trap '' INT TERM HUP PIPE QUIT
  trap - EXIT
  set +e
  stop_test
  # Only after it was certain that no job runs, so this ends no job.
  if [ -n "$settings" ]; then
    systemctl stop 'homerun-vm-*.service'
    systemctl reload "$net" || systemctl restart "$net"
    if ! until_true 20 as_before; then
      echo "not everything came back by itself; putting the settings of before back" >&2
      printf '%s\n' "$settings" | grep "^$v4/ip_forward " | while read -r f value; do echo "$value" >"$f"; done
      printf '%s\n' "$settings" | grep -v "^$v4/ip_forward " | while read -r f value; do [ ! -e "$f" ] || echo "$value" >"$f"; done
      code=1
    fi
  fi
  systemctl start "$service" || code=1
  rm -f "$log"
  exit "$code"
}
trap restore EXIT
trap 'exit 1' INT TERM HUP PIPE QUIT
trap '' TSTP # a pause would leave homerun off

# The VM that only waits goes with the service. Whatever is left has a job.
systemctl stop "$service"
until_true 20 no_vms || busy
echo "== the whole check, before anything is touched"
# It may also note a new public address, which then belongs to the rules of before.
start_test
code=0
wait "$test_pid" || code=$?
test_pid=''
[ "$code" = 0 ] || { cat "$log"; fail "homerun test does not pass to begin with"; }
until_true 60 no_vms || fail "a VM of the test did not end"
until_true 20 ends "$watch" || echo "(the watcher goes on: Docker or another program needs the forwarding)"
others=$(others) || fail "the firewall rules cannot be read"
rules=$(table) || fail "the table inet homerun is not there to begin with"
settings=$(settings)

# start_vm waits for the second VM of a test, which runs the test job: the first one
# only checks the network, and is gone after some seconds.
start_vm() {
  start_test
  until_true 120 a_vm || { cat "$log"; fail "no test VM started"; }
  first=$(id_of "$vm")
  until_true 180 second_vm || { cat "$log"; fail "no VM with the test job started"; }
  [ "$(cat "$v4/ip_forward")" = 1 ] || fail "a VM runs without packet forwarding"
  systemctl is-active --quiet "$watch" || fail "a VM runs without the watcher"
  expected=$(table)
}

# after WHAT: the VM is gone, and the machine as it was
after() {
  stop_test
  until_true 60 no_vms || fail "$1: the VM did not end"
  until_true 20 as_before || { settings >"$log"; printf '%s\n' "$settings" | diff - "$log" >&2 || true; fail "$1: the settings or the rules are not as before"; }
  [ "$(others)" = "$others" ] || fail "$1: rules of other programs are not as before, unless one of them changed them itself"
  echo "   as before"
}

echo "== the table is deleted while a VM runs"
start_vm
lose_table
after "table"

echo "== the watcher is killed while a VM runs"
start_vm
old=$(pid_of "$watch")
kill_unit "$watch"
new_watcher() { new=$(pid_of "$watch"); [ "$new" != 0 ] && [ "$new" != "$old" ]; }
until_true 15 new_watcher || fail "no new watcher started"
lose_table
after "watcher"

echo "== the VM's root helper is killed"
start_vm
kill_unit "$vm"
until_true 30 ends "$vm" || fail "the VM goes on without its helper"
after "helper"

echo "== Firecracker is killed"
start_vm
main=$(pid_of "$vm")
fire=$(grep -vx -e "$main" -e 0 "/sys/fs/cgroup/system.slice/$vm/cgroup.procs" | tr '\n' ' ')
[ -n "$fire" ] || fail "Firecracker was not found"
# shellcheck disable=SC2086 # several numbers
kill -KILL $fire || true
until_true 30 ends "$vm" || fail "the unit goes on without Firecracker"
after "Firecracker"

echo "== nftables.service is restarted while a VM runs"
# It empties all rules and loads those of its own file. Nothing is lost only if it has
# done so before, and there is still nothing but our table.
if ! systemctl is-active --quiet nftables.service; then
  echo "   SKIPPED: this machine does not use it"
elif [ "$(nft list tables)" != "table inet homerun" ]; then
  echo "   SKIPPED: there are rules of other programs, which it would delete"
elif ! systemctl show --property=ExecStart --property=ExecStop nftables.service | grep -q nft ||
  cat /etc/nftables.conf /etc/sysconfig/nftables.conf 2>/dev/null | grep -Evq '^[[:space:]]*(#.*|flush ruleset;?)?$'; then
  echo "   SKIPPED: its file has more in it than \"flush ruleset\", so it would add rules"
else
  start_vm
  if [ "$(nft list tables)" = "table inet homerun" ]; then
    systemctl restart nftables.service
    until_true 15 whole || fail "the table did not come back"
    same_vm || fail "the VM ended, although the table came back"
    after "nftables.service"
  else
    stop_test
    echo "   SKIPPED: rules of another program came just now"
  fi
fi

echo "== the whole check, and the service again"
as_user test || fail "homerun test does not pass any more"
after "the check"
settings= # nothing is left to put back, and from here on a VM can have a job
systemctl start "$service"
healthy() { as_user status >/dev/null 2>&1; }
until_true 300 healthy || { as_user status || true; fail "homerun status is not healthy, as it was before"; }
echo "DRILL PASSED"
