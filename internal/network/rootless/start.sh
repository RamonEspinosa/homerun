# Starts one VM: sh -c <this> sh <folder> <console bytes> <seconds> <in.sh> <slirp4netns> <firecracker>
# It leads a process group of its own, so killing the group ends everything.
set -u
umask 077
cd "$1" || exit 1
# For a later run of the service: which process this is.
cat /proc/sys/kernel/random/boot_id "/proc/$$/stat" > ../process.new && mv ../process.new ../process || exit 1
mkfifo console.pipe || exit 1
{ head -c "$2" > console.log; cat > /dev/null; } < console.pipe &
log=$!
{ sleep "$3"; kill -KILL 0; } > /dev/null 2>&1 &
unshare --user --map-root-user --net sh -c "$4" sh "$6" > console.pipe 2>&1 &
vm=$!
mine=$(readlink /proc/self/ns/net)
n=0
until [ "$(readlink /proc/$vm/ns/net)" != "$mine" ] && grep -q '^ *0 ' /proc/$vm/uid_map; do
  n=$((n + 1))
  [ $n -lt 200 ] && kill -0 $vm || { echo "no private network namespace"; kill -KILL 0; }
  sleep 0.02
done
"$5" --configure --mtu=1500 --disable-host-loopback $vm slirp0 > /dev/null 2>&1 &
wait $vm
wait $log
kill -KILL 0
