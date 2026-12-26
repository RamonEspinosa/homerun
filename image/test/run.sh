#!/usr/bin/env bash
# Prove an image on this machine: image/test/run.sh [arm64|x86_64]
# Runs the Docker tests, then more jobs on the same cache disk.
# Needs the output of image/build.sh and about 2 GiB of disk.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
work=${HOMERUN_BUILD_DIR:-$HOME/.cache/homerun-build}
case ${1:-$(uname -m)} in aarch64|arm64) arch=arm64 ;; *) arch=x86_64 ;; esac
export VM_RUN_DIR
VM_RUN_DIR=$(mktemp -d "$work/test.XXXXXX")
trap 'rm -rf "$VM_RUN_DIR"' EXIT
truncate -s 6G "$VM_RUN_DIR/cache.img"
run() { # <script> <more options>
  echo "##### $*"
  python3 "$here/../vm.py" --tools "$work/tools" --cpus 2 --memory 2048 run --image "$work/out/$arch" \
    --scratch-gib 4 "${@:2}" --console "$work/console-$1.log" --script "$here/$1.sh" ${OVERLAY:+--overlay "$OVERLAY"}
}
disk=$VM_RUN_DIR/cache.img
run docker --cache "$disk"
run warm --cache "$disk"
# Now the disk is a base that must not change, and arrives late.
before=$(sha256sum < "$disk")
truncate -s 6250M "$VM_RUN_DIR/changes.img"
run late --late --base "$disk" --cache "$VM_RUN_DIR/changes.img"
[ "$before" = "$(sha256sum < "$disk")" ] || { echo "the base was changed"; exit 1; }
du -m "$VM_RUN_DIR/changes.img"
# A newer runner from a disk of its own, made and tried by the scripts that machines use.
version=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["runner_version"])' "$work/out/$arch/manifest.json")
case $arch in arm64) archive=$work/downloads/runner.tar.gz-arm64 ;; *) archive=$work/downloads/runner.tar.gz-amd64 ;; esac
scripts=$here/../../internal/ghrunner
{ echo "size=$(stat -c %s "$archive") sum=$(sha256sum < "$archive" | cut -d' ' -f1)"; cat "$scripts/build.sh"; } > "$VM_RUN_DIR/build.sh"
{ echo "version=$version"; cat "$scripts/try.sh"; } > "$VM_RUN_DIR/try.sh"
cp "$archive" "$VM_RUN_DIR/source.img" && truncate -s %512 "$VM_RUN_DIR/source.img"
truncate -s 1G "$VM_RUN_DIR/runner.img"
vm() { python3 "$here/../vm.py" --tools "$work/tools" --cpus 1 --memory 1024 run --image "$work/out/$arch" --scratch-gib 4 \
  --console "$work/console-runner.log" ${OVERLAY:+--overlay "$OVERLAY"} "$@"; }
echo "##### runner disk"
vm --make-disk "$VM_RUN_DIR/runner.img" --source "$VM_RUN_DIR/source.img" --script "$VM_RUN_DIR/build.sh" | tee "$VM_RUN_DIR/made"
truncate -s "$(sed -n 's/^disk //p' "$VM_RUN_DIR/made")" "$VM_RUN_DIR/runner.img"
vm --runner "$VM_RUN_DIR/runner.img" --script "$VM_RUN_DIR/try.sh" | tee "$VM_RUN_DIR/tried"
grep -qx "works $version" "$VM_RUN_DIR/tried"
echo "THE IMAGE PASSED"
