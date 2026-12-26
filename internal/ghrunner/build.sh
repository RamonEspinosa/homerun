# Runs in a VM of its own, as the runner user: turns GitHub's archive on /dev/vdd
# into a read-only disk on /dev/vdc. Needs $size and $sum of the archive. Nothing
# from the archive runs here.
set -euo pipefail
umask 022
work=$(mktemp -d)
cd "$work"
sudo head -c "$size" /dev/vdd > runner.tar.gz
echo "$sum  runner.tar.gz" | sha256sum --check --quiet
mkdir -p runner/_work
tar -xzf runner.tar.gz -C runner --no-same-owner --no-same-permissions
rm runner.tar.gz
[ -x runner/run.sh ] && [ -x runner/bin/Runner.Listener ] && [ -d runner/_work ] && [ ! -L runner/_work ]
mkfs.erofs --quiet -z zstd,level=3 -C 65536 -E ztailpacking \
  --force-uid=1001 --force-gid=1001 disk.img runner
bytes=$(stat -c %s disk.img)
[ $((bytes % 512)) = 0 ]
sudo dd if=disk.img of=/dev/vdc bs=1M conv=fsync status=none
echo "disk $bytes"
