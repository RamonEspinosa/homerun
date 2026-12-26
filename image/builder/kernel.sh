# Builds the guest kernel for $FC_ARCH. Sourced by init in the build VM.
write_apt_sources / "$HOST_DEB_ARCH"
case $FC_ARCH in
  aarch64) karch=arm64 triplet=aarch64-linux-gnu target=Image built=arch/arm64/boot/Image ;;
  x86_64) karch=x86_64 triplet=x86_64-linux-gnu target=vmlinux built=vmlinux ;;
esac
gcc_pkg=gcc cross=
[ "$HOST_DEB_ARCH" = "$DEB_ARCH" ] || { gcc_pkg="gcc gcc-${triplet/_/-}"; cross=$triplet-; }
apt-get -qq update --error-on=any
apt-get -qq install $gcc_pkg make flex bison bc libelf-dev libssl-dev xz-utils perl python3-minimal kmod >/dev/null
apt-get clean

echo "packages installed after ${SECONDS}s"
mkdir /src && cd /src
tar -xJf /input/kernel.tar.xz --strip-components=1 --exclude='*/tools/testing/*' --exclude='*/Documentation/devicetree/bindings/*'
export ARCH=$karch CROSS_COMPILE=$cross
export KBUILD_BUILD_USER=ci-runners KBUILD_BUILD_HOST=ci-runners KBUILD_BUILD_VERSION=1
export KBUILD_BUILD_TIMESTAMP="2026-01-01 00:00:00 UTC"
scripts/kconfig/merge_config.sh -m /input/base.config /input/job.config >/dev/null
make -s olddefconfig
# Every requested option must have survived.
bad=0
while read -r line; do
  case $line in
    CONFIG_*=*) grep -qxF "$line" .config || { echo "not applied: $line"; bad=1; } ;;
    "# CONFIG_"*" is not set") o=${line#\# }; ! grep -q "^${o%% *}=" .config || { echo "still set: $line"; bad=1; } ;;
  esac
done < /input/job.config
[ $bad = 0 ]
echo "kernel build starts, $(nproc) jobs"; SECONDS=0
make -s -j"$(nproc)" $target
echo "kernel build took ${SECONDS}s"
cp $built /out/vmlinux
[ $target = Image ] || ${cross}strip --strip-debug /out/vmlinux
cp .config /out/kernel.config
