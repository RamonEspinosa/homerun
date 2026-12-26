# Builds the job image for $DEB_ARCH. Sourced by init in the build VM.
packages="
  systemd systemd-sysv dbus udev sudo kmod
  ca-certificates gnupg curl wget git git-lfs openssh-client rsync
  gcc g++ make dpkg-dev pkg-config libssl-dev patch
  python3 python3-pip python3-venv python3-dev
  jq zstd xz-utils bzip2 zip unzip tar file less tzdata lsb-release acl
  iproute2 iptables nftables iputils-ping bind9-dnsutils netcat-openbsd net-tools
  procps psmisc e2fsprogs dmsetup erofs-utils
  libatomic1 libicu78 libkrb5-3 zlib1g
"
docker_packages="
  docker-ce=$DOCKER_CE_VERSION docker-ce-cli=$DOCKER_CE_VERSION containerd.io=$CONTAINERD_VERSION
  docker-buildx-plugin=$BUILDX_VERSION docker-compose-plugin=$COMPOSE_VERSION
"

# Both emulators register like docker/setup-qemu-action does, so that it finds them.
x86_magic='\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x3e\x00'
x86_mask='\xff\xff\xff\xff\xff\xfe\xfe\x00\xff\xff\xff\xff\xff\xff\xff\xff\xfe\xff\xff\xff'
i386_magic='\x7fELF\x01\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x03\x00'
arm64_magic='\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\xb7\x00'
arm_magic='\x7fELF\x01\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x28\x00'
arm_mask='\xff\xff\xff\xff\xff\xff\xff\x00\xff\xff\xff\xff\xff\xff\xff\xff\xfe\xff\xff\xff'
emulators() { # <native arch> <folder>: binfmt lines for the foreign architectures
  case $1 in
    arm64) echo ":qemu-x86_64:M:0:$x86_magic:$x86_mask:$2/qemu-x86_64:CFP"
           echo ":qemu-i386:M:0:$i386_magic:$x86_mask:$2/qemu-i386:CFP" ;;
    amd64) echo ":qemu-aarch64:M:0:$arm64_magic:$arm_mask:$2/qemu-aarch64:CFP"
           echo ":qemu-arm:M:0:$arm_magic:$arm_mask:$2/qemu-arm:CFP" ;;
  esac
}

write_apt_sources / "$HOST_DEB_ARCH"
apt-get -qq update --error-on=any
apt-get -qq install erofs-utils xz-utils >/dev/null
apt-get clean

t=/target
mkdir $t && tar -xzf /input/base.tar.gz -C $t
if [ "$HOST_DEB_ARCH" != "$DEB_ARCH" ]; then
  mkdir -p /opt/qemu && tar -xzf /input/host-qemu.tar.gz -C /opt/qemu --no-same-owner
  mount -t binfmt_misc binfmt_misc /proc/sys/fs/binfmt_misc
  # One write per line, and only the line this build needs.
  emulators "$HOST_DEB_ARCH" /opt/qemu | head -n 1 | tr -d '\n' > /proc/sys/fs/binfmt_misc/register
fi
cp -a $t/etc/apt/sources.list.d /original-sources
write_apt_sources $t "$DEB_ARCH"
install -m 644 /input/docker.asc $t/etc/apt/keyrings/docker.asc 2>/dev/null ||
  install -D -m 644 /input/docker.asc $t/etc/apt/keyrings/docker.asc
echo "deb [arch=$DEB_ARCH signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu $UBUNTU_SUITE stable" \
  > $t/etc/apt/sources.list.d/docker.list
tar -xf /input/overlay.tar -C $t --no-same-owner --no-overwrite-dir
cp /etc/resolv.conf $t/etc/resolv.conf
printf '#!/bin/sh\nexit 101\n' > $t/usr/sbin/policy-rc.d; chmod 755 $t/usr/sbin/policy-rc.d
for d in proc sys dev dev/pts; do mount --bind /$d $t/$d; done
mount -t tmpfs tmpfs $t/run
mount -t tmpfs tmpfs $t/tmp
mkdir -p $t/var/cache/apt/archives/partial
mount -t tmpfs tmpfs $t/var/cache/apt/archives  # keeps the build disk small

in_target() { chroot $t /usr/bin/env -i HOME=/root PATH=/usr/sbin:/usr/bin:/sbin:/bin LC_ALL=C.UTF-8 DEBIAN_FRONTEND=noninteractive "$@"; }
in_target groupadd --gid 1001 runner
in_target useradd --uid 1001 --gid 1001 --create-home --shell /bin/bash runner
in_target apt-get -qq update --error-on=any
in_target apt-get -qq upgrade >/dev/null
in_target apt-get -qq install $packages >/dev/null
in_target apt-get clean
in_target apt-get -qq install $docker_packages >/dev/null
in_target apt-get clean
in_target usermod -aG docker,sudo,adm runner
echo 'runner ALL=(ALL) NOPASSWD:ALL' > $t/etc/sudoers.d/runner; chmod 440 $t/etc/sudoers.d/runner
in_target visudo -cq
in_target dpkg-query -W -f '${Package} ${Version}\n' > /packages.txt

echo "installing tools"
mkdir -p $t/opt/actions-runner $t/opt/hostedtoolcache $t/opt/qemu $t/.ci/scratch $t/.ci/root
tar -xzf /input/runner.tar.gz -C $t/opt/actions-runner --no-same-owner
mkdir $t/opt/actions-runner/_work
tar -xJf /input/node.tar.xz -C $t/usr/local --strip-components=1 --no-same-owner \
  --exclude='*/README.md' --exclude='*/CHANGELOG.md'
tar -xzf /input/gh.tar.gz -C $t/usr/local/bin --strip-components=2 --no-same-owner --wildcards '*/bin/gh'
# Packages bring their licences along. These come from archives, or from the folder rootfs.
for d in ci-runners yq qemu actions-runner; do [ -s $t/usr/share/doc/$d/copyright ]; done
[ -s $t/usr/share/common-licenses/Apache-2.0 ] # the one for ci-runners points there
mkdir -p $t/usr/share/doc/node $t/usr/share/doc/gh
mv $t/usr/local/LICENSE $t/usr/share/doc/node/copyright
tar -xzOf /input/gh.tar.gz --wildcards '*/LICENSE' > $t/usr/share/doc/gh/copyright
[ -s $t/usr/share/doc/gh/copyright ]
install -m 755 /input/yq $t/usr/local/bin/yq
qemu_names=$(emulators "$DEB_ARCH" /opt/qemu | cut -d: -f2)
tar -xzf /input/qemu.tar.gz -C $t/opt/qemu --no-same-owner $qemu_names
mkdir -p $t/usr/lib/binfmt.d && emulators "$DEB_ARCH" /opt/qemu > $t/usr/lib/binfmt.d/ci-runners.conf
in_target git lfs install --system >/dev/null
chown -R 1001:1001 $t/opt/actions-runner $t/opt/hostedtoolcache

echo "configuring"
echo "$IMAGE_VERSION" > $t/usr/lib/ci-runners/image-version
chmod 755 $t/usr/lib/ci-runners/{init,agent,job-started.sh}
echo ci-runner > $t/etc/hostname
printf '127.0.0.1 localhost\n127.0.1.1 ci-runner\n::1 localhost ip6-localhost ip6-loopback\n' > $t/etc/hosts
printf 'overlay / overlay defaults 0 0\n' > $t/etc/fstab
in_target systemctl set-default -q multi-user.target
in_target systemctl enable -q ci-runners-agent.service
# The agent starts Docker once its disk is mounted.
in_target systemctl disable -q docker.service docker.socket containerd.service
# Background work that would only slow a VM that lives for one job.
# /tmp stays on disk: jobs put big files there.
in_target systemctl mask -q tmp.mount apt-daily.timer apt-daily-upgrade.timer dpkg-db-backup.timer \
  e2scrub_all.timer e2scrub_reap.service fstrim.timer motd-news.timer man-db.timer logrotate.timer \
  systemd-networkd.service systemd-networkd.socket systemd-networkd-wait-online.service \
  systemd-timesyncd.service systemd-remount-fs.service getty@.service serial-getty@.service \
  nftables.service ldconfig.service systemd-tpm2-setup.service systemd-tpm2-setup-early.service
# Keep the name the kernel's ip= argument used.
ln -s /dev/null $t/etc/systemd/network/99-default.link

echo "cleaning"
umount $t/var/cache/apt/archives $t/tmp $t/run $t/dev/pts $t/dev $t/sys $t/proc
rm -rf $t/etc/apt/sources.list.d $t/etc/apt/apt.conf.d/90build $t/usr/sbin/policy-rc.d \
  $t/var/lib/apt/lists/* $t/var/cache/apt/* $t/var/cache/debconf/*-old $t/var/log/* $t/etc/resolv.conf \
  $t/etc/ssh/ssh_host_* $t/var/lib/dbus/machine-id
cp -a /original-sources $t/etc/apt/sources.list.d
mkdir -p $t/var/lib/apt/lists/partial $t/var/cache/apt/archives/partial
: > $t/etc/machine-id
: > $t/etc/resolv.conf

echo "unpacked size: $(du -sm $t | cut -f1) MB"
cp /packages.txt /out/
SECONDS=0
mkfs.erofs --quiet -z zstd,level=9 -C 65536 -E ztailpacking,fragments,dedupe \
  -U 6369722d-0001-4000-8000-000000000001 /out/rootfs.img $t
echo "compressing took ${SECONDS}s: $(stat -c %s /out/rootfs.img) bytes"
