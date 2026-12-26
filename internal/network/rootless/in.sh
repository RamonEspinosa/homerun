# Runs in the new namespace, as a "root" that owns nothing on the host. The
# rules come first; without them nothing starts.
set -e
nft -f ../rules
# As block.StrictARP: invented senders of ARP must not fill the kernel's table.
for c in all default; do
  echo 1 > /proc/sys/net/ipv4/conf/$c/rp_filter
  echo 2 > /proc/sys/net/ipv4/conf/$c/arp_ignore
  echo 0 > /proc/sys/net/ipv4/conf/$c/arp_accept
done
ip tuntap add fc0 mode tap
ip addr add 10.200.0.1/30 dev fc0
ip link set fc0 up
echo 1 > /proc/sys/net/ipv4/ip_forward
n=0
until ip link show slirp0 > /dev/null 2>&1; do
  n=$((n + 1))
  [ $n -lt 200 ]
  sleep 0.05
done
exec "$1" --api-sock api.sock --config-file config.json
