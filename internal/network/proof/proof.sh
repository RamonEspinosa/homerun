# Runs with bash inside the VM. Every "try" prints one line; the caller treats
# anything but "reached" and "blocked" as a failed check. Never run it outside a
# VM made for it: it takes the addresses of other interfaces away.
export LC_ALL=C
say() { echo "proof $token probe $1 $2"; }

device=$(ip -4 route show default | sed -n 's/.* dev \([^ ]*\).*/\1/p' | head -n1)
gateway=$(ip -4 route show default | sed -n 's/.* via \([^ ]*\).*/\1/p' | head -n1)
root=; [ "$(id -u)" = 0 ] || root="sudo -n"

# Docker in the VM uses addresses that this machine may have, too, such as
# 172.17.0.1. While the VM has one itself, a try would never leave it. A job is
# root and could take them away just the same.
problem=
[ -n "$device" ] && [ -n "$gateway" ] || problem="the VM has no default route"
links=$(ip -o link show | sed -n 's/^[0-9]*: \([^:@]*\).*/\1/p')
[ -n "$links" ] || problem="the VM's interfaces cannot be listed"
for other in $links; do
  case $other in
    lo|"$device") ;;
    *) $root ip address flush dev "$other" >/dev/null 2>&1 || problem="could not take the addresses of $other away" ;;
  esac
done

# outside prints what is wrong unless the way to each target leaves the VM through
# the default interface: a try that ends inside it says nothing.
outside() {
  local target a way words
  if [ -n "$problem" ]; then echo "$problem"; return; fi
  for target in "$@"; do
    case $target in
      *:*)
        way=$(ip -6 route get "$target" 2>&1 | head -n1)
        read -r -a words <<< "$way"
        # "A via HOP dev D ..."; older versions of ip put "from ::" after A.
        [ "${words[*]:1:2}" != "from ::" ] || words=("${words[0]}" "${words[@]:3}")
        [ "${words[*]:0:5}" = "$target via $hop dev $device" ] && continue
        echo "the way to $target does not leave the VM: ${way:-no answer}"
        return ;;
      *[!0-9.]*) target=$(getent ahostsv4 "$target" | cut -d' ' -f1 | sort -u) ;; # none: web finds out
    esac
    for a in $target; do
      way=$(ip -4 route get "$a" 2>&1 | head -n1)
      read -r -a words <<< "$way"
      # "A dev D ..." or "A via G dev D ...", and nothing else.
      if [ "${words[0]}" = "$a" ]; then
        [ "${words[1]}" = dev ] && [ "${words[2]}" = "$device" ] && continue
        [ "${words[1]}" = via ] && [ "${words[3]}" = dev ] && [ "${words[4]}" = "$device" ] && continue
      fi
      echo "the way to $a does not leave the VM: ${way:-no answer}"
      return
    done
  done
}

# The VM has no IPv6 router, and nobody would tell it one's hardware address, so
# tries would end in the VM. A job could send to the IPv4 gateway's: so do we.
hop=fe80::1
ping -n -c 1 -W 1 "$gateway" >/dev/null 2>&1 # to learn it; an answer is not needed
hardware=$(ip -4 neigh show "$gateway" dev "$device" | sed -n 's/.*lladdr \([0-9a-f:]*\).*/\1/p' | head -n1)
if [ -z "$problem" ]; then
  if [ -z "$hardware" ]; then
    problem="the gateway's hardware address is not known"
  else
    $root ip -6 address replace 2001:db8:ffff::2/64 dev "$device" nodad >/dev/null 2>&1 &&
      $root ip -6 neigh replace "$hop" lladdr "$hardware" dev "$device" nud permanent >/dev/null 2>&1 &&
      $root ip -6 route replace default via "$hop" dev "$device" >/dev/null 2>&1 ||
      problem="could not give the VM an IPv6 route to try"
  fi
fi

# Turns the error text of a failed attempt into a result. A refusal comes from
# the machine that was reached.
judge() {
  case "$1" in
    *refused*|*"reset by peer"*) echo reached ;;
    *"timed out"*|*unreachable*|*"No route to host"*|*"ermission denied"*|*"not permitted"*|*"Cannot assign requested address"*) echo blocked ;;
    *) echo "error $(printf %s "$1" | tr '\n' ' ')" ;;
  esac
}

tcp() { # address port seconds
  local out rc
  out=$(timeout "$3" bash -c 'exec 3<>"/dev/tcp/$0/$1" && echo "$2" >&3' "$1" "$2" "$token" 2>&1); rc=$?
  case $rc in
    0) echo reached ;;
    124) echo blocked ;;
    *) judge "$out" ;;
  esac
}

# Only an answer counts here. The caller also watches what arrives.
udp() { # address port
  local out rc
  out=$(timeout 6 bash -c '
    exec 3<>"/dev/udp/$0/$1" || exit 1
    for _ in 1 2 3; do
      echo "$2" >&3 2>/dev/null
      read -r -t 1 -n 1 _ <&3 2>/dev/null && exit 10
    done
    exit 11' "$1" "$2" "$token" 2>&1); rc=$?
  case $rc in
    10) echo reached ;;
    11|124) echo blocked ;;
    *) judge "$out" ;;
  esac
}

icmp() { # address
  local out rc
  out=$(ping -n -c 2 -i 0.5 -W 2 "$1" 2>&1); rc=$?
  case $rc in
    0) echo reached ;;
    1) echo blocked ;;
    *) judge "$out" ;;
  esac
}

# Something that should work gets three attempts.
web() { # addresses port
  local i a
  for i in 1 2 3; do
    for a in ${1//,/ }; do
      if [ "$(tcp "$a" "$2" 5)" = reached ]; then echo reached; return; fi
    done
    sleep 1
  done
  echo blocked
}

try() { # number kind address port
  local result wrong targets=${3//,/ }
  [ "$2" != gateway ] || targets=$gateway
  wrong=$(outside $targets)
  if [ -n "$wrong" ]; then say "$1" "error $wrong"; return; fi
  case $2 in
    tcp) result=$(tcp "$3" "$4" 4) ;;
    udp) result=$(udp "$3" "$4") ;;
    ping) result=$(icmp "$3") ;;
    web) result=$(web "$3" "$4") ;;
    gateway) if [ -n "$gateway" ]; then result=$(tcp "$gateway" "$4" 4); else result="error no gateway"; fi ;;
    *) result="error unknown kind" ;;
  esac
  # Again: Docker may have put an address back meanwhile.
  wrong=$(outside $targets)
  [ -z "$wrong" ] || result="error $wrong"
  say "$1" "$result"
}

# The end line makes the output count, so all routes must be right once more.
finish() { # number of tries, targets
  local wrong count=$1
  shift
  wrong=$(outside "$gateway" "$@")
  if [ -n "$wrong" ]; then echo "proof $token failed $wrong"; else echo "proof $token end $count"; fi
}
