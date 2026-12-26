#!/usr/bin/env bash
# Prove an image on this machine: image/test/run.sh [arm64|x86_64]
# Makes a disk of GitHub's runner, as machines do. Then runs the Docker tests, and more
# jobs on the same cache disk. An image without a runner gets the one from the disk.
# Needs the output of image/build.sh and about 2 GiB of disk.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
work=${HOMERUN_BUILD_DIR:-$HOME/.cache/homerun-build}
case ${1:-$(uname -m)} in aarch64|arm64) arch=arm64 ;; *) arch=x86_64 ;; esac
export VM_RUN_DIR
VM_RUN_DIR=$(mktemp -d "$work/test.XXXXXX")
trap 'rm -rf "$VM_RUN_DIR"' EXIT
truncate -s 6G "$VM_RUN_DIR/cache.img"
# The version and checksum that belong to the image: its own runner's, or those of the
# one that machines get for it.
read -r version size sum without < <(python3 - "$work/out/$arch/manifest.json" "$here/../versions.env" <<'PY'
import json, sys
m = json.load(open(sys.argv[1]))
r = m.get("runner")
if r:
    print(r["version"], r["size"], r["sha256"], "without")
else:
    pins = dict(line.strip().split("=", 1) for line in open(sys.argv[2]) if "=" in line and line[0] != "#")
    if m["runner_version"] != pins["RUNNER_VERSION"]:
        sys.exit("versions.env names another runner than this image has; build it again")
    print(m["runner_version"], 0, pins["RUNNER_SHA256_" + {"arm64": "arm64", "x86_64": "amd64"}[m["arch"]]], "")
PY
)
[ -n "${sum:-}" ] || exit 1
case $arch in arm64) archive=$work/downloads/runner.tar.gz-arm64 ;; *) archive=$work/downloads/runner.tar.gz-amd64 ;; esac
[ "$size" != 0 ] || size=$(stat -c %s "$archive")
scripts=$here/../../internal/ghrunner
{ echo "size=$size sum=$sum"; cat "$scripts/build.sh"; } > "$VM_RUN_DIR/build.sh"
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
if [ -n "$without" ]; then
  echo "##### no runner in the image"
  echo '[ "$(ls -A /opt/actions-runner)" = _work ] && [ ! -e /usr/share/doc/actions-runner ] && echo empty' > "$VM_RUN_DIR/look.sh"
  vm --script "$VM_RUN_DIR/look.sh" | tee "$VM_RUN_DIR/looked"
  grep -qx empty "$VM_RUN_DIR/looked"
  echo "no real one" > "$VM_RUN_DIR/jit" # a job must not start without a runner
  vm --jit-config "$VM_RUN_DIR/jit" | tee "$VM_RUN_DIR/refused" || true
  grep -q '"error".*this image has no runner' "$VM_RUN_DIR/refused"
fi
run() { # <script> <more options>
  echo "##### $*"
  python3 "$here/../vm.py" --tools "$work/tools" --cpus 2 --memory 2048 run --image "$work/out/$arch" \
    --scratch-gib 4 "${@:2}" --console "$work/console-$1.log" --script "$here/$1.sh" ${without:+--runner "$VM_RUN_DIR/runner.img"} ${OVERLAY:+--overlay "$OVERLAY"}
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
echo "THE IMAGE PASSED"
