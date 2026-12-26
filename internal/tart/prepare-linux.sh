# Runs once with bash in a VM that becomes the image of Linux jobs. Its user is
# "admin", who may use sudo without a password.
set -euo pipefail
exec 2>&1 </dev/null
url=$1 sum=$2

echo "== DNS"
# The network block also covers the Mac's own DNS server, which DHCP names.
# Docker hands the same file to containers.
sudo -n systemctl disable --now systemd-resolved || true
sudo -n rm -f /etc/resolv.conf
printf 'nameserver 1.1.1.1\nnameserver 9.9.9.9\n' | sudo -n tee /etc/resolv.conf >/dev/null
grep -q "127.0.1.1 $(hostname)" /etc/hosts || echo "127.0.1.1 $(hostname)" | sudo -n tee -a /etc/hosts >/dev/null

echo "== packages"
# Nothing may update itself while a job runs.
sudo -n systemctl disable --now apt-daily.timer apt-daily-upgrade.timer unattended-upgrades.service || true
export DEBIAN_FRONTEND=noninteractive
apt() { sudo -n env DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=300 -o Acquire::Retries=3 "$@"; }
apt update -q
apt install -yq docker.io docker-buildx docker-compose-v2 \
  build-essential ca-certificates curl git git-lfs jq unzip zip zstd xz-utils rsync python3-venv iproute2 iputils-ping
sudo -n systemctl enable docker
sudo -n usermod -aG docker "$USER"

echo "== runner"
rm -rf ~/actions-runner && mkdir ~/actions-runner && cd ~/actions-runner
curl -fsSL --retry 3 -o runner.tar.gz "$url"
echo "$sum  runner.tar.gz" | sha256sum -c -
tar xzf runner.tar.gz && rm runner.tar.gz
sudo -n ./bin/installdependencies.sh

apt clean
sync
# Later, so that this script's end still gets through, and in a process group of
# its own, so that nothing ends it with the script.
set -m
(sleep 3; sudo -n shutdown -h now) >/dev/null 2>&1 &
echo prepared
