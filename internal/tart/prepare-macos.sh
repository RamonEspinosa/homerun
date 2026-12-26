# Runs once with bash 3.2 in a VM that becomes the image of macOS jobs. Its user
# is "admin", who is logged in and may use sudo without a password.
set -euo pipefail
exec 2>&1 </dev/null
url=$1 sum=$2

echo "== DNS"
# The network block also covers the Mac's own DNS server, which DHCP names, and
# all of IPv6, which programs would else try first.
networksetup -listallnetworkservices | tail -n +2 | while IFS= read -r service; do
  service=${service#\*} # a disabled one
  sudo -n networksetup -setdnsservers "$service" 1.1.1.1 9.9.9.9 || true
  sudo -n networksetup -setv6off "$service" || true
done

echo "== runner"
rm -rf ~/actions-runner.new && mkdir ~/actions-runner.new && cd ~/actions-runner.new
curl -fsSL --retry 3 -o runner.tar.gz "$url"
echo "$sum  runner.tar.gz" | shasum -a 256 -c -
tar xzf runner.tar.gz && rm runner.tar.gz
# The image's own runner folder can hold a description of its tools.
[ ! -f ~/actions-runner/.setup_info ] || cp ~/actions-runner/.setup_info .
cd ~ && rm -rf actions-runner && mv actions-runner.new actions-runner

# Nothing may update itself while a job runs.
sudo -n softwareupdate --schedule off || true

sync
# Later, so that this script's end still gets through, and in a process group of
# its own, so that nothing ends it with the script.
set -m
(sleep 3; sudo -n shutdown -h now) >/dev/null 2>&1 &
echo prepared
