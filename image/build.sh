#!/usr/bin/env bash
# Build the guest kernel and job image. Needs KVM, but neither root nor Docker:
# everything runs as root inside a throwaway VM.
#
#   image/build.sh [--without-runner] [arm64|x86_64] [kernel|rootfs|all]
#
# --without-runner  leaves GitHub's runner out, as in every image that is published:
#                   machines then get it from GitHub, with the checksum in manifest.json
# HOMERUN_BUILD_DIR  work folder (default ~/.cache/homerun-build)
# BUILD_CPUS, BUILD_MEMORY  size of the build VM (default 3 CPUs, 2560 MiB)
set -euo pipefail
export PATH=$PATH:/usr/sbin:/sbin
here=$(cd "$(dirname "$0")" && pwd)
. "$here/versions.env"

die() { echo "error: $*" >&2; exit 1; }
arch_names() { # <any arch name> -> sets ARCH (ours), FC (Firecracker, Linux), DEB (Debian)
  case $1 in
    arm64|aarch64) echo "arm64 aarch64 arm64" ;;
    x86_64|amd64|x64) echo "x86_64 x86_64 amd64" ;;
    *) die "unknown architecture: $1" ;;
  esac
}
without_runner=
[ "${1:-}" != --without-runner ] || { without_runner=1; shift; }
read -r ARCH FC_ARCH DEB_ARCH <<< "$(arch_names "${1:-$(uname -m)}")"
read -r _ HOST_FC_ARCH HOST_DEB_ARCH <<< "$(arch_names "$(uname -m)")"
[ -n "${DEB_ARCH:-}" ] || exit 1
part=${2:-all}
[[ $part =~ ^(kernel|rootfs|all)$ ]] || die "second argument must be kernel, rootfs or all"

work=${HOMERUN_BUILD_DIR:-$HOME/.cache/homerun-build}
downloads=$work/downloads tools=$work/tools out=$work/out/$ARCH
mkdir -p "$downloads" "$tools" "$out"
exec 9> "$work/lock"; flock -n 9 || die "another build is running"

for t in curl unshare nft ip mke2fs debugfs python3 sha256sum; do
  command -v $t >/dev/null && continue
  case $t in
    nft) package=nftables ;;
    ip) package=iproute2 ;;
    mke2fs | debugfs) package=e2fsprogs ;;
    unshare) package=util-linux ;;
    sha256sum) package=coreutils ;;
    *) package=$t ;;
  esac
  die "$t is missing. On Debian and Ubuntu: sudo apt install $package. \"Build it from source\" in docs/guide.md has all packages"
done
[ -e /dev/kvm ] || die "this machine has no /dev/kvm: turn on virtualization in its BIOS or, for a rented machine, nested virtualization"
[ -r /dev/kvm ] && [ -w /dev/kvm ] || die "you may not use /dev/kvm. Run: sudo usermod -aG kvm $(id -un), then log in again"
# Ubuntu since 23.10 allows the namespace, but nothing in it.
unshare --user --map-root-user --net ip link set lo up 2>/dev/null ||
  die "this system does not let normal users make namespaces. On Ubuntu, allow it until the next restart: sudo sysctl kernel.apparmor_restrict_unprivileged_userns=0"
# Debian and Ubuntu, then Fedora.
for certificates in /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt; do
  [ ! -s "$certificates" ] || break
done
[ -s "$certificates" ] || die "no certificates found; install the package ca-certificates"

need_disk() { # <GiB>: size of the build disk, on top of 3 GiB that must stay free
  disk=$1
  local free; free=$(df --output=avail -B1M "$work" | tail -1)
  [ "$free" -gt $((($1 + 3) * 1024)) ] || die "only $free MiB free; this step needs $1 GiB plus 3 GiB reserve"
}
sha() { local v="$1_SHA256_$2"; echo "${!v}"; }
inputs() { # what a part is made from; sources.py compares it before an image is published
  (cd "$here" && find build.sh vm.py builder kernel rootfs -type f -print0 | LC_ALL=C sort -z | xargs -0 sha256sum)
  grep -Ev '^(#|UBUNTU_SOURCE_SNAPSHOTS=|[[:space:]]*$)' "$here/versions.env" | sha256sum | sed 's/-$/versions.env/'
}
fetch() { # <file name> <sha256> <url>
  local file=$downloads/$1
  if ! echo "$2  $file" | sha256sum -c --status 2>/dev/null; then
    echo "downloading $1"
    curl -fsSL --retry 3 -o "$file.part" "$3"
    echo "$2  $file.part" | sha256sum -c --status || { rm -f "$file.part"; die "checksum mismatch: $3"; }
    mv "$file.part" "$file"
  fi
}

# Tools for the build VM.
github=https://github.com
fetch "firecracker-$FIRECRACKER_VERSION.tgz" "$(sha FIRECRACKER "$HOST_FC_ARCH")" \
  "$github/firecracker-microvm/firecracker/releases/download/v$FIRECRACKER_VERSION/firecracker-v$FIRECRACKER_VERSION-$HOST_FC_ARCH.tgz"
fetch slirp4netns "$(sha SLIRP "$HOST_FC_ARCH")" \
  "$github/rootless-containers/slirp4netns/releases/download/v$SLIRP_VERSION/slirp4netns-$HOST_FC_ARCH"
fetch boot-vmlinux "$(sha BOOT_KERNEL "$HOST_FC_ARCH")" \
  "https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/$(printf "$BOOT_KERNEL" "$HOST_FC_ARCH")"
fetch "ubuntu-base-$HOST_DEB_ARCH.tar.gz" "$(sha UBUNTU "$HOST_DEB_ARCH")" \
  "https://cdimage.ubuntu.com/ubuntu-base/releases/$UBUNTU_VERSION/release/ubuntu-base-$UBUNTU_VERSION-base-$HOST_DEB_ARCH.tar.gz"
tar -xzOf "$downloads/firecracker-$FIRECRACKER_VERSION.tgz" \
  "release-v$FIRECRACKER_VERSION-$HOST_FC_ARCH/firecracker-v$FIRECRACKER_VERSION-$HOST_FC_ARCH" > "$tools/firecracker"
cp "$downloads/slirp4netns" "$tools/slirp4netns"
chmod +x "$tools/firecracker" "$tools/slirp4netns"

tmp=$(mktemp -d "$work/tmp.XXXXXX")
trap 'rm -rf "$tmp"' EXIT

build_vm() { # <script> <input files...>; leaves the result in $tmp/result
  local script=$1; shift
  local root=$tmp/$script-root input=$tmp/$script-input
  mkdir "$root" "$input"
  cp "$@" "$here/builder/common.sh" "$input/"
  cp "$here/builder/$script.sh" "$input/$script.sh"
  cp -L "$certificates" "$input/ca-certificates.crt"
  { cat "$here/versions.env"
    echo "BUILD_SCRIPT=$script.sh FC_ARCH=$FC_ARCH DEB_ARCH=$DEB_ARCH HOST_FC_ARCH=$HOST_FC_ARCH HOST_DEB_ARCH=$HOST_DEB_ARCH WITHOUT_RUNNER=$without_runner"
  } > "$input/build.env"
  # File owners become root through a user namespace; the build VM needs no others.
  unshare --user --map-root-user bash -euc '
    tar -xzf "$1" -C "$2" --no-same-owner
    install -m 755 "$3" "$2/init"; mkdir -p "$2/input"
    truncate -s "$6G" "$5/root.img"; mke2fs -q -t ext4 -O ^has_journal -m 0 -d "$2" "$5/root.img"
    size=$(($(du -sm "$4" | cut -f1) * 11 / 10 + 32))
    truncate -s ${size}M "$5/input.img"; mke2fs -q -t ext4 -O ^has_journal -m 0 -d "$4" "$5/input.img"
  ' _ "$downloads/ubuntu-base-$HOST_DEB_ARCH.tar.gz" "$root" "$here/builder/init" "$input" "$tmp" "$disk"
  rm -rf "$root" "$input"
  truncate -s 1G "$tmp/output.img"; mke2fs -q -t ext4 -O ^has_journal -m 0 "$tmp/output.img"
  local log=$work/build-$ARCH-$script.log
  echo "building $script for $ARCH, log in $log"
  VM_RUN_DIR=$tmp python3 "$here/vm.py" --tools "$tools" --cpus "${BUILD_CPUS:-3}" --memory "${BUILD_MEMORY:-2560}" \
    build --kernel "$downloads/boot-vmlinux" --root "$tmp/root.img" --input "$tmp/input.img" \
    --output "$tmp/output.img" --log "$log" || { tail -n 30 "$log" >&2; die "the $script build failed"; }
  rm "$tmp/root.img" "$tmp/input.img"
  mkdir "$tmp/result"
  debugfs -R "rdump / $tmp/result" "$tmp/output.img" 2>/dev/null >&2  # reads it without mounting
  rm "$tmp/output.img"
}

case $DEB_ARCH in arm64) gh_arch=arm64 x_arch=arm64 ;; amd64) gh_arch=amd64 x_arch=x64 ;; esac
runner() { fetch "runner.tar.gz-$DEB_ARCH" "$(sha RUNNER "$DEB_ARCH")" \
  "$github/actions/runner/releases/download/v$RUNNER_VERSION/actions-runner-linux-$x_arch-$RUNNER_VERSION.tar.gz"; }

rm -f "$out/build.sha256"
inputs > "$tmp/inputs"

if [ $part != rootfs ]; then
  need_disk 3
  fetch "linux-$KERNEL_VERSION.tar.xz" "$KERNEL_SHA256" "https://cdn.kernel.org/pub/linux/kernel/v6.x/linux-$KERNEL_VERSION.tar.xz"
  fetch "base-$FC_ARCH.config" "$(sha KERNEL_CONFIG "$FC_ARCH")" \
    "https://raw.githubusercontent.com/firecracker-microvm/firecracker/$KERNEL_CONFIG_TAG/resources/guest_configs/microvm-kernel-ci-$FC_ARCH-${KERNEL_VERSION%.*}.config"
  mkdir "$tmp/k"
  ln "$downloads/linux-$KERNEL_VERSION.tar.xz" "$tmp/k/kernel.tar.xz"
  cp "$downloads/base-$FC_ARCH.config" "$tmp/k/base.config"
  build_vm kernel "$tmp/k/kernel.tar.xz" "$tmp/k/base.config" "$here/kernel/job.config"
  mv "$tmp/result/vmlinux" "$tmp/result/kernel.config" "$out/"
  cp "$tmp/inputs" "$out/kernel.inputs"
  rm -rf "$tmp/result"
fi

if [ $part != kernel ]; then
  need_disk 3
  mkdir "$tmp/r"
  put() { fetch "$1-$DEB_ARCH" "$2" "$3"; ln "$downloads/$1-$DEB_ARCH" "$tmp/r/$1"; }  # hard links: no extra space
  put "base.tar.gz" "$(sha UBUNTU "$DEB_ARCH")" \
    "https://cdimage.ubuntu.com/ubuntu-base/releases/$UBUNTU_VERSION/release/ubuntu-base-$UBUNTU_VERSION-base-$DEB_ARCH.tar.gz"
  [ -n "$without_runner" ] || { runner; ln "$downloads/runner.tar.gz-$DEB_ARCH" "$tmp/r/runner.tar.gz"; }
  put "node.tar.xz" "$(sha NODE "$DEB_ARCH")" "https://nodejs.org/dist/v$NODE_VERSION/node-v$NODE_VERSION-linux-$x_arch.tar.xz"
  put "gh.tar.gz" "$(sha GH "$DEB_ARCH")" "$github/cli/cli/releases/download/v$GH_VERSION/gh_${GH_VERSION}_linux_$gh_arch.tar.gz"
  put "yq" "$(sha YQ "$DEB_ARCH")" "$github/mikefarah/yq/releases/download/v$YQ_VERSION/yq_linux_$gh_arch"
  fetch docker.asc "$DOCKER_KEY_SHA256" https://download.docker.com/linux/ubuntu/gpg
  cp "$downloads/docker.asc" "$tmp/r/"
  tar -C "$here/rootfs" -cf "$tmp/r/overlay.tar" .
  build_vm rootfs "$tmp/r"/*
  mv "$tmp/result/"{rootfs.img,packages.txt,sources.txt,licences.txt,files.txt} "$out/"
  cp "$tmp/inputs" "$out/rootfs.inputs"
fi

[ -f "$out/vmlinux" ] && [ -f "$out/rootfs.img" ] || exit 0
echo "writing manifest"
# What is in the root disk decides, also if only the kernel was built now.
runner_bytes=
if [ -f "$out/files.txt" ] && ! grep -qx opt/actions-runner/run.sh "$out/files.txt"; then
  runner # a machine must be able to get what the manifest names
  runner_bytes=$(stat -c %s "$downloads/runner.tar.gz-$DEB_ARCH")
fi
RUNNER_BYTES=$runner_bytes RUNNER_SHA256=$(sha RUNNER "$DEB_ARCH") ARCH=$ARCH IMAGE_VERSION=$IMAGE_VERSION KERNEL_VERSION=$KERNEL_VERSION RUNNER_VERSION=$RUNNER_VERSION \
python3 - "$out" <<'PY'
import hashlib, json, os, sys
out = sys.argv[1]
env = os.environ
args = "console=ttyS0 reboot=k panic=1 quiet ro init=/usr/lib/ci-runners/init"
if env["ARCH"] == "x86_64":
    args = "i8042.noaux i8042.nomux i8042.dumbkbd " + args
files = {}
for name in ("vmlinux", "rootfs.img"):
    path = os.path.join(out, name)
    with open(path, "rb") as f:
        files[name] = {"size": os.path.getsize(path), "sha256": hashlib.file_digest(f, "sha256").hexdigest()}
manifest = {"contract": 1, "arch": env["ARCH"], "image_version": env["IMAGE_VERSION"],
            "kernel_version": env["KERNEL_VERSION"], "runner_version": env["RUNNER_VERSION"],
            "boot_args": args, "files": files}
if env["RUNNER_BYTES"]:  # a VM of this image needs a disk with the runner
    del manifest["runner_version"]
    manifest["contract"] = 2
    manifest["runner"] = {"version": env["RUNNER_VERSION"], "size": int(env["RUNNER_BYTES"]), "sha256": env["RUNNER_SHA256"]}
with open(os.path.join(out, "manifest.json"), "w") as f:
    json.dump(manifest, f, indent=2)
    f.write("\n")
PY
# For release/publish.sh, unless a part is from before this list was made.
if [ -f "$out/kernel.inputs" ] && [ -f "$out/rootfs.inputs" ] && [ -f "$out/files.txt" ]; then
  (cd "$out" && sha256sum vmlinux rootfs.img kernel.config packages.txt sources.txt licences.txt files.txt kernel.inputs rootfs.inputs manifest.json) > "$tmp/list"
  mv "$tmp/list" "$out/build.sha256"
fi
cat "$out/manifest.json"
